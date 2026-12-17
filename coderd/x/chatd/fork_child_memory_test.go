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
	)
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
			)
			openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
				if !req.Stream {
					return chattest.OpenAINonStreamingResponse("title")
				}
				var userText string
				var toolResults []string
				for _, message := range req.Messages {
					switch message.Role {
					case "user":
						if userText == "" {
							userText = message.Content
						}
					case "tool":
						toolResults = append(toolResults, message.Content)
					}
				}
				prompt := rootPrompt
				switch {
				case strings.Contains(userText, grandchildPrompt):
					prompt = grandchildPrompt
				case strings.Contains(userText, childPrompt):
					prompt = childPrompt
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

			server := newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
				cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL))
				cfg.Experiments = tc.experiments
			})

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
						requireNoChildMemory(t, req, prompt, memoryName, memoryDescription, indexTag)
					}
				}
				got[prompt] = hasIndex
			}
			leaf, leafPrompt := spawned[rootPrompt], childPrompt
			if tc.childSpawns {
				leaf, leafPrompt = spawned[childPrompt], grandchildPrompt
			}
			mu.Unlock()
			require.Equal(t, tc.want, got)

			if !tc.revoke {
				return
			}
			share(database.ChatACL{})
			// The first turn after the revocation stores the removal update,
			// and the second is a fresh request with no update due. Neither
			// sends the memory the leaf saw before.
			for _, text := range []string{"anything new?", "and now?"} {
				mu.Lock()
				before := len(requests[leafPrompt])
				mu.Unlock()
				_, err = server.SendMessage(ctx, chatd.SendMessageOptions{
					ChatID:    leaf,
					CreatedBy: user.ID,
					Content:   []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)},
				})
				require.NoError(t, err)
				waitForChatStatus(ctx, t, db, leaf, database.ChatStatusWaiting)

				mu.Lock()
				reqs := requests[leafPrompt][before:]
				mu.Unlock()
				require.NotEmpty(t, reqs, "%s: no request after the revocation", text)
				for _, req := range reqs {
					require.False(t, requestHasTool(req, chattool.ReadMemoryToolName), "%s: revoked leaf keeps read_memory", text)
					require.Zero(t, requestContentCount(req, readOnlyGuidance), "%s: revoked leaf keeps the memory guidance", text)
					requireNoChildMemory(t, req, text, memoryName, memoryDescription, indexTag)
					require.Equal(t, 1, requestContentCount(req, chatd.ForkChildMemoryWithheld), "%s: the old read_memory result is withheld", text)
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
			require.Contains(t, stored.String(), `Removed:\n- `+memoryName, "stored removal update")
		})
	}
}

// requireNoChildMemory checks that req carries no memory index message and
// no memory name, description or body.
func requireNoChildMemory(t *testing.T, req *chattest.OpenAIRequest, label string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		require.Zero(t, requestContentCount(req, text), "%s: request has %q", label, text)
	}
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
