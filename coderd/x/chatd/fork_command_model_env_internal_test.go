//go:build linux

package chatd

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
)

// forkModelEnvPrint prints the model variables that a command sees.
const forkModelEnvPrint = "env | grep -E '^CODER_CHAT_(MODEL|REASONING)' | sort"

const (
	forkModelEnvPlain  = "claude-sonnet-4-20250514" // The seeded model has no effort.
	forkModelEnvEffort = "claude-opus-4-6"
)

func forkModelEnvWant(model, effort string) string {
	return fmt.Sprintf("%s=%s\n%s=anthropic\n%s=%s\n", forkEnvChatModel, model, forkEnvChatModelProvider, forkEnvChatReasoningEffort, effort)
}

// forkModelEnvAsync is a bash step that returns at once, while command waits
// for release and then writes its variables to done.
func forkModelEnvAsync(t *testing.T, release, done string) []chattest.AnthropicChunk {
	t.Helper()
	return chattest.AnthropicToolCallChunks(forkCLIBashToolName, forkCLIScriptAsyncJSON(t,
		fmt.Sprintf("read x < %s; %s > %s", forkCLIE2EQuote(release), forkModelEnvPrint, forkCLIE2EQuote(done)), 0))
}

// forkModelEnvE2E is a chat on a real agent whose model answers a user
// message with the reply of the marker the message holds.
type forkModelEnvE2E struct {
	*forkCLIE2E
	// replies maps a marker to the []chattest.AnthropicChunk it gets.
	replies *sync.Map
	effort  database.ChatModelConfig
}

func newForkModelEnvE2E(t *testing.T, opts forkCLIE2EOptions) forkModelEnvE2E {
	t.Helper()
	replies := &sync.Map{}
	opts.step = func(_ int, req *chattest.AnthropicRequest) (chunks []chattest.AnthropicChunk) {
		last := string(req.Messages[len(req.Messages)-1].Content)
		replies.Range(func(marker, reply any) bool {
			if strings.Contains(last, marker.(string)) {
				chunks = reply.([]chattest.AnthropicChunk)
			}
			return chunks == nil
		})
		return chunks
	}
	f := newForkCLIE2E(t, opts)
	f.wait(t, database.ChatStatusWaiting)
	plain, err := f.db.GetChatModelConfigByID(f.ctx, f.chat.LastModelConfigID)
	require.NoError(t, err)
	options, err := json.Marshal(codersdk.ChatModelCallConfig{
		ReasoningEffort: &codersdk.ChatModelReasoningEffortConfig{Default: new("low"), Max: new("high")},
	})
	require.NoError(t, err)
	return forkModelEnvE2E{forkCLIE2E: f, replies: replies, effort: dbgen.ChatModelConfig(t, f.db, database.ChatModelConfig{
		Model: forkModelEnvEffort, AIProviderID: plain.AIProviderID, OrganizationID: plain.OrganizationID, Options: options,
	})}
}

// send runs one turn on model, or on the model of the chat when it is nil.
func (f forkModelEnvE2E) send(t *testing.T, text string, model uuid.UUID, effort *string) {
	t.Helper()
	_, err := f.server.SendMessage(f.ctx, SendMessageOptions{
		ChatID: f.chat.ID, CreatedBy: f.chat.OwnerID, ModelConfigID: model, ReasoningEffort: effort,
		Content: []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)},
	})
	require.NoError(t, err)
	f.wait(t, database.ChatStatusWaiting)
}

// output runs one turn and returns what its command printed.
func (f forkModelEnvE2E) output(t *testing.T, text string, model uuid.UUID, effort *string) string {
	t.Helper()
	f.send(t, text, model, effort)
	results := f.results(t)
	require.NotEmpty(t, results)
	var result chattool.ExecuteResult
	raw := results[len(results)-1].Result
	require.NoError(t, json.Unmarshal(raw, &result), string(raw))
	return strings.TrimSpace(result.Output) + "\n"
}

// TestForkCommandModelEnv reads the model variables from commands that bash
// runs on a real workspace agent, with the turn source that coderd installs.
func TestForkCommandModelEnv(t *testing.T) {
	t.Parallel()
	on := codersdk.Experiments{codersdk.ExperimentForkCommandModelEnv}

	t.Run("Switch", func(t *testing.T) {
		t.Parallel()
		release, done := forkCLIE2EFIFO(t, "release"), forkCLIE2EFIFO(t, "done")
		f := newForkModelEnvE2E(t, forkCLIE2EOptions{experiments: on, production: true})
		f.replies.Store("RUN-PRINT", forkCLIBashStep(t, forkModelEnvPrint))
		f.replies.Store("RUN-ASYNC", forkModelEnvAsync(t, release, done))
		f.replies.Store("RUN-OWN", forkCLIBashStep(t, "export "+forkEnvChatModel+"=own; "+forkModelEnvPrint))
		plain := f.chat.LastModelConfigID

		require.Equal(t, forkModelEnvWant(forkModelEnvPlain, ""), f.output(t, "RUN-PRINT", uuid.Nil, nil))
		f.send(t, "RUN-ASYNC", f.effort.ID, new("max"))
		require.Equal(t, forkModelEnvWant(forkModelEnvPlain, ""), f.output(t, "RUN-PRINT", plain, nil))
		// The background command started before the switch back, and the
		// maximum of its model lowered the effort.
		forkCLIE2EWrite(f.ctx, t, release)
		require.Equal(t, forkModelEnvWant(forkModelEnvEffort, "high"), forkCLIE2ERead(f.ctx, t, done))
		require.Equal(t, forkModelEnvWant("own", ""), f.output(t, "RUN-OWN", plain, nil))

		streams := f.streams()
		require.Contains(t, string(streams[len(streams)-1].System), forkCommandModelEnvText)
	})

	t.Run("Fallback", func(t *testing.T) {
		t.Parallel()
		f := newForkModelEnvE2E(t, forkCLIE2EOptions{experiments: on, production: true})
		f.replies.Store("RUN-PRINT", forkCLIBashStep(t, forkModelEnvPrint))
		require.Equal(t, forkModelEnvWant(forkModelEnvEffort, "medium"), f.output(t, "RUN-PRINT", f.effort.ID, new("medium")))
		_, err := f.db.UpdateChatModelConfig(f.ctx, database.UpdateChatModelConfigParams{
			ID: f.effort.ID, Model: f.effort.Model, Enabled: false, ContextLimit: f.effort.ContextLimit,
			CompressionThreshold: f.effort.CompressionThreshold, Options: f.effort.Options, AIProviderID: f.effort.AIProviderID,
		})
		require.NoError(t, err)
		require.Equal(t, forkModelEnvWant(forkModelEnvPlain, ""), f.output(t, "RUN-PRINT", uuid.Nil, nil), "the disabled model falls back to the default")
	})

	t.Run("Child", func(t *testing.T) {
		t.Parallel()
		release, done := forkCLIE2EFIFO(t, "release"), forkCLIE2EFIFO(t, "done")
		f := newForkModelEnvE2E(t, forkCLIE2EOptions{experiments: on, production: true, chatOrg: true})
		f.replies.Store("RUN-SPAWN", forkCLIBashStep(t, "coder tool spawn_agent --type general --title child --prompt RUN-CHILD --reasoning_effort medium --model_config_id "+f.effort.ID.String()))
		f.replies.Store("RUN-CHILD", forkModelEnvAsync(t, release, done))
		f.replies.Store("RUN-PRINT", forkCLIBashStep(t, forkModelEnvPrint))
		f.send(t, "RUN-SPAWN", uuid.Nil, nil)
		forkCLIE2EWrite(f.ctx, t, release)
		require.Equal(t, forkModelEnvWant(forkModelEnvEffort, "medium"), forkCLIE2ERead(f.ctx, t, done))
		require.Equal(t, forkModelEnvWant(forkModelEnvPlain, ""), f.output(t, "RUN-PRINT", uuid.Nil, nil))
	})

	t.Run("TwoChats", func(t *testing.T) {
		t.Parallel()
		releaseA, doneA := forkCLIE2EFIFO(t, "release"), forkCLIE2EFIFO(t, "done")
		releaseB, doneB := forkCLIE2EFIFO(t, "release"), forkCLIE2EFIFO(t, "done")
		f := newForkModelEnvE2E(t, forkCLIE2EOptions{experiments: on, production: true})
		f.replies.Store("RUN-A", forkModelEnvAsync(t, releaseA, doneA))
		f.replies.Store("RUN-B", forkModelEnvAsync(t, releaseB, doneB))
		f.send(t, "RUN-A", uuid.Nil, nil)
		_, err := f.server.CreateChat(f.ctx, CreateOptions{
			OrganizationID: f.chat.OrganizationID, OwnerID: f.chat.OwnerID, Title: "b",
			WorkspaceID: f.chat.WorkspaceID, BuildID: f.chat.BuildID, AgentID: f.chat.AgentID,
			ModelConfigID: f.effort.ID, InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("RUN-B")},
		})
		require.NoError(t, err)
		// Each write returns once its command waits, so both run at once.
		forkCLIE2EWrite(f.ctx, t, releaseB)
		require.Equal(t, forkModelEnvWant(forkModelEnvEffort, "low"), forkCLIE2ERead(f.ctx, t, doneB))
		forkCLIE2EWrite(f.ctx, t, releaseA)
		require.Equal(t, forkModelEnvWant(forkModelEnvPlain, ""), forkCLIE2ERead(f.ctx, t, doneA))
	})

	t.Run("Flat", func(t *testing.T) {
		t.Parallel()
		f := newForkModelEnvE2E(t, forkCLIE2EOptions{experiments: on, flat: true})
		f.replies.Store("RUN-PRINT", chattest.AnthropicToolCallChunks(chattool.ExecuteToolName, `{"command":"`+forkModelEnvPrint+`"}`))
		require.Equal(t, forkModelEnvWant(forkModelEnvEffort, "low"), f.output(t, "RUN-PRINT", f.effort.ID, nil))
	})

	t.Run("Off", func(t *testing.T) {
		t.Parallel()
		f := newForkModelEnvE2E(t, forkCLIE2EOptions{experiments: codersdk.Experiments{}, production: true})
		f.replies.Store("RUN-PRINT", forkCLIBashStep(t, "echo model=$"+forkEnvChatModel))
		// A test run by a chat inherits the variables of that chat.
		require.Equal(t, "model="+os.Getenv(forkEnvChatModel)+"\n", f.output(t, "RUN-PRINT", uuid.Nil, nil))
		streams := f.streams()
		require.NotContains(t, string(streams[len(streams)-1].System), forkEnvChatModel)
	})
}

// TestForkCommandModelEnvProvider checks that the provider is the configured
// type and not the provider that the model name implies.
func TestForkCommandModelEnvProvider(t *testing.T) {
	t.Parallel()
	server := &Server{experiments: codersdk.Experiments{codersdk.ExperimentForkCommandModelEnv}}
	require.Equal(t, map[string]string{
		forkEnvChatModel: "gpt-5", forkEnvChatModelProvider: "copilot", forkEnvChatReasoningEffort: "high",
	}, server.forkCommandModelEnv(chatloop.StageModel{ProviderType: "copilot", Provider: "openai", Model: "gpt-5", Effort: "high"}))
}
