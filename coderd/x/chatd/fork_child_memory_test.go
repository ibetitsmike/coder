package chatd_test

// This file is fork code: it tests the fork-child-memory experiment end to
// end by reading the memory index, the memory tools and the system prompt of
// each child's model request.

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkChildMemory spawns children from a root chat in a project with one
// memory, and checks which model requests carry the memory index and the
// memory tools.
func TestForkChildMemory(t *testing.T) {
	t.Parallel()

	const (
		rootPrompt        = "ROOT-TASK"
		childPrompt       = "CHILD-TASK"
		grandchildPrompt  = "GRANDCHILD-TASK"
		memoryName        = "release-owner"
		memoryBody        = "Alice owns releases. Ask her before tagging."
		memoryDescription = "Alice owns releases"
		readOnlyGuidance  = "cannot save, change, or delete them"
		indexTag          = "<project-memory-index"
		summaryMarker     = "SUMMARY-MARKER"
		compactionPrompt  = "You are performing a context compaction"
		withAccessText    = "with access?"
	)
	// leafTexts are the messages sent to the leaf chat after its first turn.
	leafTexts := []string{withAccessText, "anything new?", "and now?"}
	// clearTexts are the messages sent to the leaf chat after a context
	// clear.
	clearTexts := []string{"after the clear", "after the new compaction"}
	withMemory := []codersdk.Experiment{codersdk.ExperimentForkChildMemory}

	cases := []struct {
		name string
		// experiments are the experiments the server runs with.
		experiments codersdk.Experiments
		// spawnArgs are the extra spawn_agent arguments of the root.
		spawnArgs string
		// childSpawns makes the child spawn a grandchild with no options.
		childSpawns bool
		// reviewer stores a personal agent type "reviewer" that sets
		// project_memory to false.
		reviewer bool
		// shared puts the root chat in a project another user owns. The
		// owner shares it with the chat owner unless unshared is set.
		shared, unshared bool
		// revoke removes the share after the root's turn and runs two
		// more turns of the leaf chat, the grandchild when childSpawns
		// is set and else the child.
		revoke bool
		// compact compacts the leaf chat after its first turn, whose summary
		// holds the memory body when the leaf read it, and runs one more
		// leaf turn.
		compact bool
		// disableAfter restarts the server without the fork-child-memory
		// experiment after the leaf's turns with memory, and then runs two
		// more leaf turns.
		disableAfter bool
		// clear clears the leaf's context after its turns without memory,
		// runs a leaf turn, compacts the leaf and runs one more turn.
		clear bool
		// planMode starts the root chat, and so its children, in plan mode.
		planMode bool
		// want maps a prompt to whether its first model request has
		// project memory.
		want map[string]bool
	}{
		{
			name:        "general child reads project memory",
			experiments: withMemory,
			spawnArgs:   `"type":"general"`,
			want:        map[string]bool{rootPrompt: true, childPrompt: true},
		},
		{
			name:        "explore child reads project memory",
			experiments: withMemory,
			spawnArgs:   `"type":"explore"`,
			want:        map[string]bool{rootPrompt: true, childPrompt: true},
		},
		{
			name:        "plan mode child reads project memory",
			experiments: withMemory,
			spawnArgs:   `"type":"general"`,
			planMode:    true,
			want:        map[string]bool{rootPrompt: true, childPrompt: true},
		},
		{
			name:      "experiment off gives no memory",
			spawnArgs: `"type":"general"`,
			want:      map[string]bool{rootPrompt: true, childPrompt: false},
		},
		{
			name:        "spawn opt-out gives no memory",
			experiments: withMemory,
			spawnArgs:   `"type":"general","project_memory":false`,
			want:        map[string]bool{rootPrompt: true, childPrompt: false},
		},
		{
			name:        "agent type opt-out gives no memory",
			experiments: append(slices.Clone(withMemory), codersdk.ExperimentForkAgentDefinitions),
			spawnArgs:   `"type":"reviewer"`,
			reviewer:    true,
			want:        map[string]bool{rootPrompt: true, childPrompt: false},
		},
		{
			name:        "nested grandchild reads project memory",
			experiments: append(slices.Clone(withMemory), codersdk.ExperimentForkNestedSubagents),
			spawnArgs:   `"type":"general"`,
			childSpawns: true,
			want:        map[string]bool{rootPrompt: true, childPrompt: true, grandchildPrompt: true},
		},
		{
			name:        "nested opt-out covers the grandchild",
			experiments: append(slices.Clone(withMemory), codersdk.ExperimentForkNestedSubagents),
			spawnArgs:   `"type":"general","project_memory":false`,
			childSpawns: true,
			want:        map[string]bool{rootPrompt: true, childPrompt: false, grandchildPrompt: false},
		},
		{
			name:        "shared project gives memory",
			experiments: withMemory,
			spawnArgs:   `"type":"general"`,
			shared:      true,
			want:        map[string]bool{rootPrompt: true, childPrompt: true},
		},
		{
			name:        "unshared project gives no memory",
			experiments: withMemory,
			spawnArgs:   `"type":"general"`,
			shared:      true,
			unshared:    true,
			want:        map[string]bool{rootPrompt: false, childPrompt: false},
		},
		{
			name:        "revoked share removes memory at the next child turn",
			experiments: withMemory,
			spawnArgs:   `"type":"general"`,
			shared:      true,
			revoke:      true,
			want:        map[string]bool{rootPrompt: true, childPrompt: true},
		},
		{
			name:        "revoked share removes memory at the next grandchild turn",
			experiments: append(slices.Clone(withMemory), codersdk.ExperimentForkNestedSubagents),
			spawnArgs:   `"type":"general"`,
			childSpawns: true,
			shared:      true,
			revoke:      true,
			want:        map[string]bool{rootPrompt: true, childPrompt: true, grandchildPrompt: true},
		},
		{
			name:        "revoked share withholds the summary of a compacted child",
			experiments: withMemory,
			spawnArgs:   `"type":"general"`,
			shared:      true,
			revoke:      true,
			compact:     true,
			want:        map[string]bool{rootPrompt: true, childPrompt: true},
		},
		{
			name:        "summary after a context clear is kept after revocation",
			experiments: withMemory,
			spawnArgs:   `"type":"general"`,
			shared:      true,
			revoke:      true,
			clear:       true,
			want:        map[string]bool{rootPrompt: true, childPrompt: true},
		},
		{
			name:        "compacted child without memory keeps its summary",
			experiments: withMemory,
			spawnArgs:   `"type":"general","project_memory":false`,
			compact:     true,
			want:        map[string]bool{rootPrompt: true, childPrompt: false},
		},
		{
			name:         "revoked child stays without memory after the experiment is off",
			experiments:  withMemory,
			spawnArgs:    `"type":"general"`,
			shared:       true,
			revoke:       true,
			disableAfter: true,
			want:         map[string]bool{rootPrompt: true, childPrompt: true},
		},
		{
			name:         "experiment off after use withholds child memory",
			experiments:  withMemory,
			spawnArgs:    `"type":"general"`,
			disableAfter: true,
			want:         map[string]bool{rootPrompt: true, childPrompt: true},
		},
		{
			name:         "compacted grandchild stays without memory after revocation and the experiment is off",
			experiments:  append(slices.Clone(withMemory), codersdk.ExperimentForkNestedSubagents),
			spawnArgs:    `"type":"general"`,
			childSpawns:  true,
			shared:       true,
			revoke:       true,
			compact:      true,
			disableAfter: true,
			want:         map[string]bool{rootPrompt: true, childPrompt: true, grandchildPrompt: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			db, ps := dbtestutil.NewDB(t)
			ctx := testutil.Context(t, testutil.WaitLong)

			var (
				mu       sync.Mutex
				requests = map[string][]*chattest.OpenAIRequest{}
				// spawned maps a prompt to the chat its spawn created.
				spawned = map[string]uuid.UUID{}
				// compactions counts the compaction requests.
				compactions int
			)
			leafPrompt := childPrompt
			if tc.childSpawns {
				leafPrompt = grandchildPrompt
			}
			openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
				if strings.Contains(string(req.RawBody), compactionPrompt) {
					mu.Lock()
					compactions++
					mu.Unlock()
					// The summary repeats the memory the leaf read, as a
					// model summary may.
					summary := summaryMarker
					if strings.Contains(string(req.RawBody), memoryBody) {
						summary += " " + memoryBody
					}
					return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks(summary)...)
				}
				if !req.Stream {
					return chattest.OpenAINonStreamingResponse("title")
				}
				var userTexts []string
				var toolResults []string
				for _, message := range req.Messages {
					switch message.Role {
					case "user":
						userTexts = append(userTexts, message.Content)
					case "tool":
						toolResults = append(toolResults, message.Content)
					}
				}
				hasUserText := func(texts ...string) bool {
					return slices.ContainsFunc(userTexts, func(userText string) bool {
						return slices.ContainsFunc(texts, func(text string) bool { return strings.Contains(userText, text) })
					})
				}
				prompt := rootPrompt
				switch {
				case hasUserText(grandchildPrompt):
					prompt = grandchildPrompt
				case hasUserText(childPrompt):
					prompt = childPrompt
				case hasUserText(leafTexts...), hasUserText(clearTexts...):
					// A compacted leaf no longer replays its task.
					prompt = leafPrompt
				}
				mu.Lock()
				requests[prompt] = append(requests[prompt], req)
				mu.Unlock()

				spawnThenWait := func(spawnArgs, spawnPrompt string) chattest.OpenAIResponse {
					if len(toolResults) == 0 {
						return chattest.OpenAIStreamingResponse(chattest.OpenAIToolCallChunk("spawn_agent",
							fmt.Sprintf(`{%s,"prompt":%q,"title":"child"}`, spawnArgs, spawnPrompt)))
					}
					if len(toolResults) == 1 {
						var result struct {
							ChatID uuid.UUID `json:"chat_id"`
						}
						if err := json.Unmarshal([]byte(toolResults[0]), &result); err != nil || result.ChatID == uuid.Nil {
							return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("spawn failed: " + toolResults[0])...)
						}
						mu.Lock()
						spawned[prompt] = result.ChatID
						mu.Unlock()
						return chattest.OpenAIStreamingResponse(chattest.OpenAIToolCallChunk("wait_agent",
							fmt.Sprintf(`{"chat_id":%q}`, result.ChatID)))
					}
					return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
				}
				switch {
				case prompt == rootPrompt:
					return spawnThenWait(tc.spawnArgs, childPrompt)
				case prompt == childPrompt && tc.childSpawns:
					return spawnThenWait(`"type":"general"`, grandchildPrompt)
				case len(toolResults) == 0 && requestHasTool(req, chattool.ReadMemoryToolName):
					// A leaf chat with memory reads the memory once.
					return chattest.OpenAIStreamingResponse(chattest.OpenAIToolCallChunk(chattool.ReadMemoryToolName,
						fmt.Sprintf(`{"name":%q}`, memoryName)))
				default:
					return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("leaf done")...)
				}
			})
			user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)

			projectOwner := user
			if tc.shared {
				projectOwner = dbgen.User(t, db, database.User{})
				dbgen.OrganizationMember(t, db, database.OrganizationMember{UserID: projectOwner.ID, OrganizationID: org.ID})
			}
			project := dbgen.ChatProject(t, db, database.ChatProject{OrganizationID: org.ID, OwnerID: projectOwner.ID, Name: "platform"})
			share := func(acl database.ChatACL) {
				require.NoError(t, db.UpdateChatProjectACLByID(ctx, database.UpdateChatProjectACLByIDParams{
					ID:       project.ID,
					UserACL:  acl,
					GroupACL: database.ChatACL{},
				}))
			}
			if tc.shared && !tc.unshared {
				share(database.ChatACL{user.ID.String(): {Permissions: []policy.Action{policy.ActionRead}}})
			}
			dbgen.ChatProjectMemory(t, db, database.ChatProjectMemory{
				ProjectID: project.ID, OrganizationID: org.ID, CreatedBy: projectOwner.ID,
				Name: memoryName, Description: memoryDescription, Body: memoryBody,
			})
			if tc.reviewer {
				fdb, err := forkdb.From(db)
				require.NoError(t, err)
				_, err = fdb.InsertUserAgentDefinition(ctx, forkdb.InsertUserAgentDefinitionParams{
					OrganizationID: org.ID,
					UserID:         user.ID,
					Name:           "reviewer",
					Description:    "Reviews code.",
					Content:        "---\nname: reviewer\ndescription: Reviews code.\nproject_memory: false\n---\nReview the code.\n",
				})
				require.NoError(t, err)
			}

			startServer := func(experiments codersdk.Experiments) *chatd.Server {
				return newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
					cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL))
					cfg.Experiments = experiments
				})
			}
			server := startServer(tc.experiments)

			var planMode database.NullChatPlanMode
			if tc.planMode {
				planMode = database.NullChatPlanMode{ChatPlanMode: database.ChatPlanModePlan, Valid: true}
			}
			root, err := server.CreateChat(ctx, chatd.CreateOptions{
				OrganizationID:     org.ID,
				OwnerID:            user.ID,
				ProjectID:          uuid.NullUUID{UUID: project.ID, Valid: true},
				Title:              "child-memory",
				ModelConfigID:      model.ID,
				PlanMode:           planMode,
				InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText(rootPrompt)},
			})
			require.NoError(t, err)
			waitForChatStatus(ctx, t, db, root.ID, database.ChatStatusWaiting)

			snapshot := chattool.FormatMemoryIndexSnapshot([]chattool.MemoryIndexEntry{{Name: memoryName, Description: memoryDescription}})
			mu.Lock()
			got := map[string]bool{}
			for prompt, reqs := range requests {
				first := reqs[0]
				hasIndex := requestContentCount(first, snapshot) == 1
				hasRead := requestHasTool(first, chattool.ReadMemoryToolName)
				require.Equal(t, hasIndex, hasRead, "%s: the index and read_memory come together", prompt)
				if prompt == rootPrompt {
					got[prompt] = hasIndex
					continue
				}
				// A child never gets the tools that change memories.
				for _, name := range []string{chattool.SaveMemoryToolName, chattool.DeleteMemoryToolName, chattool.ConsolidateMemoryToolName} {
					require.False(t, requestHasTool(first, name), "%s: child has %s", prompt, name)
				}
				require.Equal(t, hasIndex, requestContentCount(first, readOnlyGuidance) == 1, "%s: read-only guidance", prompt)
				if hasRead && (prompt != childPrompt || !tc.childSpawns) {
					last := reqs[len(reqs)-1]
					require.Equal(t, 1, requestContentCount(last, memoryBody), "%s: read_memory returns the body", prompt)
				}
				if !hasIndex {
					// A child without memory, nested opt-outs included, never
					// sees any of it in any request.
					for _, req := range reqs {
						requireNoChildMemory(t, req, prompt, memoryName, memoryDescription, memoryBody, indexTag)
					}
				}
				got[prompt] = hasIndex
			}
			leaf := spawned[rootPrompt]
			if tc.childSpawns {
				leaf = spawned[childPrompt]
			}
			mu.Unlock()
			require.Equal(t, tc.want, got)

			if !tc.revoke && !tc.disableAfter && !tc.compact {
				return
			}
			leafTurn := func(text string) []*chattest.OpenAIRequest {
				mu.Lock()
				before := len(requests[leafPrompt])
				mu.Unlock()
				_, err := server.SendMessage(ctx, chatd.SendMessageOptions{
					ChatID:    leaf,
					CreatedBy: user.ID,
					Content:   []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)},
				})
				require.NoError(t, err)
				waitForChatStatus(ctx, t, db, leaf, database.ChatStatusWaiting)
				mu.Lock()
				defer mu.Unlock()
				reqs := requests[leafPrompt][before:]
				require.NotEmpty(t, reqs, "%s: no leaf request", text)
				return reqs
			}
			if tc.compact {
				leafChat, err := db.GetChatByID(ctx, leaf)
				require.NoError(t, err)
				_, err = server.CompactChat(ctx, leafChat)
				require.NoError(t, err)
				waitForChatStatus(ctx, t, db, leaf, database.ChatStatusWaiting)
				mu.Lock()
				require.Equal(t, 1, compactions, "one compaction request")
				mu.Unlock()
				if !got[leafPrompt] {
					// A leaf that never had memory keeps its summary.
					for _, req := range leafTurn(withAccessText) {
						require.Equal(t, 1, requestContentCount(req, summaryMarker), "leaf without memory loses its summary")
						require.Zero(t, requestContentCount(req, chatd.ForkChildMemorySummaryWithheld), "leaf without memory has a withheld summary")
						requireNoChildMemory(t, req, withAccessText, memoryName, memoryDescription, memoryBody, indexTag)
					}
					return
				}
				// A leaf that keeps memory gets its summary and reads the
				// memory again.
				reqs := leafTurn(withAccessText)
				for _, req := range reqs {
					require.Equal(t, 1, requestContentCount(req, summaryMarker), "leaf with memory loses its summary")
					require.Zero(t, requestContentCount(req, chatd.ForkChildMemorySummaryWithheld), "leaf with memory has a withheld summary")
					require.Equal(t, 1, requestContentCount(req, snapshot), "leaf with memory gets the index after compaction")
				}
				require.Equal(t, 2, requestContentCount(reqs[len(reqs)-1], memoryBody), "the summary and the read_memory result after compaction hold the body")
			}
			if tc.revoke {
				share(database.ChatACL{})
			}
			if tc.disableAfter {
				require.NoError(t, server.Close())
				server = startServer(slices.DeleteFunc(slices.Clone(tc.experiments), func(e codersdk.Experiment) bool {
					return e == codersdk.ExperimentForkChildMemory
				}))
			}
			// The first turn after the change stores the removal update when
			// the experiment is on, and the second is a fresh request with
			// no update due. Neither sends the memory the leaf saw before.
			for _, text := range leafTexts[1:] {
				for _, req := range leafTurn(text) {
					require.False(t, requestHasTool(req, chattool.ReadMemoryToolName), "%s: leaf without memory keeps read_memory", text)
					require.Zero(t, requestContentCount(req, readOnlyGuidance), "%s: leaf without memory keeps the memory guidance", text)
					requireNoChildMemory(t, req, text, memoryName, memoryDescription, memoryBody, indexTag, summaryMarker)
					require.Equal(t, 1, requireWithheldReadMemoryPairs(t, req, text), "%s: one read_memory call and result", text)
					require.Equal(t, 1, requestContentCount(req, chatd.ForkChildMemoryWithheld), "%s: the old read_memory result is withheld", text)
					wantSummaryWithheld := 0
					if tc.compact {
						wantSummaryWithheld = 1
					}
					require.Equal(t, wantSummaryWithheld, requestContentCount(req, chatd.ForkChildMemorySummaryWithheld), "%s: the summary is withheld", text)
					require.Equal(t, 1, requestContentCount(req, text), "%s: the new message is sent", text)
				}
			}

			// The root chat's prompts are unchanged: it still replays the
			// index it was shown.
			mu.Lock()
			before := len(requests[rootPrompt])
			mu.Unlock()
			_, err = server.SendMessage(ctx, chatd.SendMessageOptions{
				ChatID:    root.ID,
				CreatedBy: user.ID,
				Content:   []codersdk.ChatMessagePart{codersdk.ChatMessageText("root again")},
			})
			require.NoError(t, err)
			waitForChatStatus(ctx, t, db, root.ID, database.ChatStatusWaiting)
			mu.Lock()
			rootReqs := requests[rootPrompt][before:]
			mu.Unlock()
			require.NotEmpty(t, rootReqs, "no root request after the revocation")
			for _, req := range rootReqs {
				require.Equal(t, 1, requestContentCount(req, snapshot), "root replays its index")
				require.Zero(t, requestContentCount(req, chatd.ForkChildMemoryWithheld), "root has a withheld notice")
				require.Zero(t, requestContentCount(req, chatd.ForkChildMemorySummaryWithheld), "root has a withheld summary")
			}

			// The stored history keeps what the leaf saw, model-only rows
			// included.
			storedRows, err := db.GetChatMessagesForPromptByChatID(ctx, leaf)
			require.NoError(t, err)
			var stored strings.Builder
			for _, msg := range storedRows {
				_, _ = stored.Write(msg.Content.RawMessage)
			}
			require.Contains(t, stored.String(), memoryBody, "stored read_memory result")
			require.Contains(t, stored.String(), memoryDescription+`\n`, "stored memory index")
			if tc.compact {
				require.Contains(t, stored.String(), summaryMarker, "stored summary")
			}
			if !tc.disableAfter {
				require.Contains(t, stored.String(), `Removed:\n- `+memoryName, "stored removal update")
			}
			if !tc.clear {
				return
			}

			// A summary of the work after a context clear cannot hold the
			// memory the leaf saw before the clear, so it is sent.
			leafChat, err := db.GetChatByID(ctx, leaf)
			require.NoError(t, err)
			_, err = server.ClearChat(ctx, leafChat)
			require.NoError(t, err)
			leafTurn(clearTexts[0])
			leafChat, err = db.GetChatByID(ctx, leaf)
			require.NoError(t, err)
			_, err = server.CompactChat(ctx, leafChat)
			require.NoError(t, err)
			waitForChatStatus(ctx, t, db, leaf, database.ChatStatusWaiting)
			mu.Lock()
			require.Equal(t, 1, compactions, "one compaction request")
			mu.Unlock()
			for _, req := range leafTurn(clearTexts[1]) {
				require.Equal(t, 1, requestContentCount(req, summaryMarker), "the summary after the clear is not sent")
				require.Zero(t, requestContentCount(req, chatd.ForkChildMemorySummaryWithheld), "the summary after the clear is withheld")
				requireNoChildMemory(t, req, clearTexts[1], memoryName, memoryDescription, memoryBody, indexTag, chatd.ForkChildMemoryWithheld)
			}
		})
	}
}

// requireNoChildMemory checks that the whole request body of req, messages,
// tool calls and tools included, holds none of texts.
func requireNoChildMemory(t *testing.T, req *chattest.OpenAIRequest, label string, texts ...string) {
	t.Helper()
	payload := requestPayload(t, req)
	for _, text := range texts {
		require.NotContains(t, payload, text, "%s: request has %q", label, text)
	}
}

// requestPayload returns the request body of req encoded without HTML
// escapes, so text such as "<project-memory-index" matches.
func requestPayload(t *testing.T, req *chattest.OpenAIRequest) string {
	t.Helper()
	var body any
	require.NoError(t, json.Unmarshal(req.RawBody, &body))
	var out strings.Builder
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	require.NoError(t, enc.Encode(body))
	return out.String()
}

// requireWithheldReadMemoryPairs checks that every read_memory call in the
// chat completions body of req has no arguments and a tool message with its
// ID that holds the withheld notice, and returns the number of calls.
func requireWithheldReadMemoryPairs(t *testing.T, req *chattest.OpenAIRequest, label string) int {
	t.Helper()
	var body struct {
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(req.RawBody, &body))
	require.NotEmpty(t, body.Messages, "%s: not a chat completions request", label)
	calls := 0
	for _, msg := range body.Messages {
		for _, call := range msg.ToolCalls {
			if call.Function.Name != chattool.ReadMemoryToolName {
				continue
			}
			calls++
			require.Equal(t, "assistant", msg.Role, "%s: read_memory call role", label)
			require.NotEmpty(t, call.ID, "%s: read_memory call has no ID", label)
			require.JSONEq(t, `{}`, call.Function.Arguments, "%s: read_memory call keeps its arguments", label)
			results := 0
			for _, result := range body.Messages {
				if result.Role == "tool" && result.ToolCallID == call.ID {
					results++
					require.Contains(t, string(result.Content), chatd.ForkChildMemoryWithheld, "%s: read_memory result is not withheld", label)
				}
			}
			require.Equal(t, 1, results, "%s: read_memory call %s has no single result", label, call.ID)
		}
	}
	return calls
}

func requestHasTool(req *chattest.OpenAIRequest, name string) bool {
	return slices.ContainsFunc(req.Tools, func(tool chattest.OpenAITool) bool {
		return tool.Function.Name == name || tool.Name == name
	})
}

func requestContentCount(req *chattest.OpenAIRequest, text string) int {
	n := 0
	for _, msg := range req.Messages {
		if strings.Contains(msg.Content, text) {
			n++
		}
	}
	return n
}
