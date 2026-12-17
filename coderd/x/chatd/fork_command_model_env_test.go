package chatd_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/agent/agenttest"
	"github.com/coder/coder/v2/coderd/aibridgedtest"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/provisioner/echo"
	"github.com/coder/coder/v2/testutil"
)

// TestForkCommandModelEnv runs real commands through the execute tool on a
// real workspace agent and checks the model environment each one sees.
func TestForkCommandModelEnv(t *testing.T) {
	t.Parallel()

	t.Run("Enabled", func(t *testing.T) {
		t.Parallel()

		d := newModelEnvDeployment(t, codersdk.Experiments{codersdk.ExperimentForkCommandModelEnv})
		modelA := modelEnv{model: modelEnvModelA, provider: "openai-compat", effort: "low"}
		modelB := modelEnv{model: modelEnvModelB, provider: "anthropic", effort: ""}

		t.Run("SwitchKeepsRunningProcess", func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitSuperLong)
			dir := t.TempDir()

			chat := d.createChat(ctx, t, d.modelA.ID, nil, commandText(t, envCommand(dir, "first")))
			d.awaitFile(ctx, t, chat.ID, dir, "first")
			d.awaitIdle(ctx, t, chat.ID)
			requireModelEnv(t, d, dir, "first", &modelA)

			// The background command starts under model A with effort high
			// and writes its environment only after the switch to B.
			gate := filepath.Join(dir, "go")
			bg := fmt.Sprintf("while [ ! -e %q ]; do sleep 0.1; done; %s", gate, envCommand(dir, "background"))
			d.sendMessage(ctx, t, chat.ID, nil, new("high"), backgroundCommandText(t, bg))
			d.awaitIdle(ctx, t, chat.ID)

			d.sendMessage(ctx, t, chat.ID, &d.modelB.ID, nil, commandText(t, envCommand(dir, "switched")))
			d.awaitFile(ctx, t, chat.ID, dir, "switched")
			d.awaitIdle(ctx, t, chat.ID)
			requireModelEnv(t, d, dir, "switched", &modelB)

			require.NoError(t, os.WriteFile(gate, nil, 0o600))
			d.awaitFile(ctx, t, chat.ID, dir, "background")
			requireModelEnv(t, d, dir, "background", &modelEnv{model: modelEnvModelA, provider: "openai-compat", effort: "high"})
		})

		t.Run("FallbackAfterModelDisabled", func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitSuperLong)
			dir := t.TempDir()

			modelC := d.createModel(ctx, t, d.openAIProvider, modelEnvModelC, false, nil)
			chat := d.createChat(ctx, t, modelC.ID, nil, commandText(t, envCommand(dir, "before")))
			d.awaitFile(ctx, t, chat.ID, dir, "before")
			d.awaitIdle(ctx, t, chat.ID)
			requireModelEnv(t, d, dir, "before", &modelEnv{model: modelEnvModelC, provider: "openai-compat"})

			_, err := d.client.UpdateChatModel(ctx, d.orgID, modelC.ID, codersdk.UpdateChatModelRequest{Enabled: new(false)})
			require.NoError(t, err)
			d.sendMessage(ctx, t, chat.ID, nil, nil, commandText(t, envCommand(dir, "after")))
			d.awaitFile(ctx, t, chat.ID, dir, "after")
			d.awaitIdle(ctx, t, chat.ID)
			requireModelEnv(t, d, dir, "after", &modelA)
		})

		t.Run("ChildOverride", func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitSuperLong)
			dir := t.TempDir()

			spawn, err := json.Marshal(map[string]string{
				"type":             "general",
				"title":            "child",
				"prompt":           commandText(t, envCommand(dir, "child")),
				"model_config_id":  d.modelA.ID.String(),
				"reasoning_effort": "medium",
			})
			require.NoError(t, err)
			root := d.createChat(ctx, t, d.modelB.ID, nil, commandText(t, envCommand(dir, "root")))
			d.awaitFile(ctx, t, root.ID, dir, "root")
			d.awaitIdle(ctx, t, root.ID)
			requireModelEnv(t, d, dir, "root", &modelB)

			d.sendMessage(ctx, t, root.ID, nil, nil, spawnTrigger+string(spawn))
			d.awaitFile(ctx, t, root.ID, dir, "child")
			d.awaitIdle(ctx, t, root.ID)
			requireModelEnv(t, d, dir, "child", &modelEnv{model: modelEnvModelA, provider: "openai-compat", effort: "medium"})
		})

		t.Run("ConcurrentChats", func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitSuperLong)
			dir := t.TempDir()

			// Both commands run at once on the one agent: each marks
			// itself ready and waits for the gate before it writes.
			gate := filepath.Join(dir, "go")
			barrier := func(name string) string {
				return fmt.Sprintf("touch %q; while [ ! -e %q ]; do sleep 0.1; done; %s",
					filepath.Join(dir, name+".ready"), gate, envCommand(dir, name))
			}
			chatA := d.createChat(ctx, t, d.modelA.ID, new("high"), commandText(t, barrier("a")))
			chatB := d.createChat(ctx, t, d.modelB.ID, nil, commandText(t, barrier("b")))
			for _, name := range []string{"a.ready", "b.ready"} {
				testutil.Eventually(ctx, t, func(context.Context) bool {
					_, err := os.Stat(filepath.Join(dir, name))
					return err == nil
				}, testutil.IntervalFast, "both commands should run")
			}
			require.NoError(t, os.WriteFile(gate, nil, 0o600))
			d.awaitFile(ctx, t, chatA.ID, dir, "a")
			d.awaitFile(ctx, t, chatB.ID, dir, "b")
			d.awaitIdle(ctx, t, chatA.ID)
			d.awaitIdle(ctx, t, chatB.ID)
			requireModelEnv(t, d, dir, "a", &modelEnv{model: modelEnvModelA, provider: "openai-compat", effort: "high"})
			requireModelEnv(t, d, dir, "b", &modelB)
		})
	})

	t.Run("Disabled", func(t *testing.T) {
		t.Parallel()

		d := newModelEnvDeployment(t, nil)
		ctx := testutil.Context(t, testutil.WaitSuperLong)
		dir := t.TempDir()

		chat := d.createChat(ctx, t, d.modelA.ID, nil, commandText(t, envCommand(dir, "off")))
		d.awaitFile(ctx, t, chat.ID, dir, "off")
		d.awaitIdle(ctx, t, chat.ID)
		requireModelEnv(t, d, dir, "off", nil)
	})
}

const (
	modelEnvModelA = "gpt-4o-mini"
	modelEnvModelB = "claude-sonnet-4-5"
	modelEnvModelC = "gpt-4.1-mini"
	// commandTrigger starts a user message that the fake model answers with
	// an execute call of the JSON arguments that follow.
	commandTrigger = "CMD:"
	// spawnTrigger starts a user message that the fake model answers with a
	// spawn_agent call of the JSON arguments that follow, then wait_agent.
	spawnTrigger = "SPAWN:"
)

type modelEnv struct {
	model, provider, effort string
}

type modelEnvDeployment struct {
	client         *codersdk.ExperimentalClient
	orgID          uuid.UUID
	workspaceID    uuid.UUID
	openAIProvider uuid.UUID
	modelA, modelB codersdk.ChatModel
	// secrets must not appear in any command environment.
	secrets []string
}

// newModelEnvDeployment starts coderd with experiments, a workspace with a
// real agent, and two fake providers: model A on openai-compat with a
// reasoning effort, and model B on anthropic without one.
func newModelEnvDeployment(t *testing.T, experiments codersdk.Experiments) *modelEnvDeployment {
	t.Helper()

	dv := coderdtest.DeploymentValues(t)
	for _, experiment := range experiments {
		dv.Experiments = append(dv.Experiments, string(experiment))
	}
	client, _, api := coderdtest.NewWithAPI(t, &coderdtest.Options{
		DeploymentValues:         dv,
		IncludeProvisionerDaemon: true,
	})
	aibridgedtest.StartTestAIBridgeDaemon(t.Context(), t, api, nil)
	user := coderdtest.CreateFirstUser(t, client)
	expClient := codersdk.NewExperimentalClient(client)

	agentToken := uuid.NewString()
	version := coderdtest.CreateTemplateVersion(t, client, user.OrganizationID, &echo.Responses{
		Parse:          echo.ParseComplete,
		ProvisionPlan:  echo.PlanComplete,
		ProvisionApply: echo.ApplyComplete,
		ProvisionGraph: echo.ProvisionGraphWithAgent(agentToken),
	})
	coderdtest.AwaitTemplateVersionJobCompleted(t, client, version.ID)
	template := coderdtest.CreateTemplate(t, client, user.OrganizationID, version.ID)
	workspace := coderdtest.CreateWorkspace(t, client, template.ID)
	coderdtest.AwaitWorkspaceBuildJobCompleted(t, client, workspace.LatestBuild.ID)
	_ = agenttest.New(t, client.URL, agentToken)
	_ = coderdtest.NewWorkspaceAgentWaiter(t, client, workspace.ID).Wait()

	openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("title")
		}
		var messages []fakeTurnMessage
		for _, message := range req.Messages {
			switch message.Role {
			case "user":
				messages = append(messages, fakeTurnMessage{text: message.Content})
			case "tool":
				messages = append(messages, fakeTurnMessage{text: message.Content, toolResult: true})
			}
		}
		tool, args := fakeNextCall(messages)
		if tool == "" {
			return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
		}
		return chattest.OpenAIStreamingResponse(chattest.OpenAIToolCallChunk(tool, args))
	})
	anthropicURL := chattest.NewAnthropic(t, func(req *chattest.AnthropicRequest) chattest.AnthropicResponse {
		if !req.Stream {
			return chattest.AnthropicNonStreamingResponse("title")
		}
		var messages []fakeTurnMessage
		for _, message := range req.Messages {
			if message.Role == "user" {
				messages = append(messages, anthropicTurnMessages(message.Content)...)
			}
		}
		tool, args := fakeNextCall(messages)
		if tool == "" {
			return chattest.AnthropicStreamingResponse(chattest.AnthropicTextChunks("done")...)
		}
		return chattest.AnthropicStreamingResponse(chattest.AnthropicToolCallChunks(tool, args)...)
	})

	d := &modelEnvDeployment{
		client:      expClient,
		orgID:       user.OrganizationID,
		workspaceID: workspace.ID,
		secrets:     []string{coderdtest.TestChatProviderAPIKey, openAIURL, anthropicURL},
	}
	ctx := testutil.Context(t, testutil.WaitLong)
	d.openAIProvider = d.createProvider(ctx, t, codersdk.AIProviderType(coderdtest.TestChatProviderOpenAICompat), openAIURL)
	d.modelA = d.createModel(ctx, t, d.openAIProvider, modelEnvModelA, true, &codersdk.ChatModelCallConfig{
		ReasoningEffort: &codersdk.ChatModelReasoningEffortConfig{Default: new("low"), Max: new("high")},
	})
	anthropicProvider := d.createProvider(ctx, t, codersdk.AIProviderTypeAnthropic, anthropicURL)
	d.modelB = d.createModel(ctx, t, anthropicProvider, modelEnvModelB, false, nil)
	return d
}

func (d *modelEnvDeployment) createProvider(ctx context.Context, t *testing.T, providerType codersdk.AIProviderType, baseURL string) uuid.UUID {
	t.Helper()
	provider, err := d.client.CreateAIProvider(ctx, codersdk.CreateAIProviderRequest{
		Type:    providerType,
		Name:    "test-" + uuid.NewString(),
		BaseURL: baseURL,
		Enabled: true,
		APIKeys: []string{coderdtest.TestChatProviderAPIKey},
	})
	require.NoError(t, err)
	return provider.ID
}

func (d *modelEnvDeployment) createModel(ctx context.Context, t *testing.T, providerID uuid.UUID, name string, isDefault bool, config *codersdk.ChatModelCallConfig) codersdk.ChatModel {
	t.Helper()
	model, err := d.client.CreateChatModel(ctx, d.orgID, codersdk.CreateChatModelRequest{
		AIProviderID: &providerID,
		Model:        name,
		ContextLimit: new(int64(4096)),
		IsDefault:    &isDefault,
		ModelConfig:  config,
	})
	require.NoError(t, err)
	return model
}

func (d *modelEnvDeployment) createChat(ctx context.Context, t *testing.T, modelID uuid.UUID, effort *string, text string) codersdk.Chat {
	t.Helper()
	chat, err := d.client.CreateChat(ctx, codersdk.CreateChatRequest{
		OrganizationID:  d.orgID,
		WorkspaceID:     &d.workspaceID,
		ModelConfigID:   &modelID,
		ReasoningEffort: effort,
		Content:         []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: text}},
	})
	require.NoError(t, err)
	return chat
}

func (d *modelEnvDeployment) sendMessage(ctx context.Context, t *testing.T, chatID uuid.UUID, modelID *uuid.UUID, effort *string, text string) {
	t.Helper()
	_, err := d.client.CreateChatMessage(ctx, chatID, codersdk.CreateChatMessageRequest{
		Content:         []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: text}},
		ModelConfigID:   modelID,
		ReasoningEffort: effort,
	})
	require.NoError(t, err)
}

// awaitFile waits until a command wrote dir/name. The chat must not fail
// meanwhile.
func (d *modelEnvDeployment) awaitFile(ctx context.Context, t *testing.T, chatID uuid.UUID, dir, name string) {
	t.Helper()
	testutil.Eventually(ctx, t, func(ctx context.Context) bool {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
		chat, err := d.client.GetChat(ctx, chatID)
		require.NoError(t, err)
		require.NotEqual(t, codersdk.ChatStatusError, chat.Status, "chat failed: %+v", chat.LastError)
		return false
	}, testutil.IntervalFast, "command should write %s", name)
}

// awaitIdle waits until the chat finished its turn.
func (d *modelEnvDeployment) awaitIdle(ctx context.Context, t *testing.T, chatID uuid.UUID) {
	t.Helper()
	testutil.Eventually(ctx, t, func(ctx context.Context) bool {
		chat, err := d.client.GetChat(ctx, chatID)
		require.NoError(t, err)
		require.NotEqual(t, codersdk.ChatStatusError, chat.Status, "chat failed: %+v", chat.LastError)
		return chat.Status == codersdk.ChatStatusWaiting
	}, testutil.IntervalFast, "chat should finish its turn")
}

// envCommand saves the environment of the command to dir/name. The rename
// keeps a reader from seeing a partial file.
func envCommand(dir, name string) string {
	path := filepath.Join(dir, name)
	return fmt.Sprintf("env > %q && mv %q %q", path+".tmp", path+".tmp", path)
}

// commandText is the user message that makes the fake model run command.
func commandText(t *testing.T, command string) string {
	t.Helper()
	return toolCallText(t, map[string]any{"command": command, "timeout": "5m"})
}

// backgroundCommandText is commandText for a background command.
func backgroundCommandText(t *testing.T, command string) string {
	t.Helper()
	return toolCallText(t, map[string]any{"command": command, "timeout": "5m", "run_in_background": true})
}

func toolCallText(t *testing.T, args map[string]any) string {
	t.Helper()
	data, err := json.Marshal(args)
	require.NoError(t, err)
	return commandTrigger + string(data)
}

// requireModelEnv checks the model variables in the environment that dir/name
// saved. A nil want means none is set. No secret may appear anywhere in it.
func requireModelEnv(t *testing.T, d *modelEnvDeployment, dir, name string, want *modelEnv) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	require.NoError(t, err)
	got := map[string]string{}
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), "=")
		switch {
		case !ok:
		case key == chattool.ForkEnvChatModel, key == chattool.ForkEnvChatModelProvider, key == chattool.ForkEnvChatReasoningEffort:
			got[key] = value
		}
	}
	require.NoError(t, scanner.Err())
	if want == nil {
		assert.Empty(t, got, "%s: the experiment is off", name)
	} else {
		assert.Equal(t, map[string]string{
			chattool.ForkEnvChatModel:           want.model,
			chattool.ForkEnvChatModelProvider:   want.provider,
			chattool.ForkEnvChatReasoningEffort: want.effort,
		}, got, name)
	}
	for _, secret := range d.secrets {
		assert.NotContains(t, string(data), strings.TrimPrefix(secret, "http://"), "%s: command environment leaks a credential or endpoint", name)
	}
}

// fakeTurnMessage is a user text or a tool result of a model request.
type fakeTurnMessage struct {
	text       string
	toolResult bool
}

// fakeNextCall picks the fake model's next tool call from the last trigger
// message and the tool results after it. An empty tool means the turn ends
// with text.
func fakeNextCall(messages []fakeTurnMessage) (tool, args string) {
	last := -1
	var trigger string
	for i, message := range messages {
		if message.toolResult {
			continue
		}
		for _, prefix := range []string{spawnTrigger, commandTrigger} {
			if index := strings.Index(message.text, prefix); index >= 0 {
				last, trigger = i, message.text[index:]
				break
			}
		}
	}
	if last < 0 {
		return "", ""
	}
	var results []string
	for _, message := range messages[last+1:] {
		if message.toolResult {
			results = append(results, message.text)
		}
	}
	prefix := commandTrigger
	if strings.HasPrefix(trigger, spawnTrigger) {
		prefix = spawnTrigger
	}
	var payload json.RawMessage
	if err := json.NewDecoder(strings.NewReader(strings.TrimPrefix(trigger, prefix))).Decode(&payload); err != nil {
		return "", ""
	}
	switch {
	case prefix == commandTrigger && len(results) == 0:
		return chattool.ExecuteToolName, string(payload)
	case prefix == spawnTrigger && len(results) == 0:
		return "spawn_agent", string(payload)
	case prefix == spawnTrigger && len(results) == 1:
		var spawned struct {
			ChatID string `json:"chat_id"`
		}
		if json.Unmarshal([]byte(results[0]), &spawned) != nil || spawned.ChatID == "" {
			return "", ""
		}
		return "wait_agent", fmt.Sprintf(`{"chat_id":%q}`, spawned.ChatID)
	}
	return "", ""
}

// anthropicTurnMessages splits the content of an Anthropic user message into
// texts and tool results.
func anthropicTurnMessages(content json.RawMessage) []fakeTurnMessage {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return []fakeTurnMessage{{text: text}}
	}
	var blocks []struct {
		Type    string          `json:"type"`
		Text    string          `json:"text"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return nil
	}
	var out []fakeTurnMessage
	for _, block := range blocks {
		switch block.Type {
		case "text":
			out = append(out, fakeTurnMessage{text: block.Text})
		case "tool_result":
			out = append(out, fakeTurnMessage{text: anthropicResultText(block.Content), toolResult: true})
		}
	}
	return out
}

func anthropicResultText(content json.RawMessage) string {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return text
	}
	var parts []struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(content, &parts)
	var b strings.Builder
	for _, part := range parts {
		_, _ = b.WriteString(part.Text)
	}
	return b.String()
}
