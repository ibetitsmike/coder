package coderd_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	acp "github.com/coder/acp-go-sdk"
	"github.com/coder/coder/v2/agent"
	"github.com/coder/coder/v2/agent/agenttest"
	"github.com/coder/coder/v2/agent/usershell"
	"github.com/coder/coder/v2/coderd/aibridgedtest"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbfake"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/provisionersdk/proto"
	"github.com/coder/coder/v2/testutil"
)

// acpLaunchHarnessLog names the file where the test harness writes the
// directory and the text of each prompt.
const acpLaunchHarnessLog = "CODER_TEST_FORK_ACP_LAUNCH_LOG"

// TestForkACPLaunchHarness is the ACP adapter of TestForkACPLaunchEndToEnd,
// which runs the test binary as a harness.
//
//nolint:paralleltest // The adapter owns stdout and exits directly.
func TestForkACPLaunchHarness(t *testing.T) {
	log := os.Getenv(acpLaunchHarnessLog)
	if log == "" {
		t.Skip("only runs as an ACP adapter")
	}
	harness := &acpLaunchHarness{log: log, ready: make(chan struct{})}
	harness.conn = acp.NewAgentSideConnection(harness, os.Stdout, os.Stdin)
	close(harness.ready)
	<-harness.conn.Done()
	os.Exit(0) //nolint:revive // Go test output must stay out of the ACP stream.
}

type acpLaunchHarness struct {
	acp.Agent
	log   string
	conn  *acp.AgentSideConnection
	ready chan struct{}
}

func (*acpLaunchHarness) Initialize(context.Context, acp.InitializeRequest) (acp.InitializeResponse, error) {
	return acp.InitializeResponse{ProtocolVersion: acp.ProtocolVersionNumber}, nil
}

func (*acpLaunchHarness) NewSession(context.Context, acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	return acp.NewSessionResponse{SessionId: acp.SessionId(uuid.NewString())}, nil
}

func (h *acpLaunchHarness) Prompt(ctx context.Context, req acp.PromptRequest) (acp.PromptResponse, error) {
	<-h.ready
	directory, err := os.Getwd()
	if err != nil {
		return acp.PromptResponse{}, err
	}
	log, err := os.OpenFile(h.log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return acp.PromptResponse{}, err
	}
	defer log.Close()
	text := req.Prompt[0].Text.Text
	if _, err := fmt.Fprintf(log, "%s: %s\n", directory, text); err != nil {
		return acp.PromptResponse{}, err
	}
	err = h.conn.SessionUpdate(ctx, acp.SessionNotification{SessionId: req.SessionId, Update: acp.UpdateAgentMessageText("The harness did: " + text)})
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, err
}

type acpLaunchEnvInfo struct {
	usershell.SystemEnvInfo
	home string
}

func (e acpLaunchEnvInfo) HomeDir() (string, error) { return e.home, nil }

// TestForkACPLaunchEndToEnd launches a harness process over the API, with a
// running server, workspace agent and ACP connection. Only the harness and
// the model are fakes.
func TestForkACPLaunchEndToEnd(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell command")
	}
	ctx := testutil.Context(t, testutil.WaitSuperLong)
	var mu sync.Mutex
	var steps []string
	baseURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("Title")
		}
		raw, _ := json.Marshal(req.Messages)
		mu.Lock()
		defer mu.Unlock()
		steps = append(steps, string(raw))
		return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("The model answers.")...)
	})
	client, db, api := newChatClientWithoutAIBridge(t, withACPLaunch(codersdk.ExperimentForkACPLaunch, codersdk.ExperimentChatACPSubagents))
	user := coderdtest.CreateFirstUser(t, client.Client)
	_ = createChatModelWithBaseURL(t, client, baseURL)
	aibridgedtest.StartTestAIBridgeDaemon(t.Context(), t, api, nil)

	home, directory := t.TempDir(), t.TempDir()
	log := filepath.Join(home, "prompts.log")
	binary, err := os.Executable()
	require.NoError(t, err)
	config, err := json.Marshal(map[string]string{"command": fmt.Sprintf("%s='%s' '%s' -test.run='^TestForkACPLaunchHarness$'", acpLaunchHarnessLog, log, binary)})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".coder", "acp"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".coder", "acp", "fake.json"), config, 0o600))
	workspace := dbfake.WorkspaceBuild(t, db, database.WorkspaceTable{OrganizationID: user.OrganizationID, OwnerID: user.UserID}).
		WithAgent(func(agents []*proto.Agent) []*proto.Agent {
			agents[0].Directory = directory
			return agents
		}).Do()
	_ = agenttest.New(t, client.URL, workspace.AgentToken, func(o *agent.Options) { o.EnvInfo = acpLaunchEnvInfo{home: home} })

	launch := func(prompt string, wait codersdk.ForkACPLaunchWait) codersdk.Chat {
		var chat codersdk.Chat
		// The request answers 409 until the workspace is ready.
		testutil.Eventually(ctx, t, func(ctx context.Context) bool {
			var err error
			chat, err = client.CreateChat(ctx, codersdk.CreateChatRequest{
				OrganizationID: user.OrganizationID, WorkspaceID: &workspace.Workspace.ID,
				ACPLaunch: &codersdk.ForkACPLaunch{Version: 1, Agent: "fake", Prompt: prompt, Wait: wait},
			})
			if err != nil {
				require.Equal(t, http.StatusConflict, coderdtest.SDKError(t, err).StatusCode(), err.Error())
			}
			return err == nil
		}, testutil.IntervalFast)
		settled := coderdtest.WaitForChatSettled(ctx, t, api, chat.ID)
		require.Equal(t, database.ChatStatusWaiting, settled.Status, string(settled.LastError.RawMessage))
		return chat
	}
	modelSteps := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(steps)
	}

	_ = launch("first task", codersdk.ForkACPLaunchWaitNone)
	require.Empty(t, modelSteps(), "no model step follows a launch without a wait")
	chat := launch("second task", codersdk.ForkACPLaunchWaitResult)
	require.Len(t, modelSteps(), 1)
	require.Contains(t, modelSteps()[0], "The harness did: second task")
	messages, err := client.GetChatMessages(ctx, chat.ID, nil)
	require.NoError(t, err)
	require.Equal(t, "The model answers.", messages.Messages[0].Content[0].Text)

	// A chat without acp_launch still starts with the model.
	normal, err := client.CreateChat(ctx, codersdk.CreateChatRequest{
		OrganizationID: user.OrganizationID, WorkspaceID: &workspace.Workspace.ID,
		Content: []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: "hello"}},
	})
	require.NoError(t, err)
	require.Nil(t, normal.AgentID)
	require.Equal(t, database.ChatStatusWaiting, coderdtest.WaitForChatSettled(ctx, t, api, normal.ID).Status)
	require.Len(t, modelSteps(), 2)

	var prompts []byte
	testutil.Eventually(ctx, t, func(context.Context) bool {
		prompts, err = os.ReadFile(log)
		return err == nil && strings.Count(string(prompts), "\n") == 2
	}, testutil.IntervalFast)
	require.Equal(t, fmt.Sprintf("%[1]s: first task\n%[1]s: second task\n", directory), string(prompts))
}
