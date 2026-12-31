package chatd_test

// This file is fork code: it tests the fork-child-defaults experiment. The
// live tests spawn children from a root whose turn carries a reasoning
// effort other than the model default, and read the reasoning_effort and
// model of each child's real model request. The internal test drives one
// `coder tool spawn_agent` through the dispatcher and reads the child
// chat row.

import (
	"cmp"
	"context"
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
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkChildDefaults spawns children from a root whose turn uses a
// reasoning effort other than the model default, and checks the
// reasoning_effort each child sends to the model and the model and effort of
// the spawn_agent result.
func TestForkChildDefaults(t *testing.T) {
	t.Parallel()

	const (
		rootPrompt       = "ROOT-TASK"
		childPrompt      = "CHILD-TASK"
		grandchildPrompt = "GRANDCHILD-TASK"
	)

	cases := []struct {
		name string
		// experiments are the experiments the server runs with.
		experiments codersdk.Experiments
		// rootEffort is the effort the root chat was created with.
		rootEffort *string
		// spawnArgs are the extra spawn_agent arguments of the root.
		spawnArgs string
		// childSpawns makes the child spawn a grandchild.
		childSpawns bool
		// explicitModel names the model that setup returns in the spawn.
		explicitModel bool
		// setup seeds model overrides or another model. The child must run
		// on the model it returns, or on the root's model if that is empty.
		setup func(t *testing.T, ctx context.Context, db database.Store, user database.User, model database.ChatModelConfig) database.ChatModelConfig
		// want maps a prompt to the reasoning_effort its model request
		// carries. An empty value means the request has no effort.
		want map[string]string
	}{
		{
			name:        "general child keeps the turn effort",
			experiments: codersdk.Experiments{codersdk.ExperimentForkChildDefaults},
			rootEffort:  new("high"),
			spawnArgs:   `"type":"general"`,
			want:        map[string]string{rootPrompt: "high", childPrompt: "high"},
		},
		{
			name:       "experiment off falls back to the model default",
			rootEffort: new("high"),
			spawnArgs:  `"type":"general"`,
			want:       map[string]string{rootPrompt: "high", childPrompt: "low"},
		},
		{
			name:        "explore child keeps the turn effort",
			experiments: codersdk.Experiments{codersdk.ExperimentForkChildDefaults},
			rootEffort:  new("high"),
			spawnArgs:   `"type":"explore"`,
			want:        map[string]string{rootPrompt: "high", childPrompt: "high"},
		},
		{
			name:        "explicit effort wins",
			experiments: codersdk.Experiments{codersdk.ExperimentForkChildDefaults},
			rootEffort:  new("high"),
			spawnArgs:   `"type":"general","reasoning_effort":"medium"`,
			want:        map[string]string{rootPrompt: "high", childPrompt: "medium"},
		},
		{
			name:        "configured override keeps its model and effort",
			experiments: codersdk.Experiments{codersdk.ExperimentForkChildDefaults},
			rootEffort:  new("high"),
			spawnArgs:   `"type":"general"`,
			setup: func(t *testing.T, ctx context.Context, db database.Store, _ database.User, model database.ChatModelConfig) database.ChatModelConfig {
				override := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{
					Model:          "override-model",
					DisplayName:    "Override Model",
					AIProviderID:   model.AIProviderID,
					OrganizationID: model.OrganizationID,
				})
				updateChatModelCallConfig(t, db, override, codersdk.ChatModelCallConfig{
					ReasoningEffort: &codersdk.ChatModelReasoningEffortConfig{
						Default: new("medium"),
						Max:     new("high"),
					},
				})
				_, err := db.UpsertChatOrganizationModelOverride(ctx, database.UpsertChatOrganizationModelOverrideParams{
					OrganizationID: model.OrganizationID,
					Context:        string(codersdk.ChatModelOverrideContextGeneral),
					ModelConfigID:  override.ID,
				})
				require.NoError(t, err)
				return override
			},
			want: map[string]string{rootPrompt: "high", childPrompt: "medium"},
		},
		{
			name:        "configured explore override keeps its model and effort",
			experiments: codersdk.Experiments{codersdk.ExperimentForkChildDefaults},
			rootEffort:  new("high"),
			spawnArgs:   `"type":"explore"`,
			setup: func(t *testing.T, ctx context.Context, db database.Store, _ database.User, model database.ChatModelConfig) database.ChatModelConfig {
				override := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{
					Model:          "override-model",
					DisplayName:    "Override Model",
					AIProviderID:   model.AIProviderID,
					OrganizationID: model.OrganizationID,
				})
				updateChatModelCallConfig(t, db, override, codersdk.ChatModelCallConfig{
					ReasoningEffort: &codersdk.ChatModelReasoningEffortConfig{
						Default: new("medium"),
						Max:     new("high"),
					},
				})
				_, err := db.UpsertChatOrganizationModelOverride(ctx, database.UpsertChatOrganizationModelOverrideParams{
					OrganizationID: model.OrganizationID,
					Context:        string(codersdk.ChatModelOverrideContextExplore),
					ModelConfigID:  override.ID,
				})
				require.NoError(t, err)
				return override
			},
			// The override resolves a model, so its own effort applies and
			// the turn effort is not copied onto it.
			want: map[string]string{rootPrompt: "high", childPrompt: "medium"},
		},
		{
			name:          "explicit other model gets no copied effort",
			experiments:   codersdk.Experiments{codersdk.ExperimentForkChildDefaults},
			rootEffort:    new("high"),
			spawnArgs:     `"type":"general"`,
			explicitModel: true,
			setup: func(t *testing.T, _ context.Context, db database.Store, _ database.User, model database.ChatModelConfig) database.ChatModelConfig {
				explicit := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{
					Model:          "explicit-model",
					AIProviderID:   model.AIProviderID,
					OrganizationID: model.OrganizationID,
				})
				updateChatModelCallConfig(t, db, explicit, codersdk.ChatModelCallConfig{
					ReasoningEffort: &codersdk.ChatModelReasoningEffortConfig{
						Default: new("medium"),
						Max:     new("high"),
					},
				})
				return explicit
			},
			want: map[string]string{rootPrompt: "high", childPrompt: "medium"},
		},
		{
			name:        "personal chat default override keeps the turn effort",
			experiments: codersdk.Experiments{codersdk.ExperimentForkChildDefaults},
			rootEffort:  new("high"),
			spawnArgs:   `"type":"general"`,
			setup: func(t *testing.T, ctx context.Context, db database.Store, user database.User, model database.ChatModelConfig) database.ChatModelConfig {
				require.NoError(t, db.UpsertChatPersonalModelOverridesEnabled(ctx, true))
				_, err := db.UpsertChatUserModelOverride(ctx, database.UpsertChatUserModelOverrideParams{
					UserID:         user.ID,
					OrganizationID: model.OrganizationID,
					Context:        string(codersdk.ChatPersonalModelOverrideContextGeneral),
					Mode:           string(codersdk.ChatPersonalModelOverrideModeChatDefault),
				})
				require.NoError(t, err)
				return database.ChatModelConfig{}
			},
			want: map[string]string{rootPrompt: "high", childPrompt: "high"},
		},
		{
			name:        "effort above the model maximum is clamped",
			experiments: codersdk.Experiments{codersdk.ExperimentForkChildDefaults},
			rootEffort:  new("high"),
			spawnArgs:   `"type":"general","reasoning_effort":"max"`,
			want:        map[string]string{rootPrompt: "high", childPrompt: "high"},
		},
		{
			name:        "reasoning off and no display name",
			experiments: codersdk.Experiments{codersdk.ExperimentForkChildDefaults},
			rootEffort:  new("high"),
			spawnArgs:   `"type":"general"`,
			setup: func(t *testing.T, _ context.Context, db database.Store, _ database.User, model database.ChatModelConfig) database.ChatModelConfig {
				model.DisplayName = ""
				return updateChatModelCallConfig(t, db, model, codersdk.ChatModelCallConfig{
					Capabilities:    codersdk.ChatModelCapabilities{Reasoning: new(false)},
					ReasoningEffort: &codersdk.ChatModelReasoningEffortConfig{Default: new("low"), Max: new("high")},
				})
			},
			want: map[string]string{rootPrompt: "", childPrompt: ""},
		},
		{
			name:        "turn without an effort keeps the model default",
			experiments: codersdk.Experiments{codersdk.ExperimentForkChildDefaults},
			spawnArgs:   `"type":"general"`,
			want:        map[string]string{rootPrompt: "low", childPrompt: "low"},
		},
		{
			name: "nested grandchild keeps the root effort",
			experiments: codersdk.Experiments{
				codersdk.ExperimentForkChildDefaults,
				codersdk.ExperimentForkNestedSubagents,
			},
			rootEffort:  new("high"),
			spawnArgs:   `"type":"general"`,
			childSpawns: true,
			want: map[string]string{
				rootPrompt:       "high",
				childPrompt:      "high",
				grandchildPrompt: "high",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			db, ps := dbtestutil.NewDB(t)
			ctx := testutil.Context(t, testutil.WaitLong)

			var mu sync.Mutex
			got := map[string]string{}
			gotModel := map[string]string{}
			var spawnResult string
			spawnArgs := tc.spawnArgs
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
				var body struct {
					ReasoningEffort string `json:"reasoning_effort"`
				}
				_ = json.Unmarshal(req.RawBody, &body)
				prompt := rootPrompt
				switch {
				case strings.Contains(userText, grandchildPrompt):
					prompt = grandchildPrompt
				case strings.Contains(userText, childPrompt):
					prompt = childPrompt
				}
				mu.Lock()
				if _, ok := got[prompt]; !ok {
					got[prompt] = body.ReasoningEffort
					gotModel[prompt] = req.Model
				}
				if prompt == rootPrompt && len(toolResults) == 1 {
					spawnResult = toolResults[0]
				}
				mu.Unlock()

				spawnThenWait := func(spawnArgs, spawnPrompt string) chattest.OpenAIResponse {
					if len(toolResults) == 0 {
						return chattest.OpenAIStreamingResponse(chattest.OpenAIToolCallChunk("spawn_agent",
							fmt.Sprintf(`{%s,"prompt":%q,"title":"child"}`, spawnArgs, spawnPrompt)))
					}
					if len(toolResults) == 1 {
						var spawned struct {
							ChatID string `json:"chat_id"`
						}
						if err := json.Unmarshal([]byte(toolResults[0]), &spawned); err != nil || spawned.ChatID == "" {
							return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("spawn failed: " + toolResults[0])...)
						}
						return chattest.OpenAIStreamingResponse(chattest.OpenAIToolCallChunk("wait_agent",
							fmt.Sprintf(`{"chat_id":%q}`, spawned.ChatID)))
					}
					return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
				}
				switch prompt {
				case grandchildPrompt:
					return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("grandchild done")...)
				case childPrompt:
					if tc.childSpawns {
						return spawnThenWait(`"type":"general"`, grandchildPrompt)
					}
					return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("child done")...)
				default:
					return spawnThenWait(spawnArgs, childPrompt)
				}
			})
			user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)
			updateChatModelCallConfig(t, db, model, codersdk.ChatModelCallConfig{
				ReasoningEffort: &codersdk.ChatModelReasoningEffortConfig{
					Default: new("low"),
					Max:     new("high"),
				},
			})
			wantChildModel, wantChildName := model.Model, model.DisplayName
			if tc.setup != nil {
				other := tc.setup(t, ctx, db, user, model)
				if other.ID != uuid.Nil {
					wantChildModel, wantChildName = other.Model, cmp.Or(other.DisplayName, other.Model)
				}
				if tc.explicitModel {
					spawnArgs += `,"model_config_id":"` + other.ID.String() + `"`
				}
			}
			server := newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
				cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL))
				cfg.Experiments = tc.experiments
			})

			root, err := server.CreateChat(ctx, chatd.CreateOptions{
				OrganizationID:     org.ID,
				OwnerID:            user.ID,
				Title:              "child-defaults",
				ModelConfigID:      model.ID,
				ReasoningEffort:    tc.rootEffort,
				InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText(rootPrompt)},
			})
			require.NoError(t, err)
			waitForChatStatus(ctx, t, db, root.ID, database.ChatStatusWaiting)

			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, tc.want, got)
			require.Equal(t, wantChildModel, gotModel[childPrompt])

			var spawned map[string]any
			require.NoError(t, json.Unmarshal([]byte(spawnResult), &spawned), spawnResult)
			wantSpawned := map[string]any{"chat_id": spawned["chat_id"], "status": spawned["status"], "title": "child", "type": spawned["type"]}
			if slices.Contains(tc.experiments, codersdk.ExperimentForkChildDefaults) {
				wantSpawned["model"] = wantChildName
				if effort := got[childPrompt]; effort != "" {
					wantSpawned["reasoning_effort"] = effort
				}
			}
			require.Equal(t, wantSpawned, spawned)
		})
	}
}
