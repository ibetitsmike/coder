package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/agent/agentproc"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/toolsdk/workspacetools"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli/forktoolclitest"
	"github.com/coder/coder/v2/testutil"
)

// TestForkCLILiteralResultParity runs each command through the real
// `coder tool` against a bridge that answers with the case's result, into
// the buffer a workspace process keeps, as a shell would run it. The
// literal server route admits the same command and renders the same result.
// Both give the same execute result: the same output, exit code and
// truncation.
func TestForkCLILiteralResultParity(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 3*agentproc.MaxLineLength)
	big := strings.Repeat("line of output\n", 4000)
	cases := []struct {
		name    string
		command string
		// args are the CLI's arguments, or empty for the command's words.
		args   []string
		result forkclitool.CallResult
	}{
		{
			name:    "Success",
			command: "coder tool read_file --path a.txt",
			result:  forkclitool.CallResult{Status: forkclitool.CallCompleted, Content: []forkclitool.Content{{Type: "text", Text: "hello"}}},
		},
		{
			name:    "JSONContent",
			command: "coder tool read_file --path a.txt",
			result:  forkclitool.CallResult{Status: forkclitool.CallCompleted, Content: []forkclitool.Content{{Type: "json", JSON: json.RawMessage(`{ "a" : 1 }`)}}},
		},
		{
			name:    "ToolError",
			command: "coder tool read_file --path a.txt",
			result: forkclitool.CallResult{
				Status: forkclitool.CallError,
				Error:  &forkclitool.Error{Code: forkclitool.ErrorToolFailed, Message: "no such file"},
			},
		},
		{
			name:    "Uncertain",
			command: "coder tool read_file --path a.txt",
			result: forkclitool.CallResult{
				Status: forkclitool.CallUncertain,
				Error:  &forkclitool.Error{Code: forkclitool.ErrorInternal, Message: "the worker was lost"},
			},
		},
		{
			name:    "Notice",
			command: "coder tool read_file --path a.txt",
			result: forkclitool.CallResult{
				Status:  forkclitool.CallCompleted,
				Notices: []string{"the file is large"},
				Content: []forkclitool.Content{{Type: "text", Text: "hello\n"}},
			},
		},
		{
			name:    "JSON",
			command: `coder tool read_file --json '{"path":"a.txt"}' --output json`,
			args:    []string{"read_file", "--json", `{"path":"a.txt"}`, "--output", "json"},
			result: forkclitool.CallResult{
				Status:  forkclitool.CallCompleted,
				Notices: []string{"the file is large"},
				Content: []forkclitool.Content{{Type: "text", Text: "hello"}},
			},
		},
		{
			name:    "JSONToolError",
			command: "coder tool read_file --path a.txt --output json",
			result: forkclitool.CallResult{
				Status: forkclitool.CallError,
				Error:  &forkclitool.Error{Code: forkclitool.ErrorToolFailed, Message: "no such file"},
			},
		},
		{
			name:    "LongLine",
			command: "coder tool read_file --path a.txt",
			result:  forkclitool.CallResult{Status: forkclitool.CallCompleted, Content: []forkclitool.Content{{Type: "text", Text: long}}},
		},
		{
			name:    "Truncated",
			command: "coder tool read_file --path a.txt",
			result:  forkclitool.CallResult{Status: forkclitool.CallCompleted, Content: []forkclitool.Content{{Type: "text", Text: big}}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			d, _ := newForkCLIForegroundDispatcher(t)
			decision := forkCLITestAdmit(t, d, forkCLIShellStopped, tc.command, nil)
			require.Equal(t, forkCLIForegroundLiteral, decision.Kind)

			args := tc.args
			if len(args) == 0 {
				args = strings.Fields(tc.command)[2:]
			}
			shell, sent := forkCLIRunRealCLI(ctx, t, args, tc.result)
			literal := forkCLILiteralResult(fantasy.ToolCallContent{ToolCallID: "call_1", ToolName: forkCLIBashToolName}, decision.Options.Output, sent, 1500*time.Millisecond)
			require.Equal(t, "call_1", literal.ToolCallID)
			text, ok := literal.Result.(fantasy.ToolResultOutputContentText)
			require.True(t, ok, "literal result is %T", literal.Result)
			var got workspacetools.ExecuteResult
			require.NoError(t, json.Unmarshal([]byte(text.Text), &got))
			require.Equal(t, int64(1500), got.WallDurationMs)
			got.WallDurationMs = 0
			require.Equal(t, shell, got)
			switch tc.name {
			case "LongLine":
				require.Nil(t, got.Truncated)
				require.Less(t, len(got.Output), len(long))
			case "Truncated":
				require.NotNil(t, got.Truncated)
				require.Less(t, len(got.Output), len(big))
			}
		})
	}
}

// forkCLIRunRealCLI runs args with the real `coder tool` against a
// bridge that answers its call with result, with stdout and stderr in the
// buffer a workspace process keeps. It returns the execute result a shell
// gives and the result the bridge sent.
func forkCLIRunRealCLI(ctx context.Context, t *testing.T, args []string, result forkclitool.CallResult) (workspacetools.ExecuteResult, forkclitool.CallResult) {
	t.Helper()
	var sent forkclitool.CallResult
	bridge := &forktoolclitest.Bridge{
		Capabilities: []forkclitool.Capability{forkclitool.CapabilityCancel},
		Describe: func(_ context.Context, req forkclitool.DescribeRequest) (forkclitool.DescribeResult, error) {
			return forkclitool.DescribeResult{
				Version:     forkclitool.Version,
				Tool:        forkclitool.ToolSummary{ID: "builtin:" + req.Name, Name: req.Name, Source: forkclitool.SourceBuiltin, Disposition: forkclitool.DispositionWorkspaceCLI},
				InputSchema: json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`),
			}, nil
		},
		Call: func(_ context.Context, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
			sent = result
			sent.Version, sent.RequestID, sent.ToolID = forkclitool.Version, req.RequestID, req.ToolID
			return sent, nil
		},
	}
	buf := agentproc.NewHeadTailBuffer()
	code := forktoolcli.Run(ctx, forktoolcli.Env{
		Stdout: buf,
		Stderr: buf,
		Client: forkclitool.ClientInfo{Name: "coder", Version: "test"},
		Dial: func(context.Context) (io.ReadWriteCloser, error) {
			client, server := net.Pipe()
			serveCtx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = bridge.Serve(serveCtx, server)
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})
			return client, nil
		},
	}, args)
	require.NotEmpty(t, sent.RequestID, "the CLI never sent the call")
	output, truncated := buf.Output()
	return workspacetools.ExitedResult(workspacesdk.ProcessOutputResponse{Output: output, ExitCode: &code, Truncated: truncated}), sent
}

// TestForkCLICancelLiteral checks the interrupt of a bash call that ran as a
// literal server call. A write is canceled on the agent as the tool it
// bound and answers with the bash result the literal call gives. Any other
// literal, and a finished write the agent has no record of, gets the
// default interrupt result.
func TestForkCLICancelLiteral(t *testing.T) {
	t.Parallel()
	const callID = "call_bash"
	source := func(context.Context, *turnEnvironment) (*forkCLITurn, error) {
		return nil, nil //nolint:nilnil // A nil turn means the step has no CLI runtime.
	}
	type fixture struct {
		s     *taskStarter
		db    database.Store
		chat  database.Chat
		msgID int64
		agent *forkCLIScriptAgent
	}
	setup := func(ctx context.Context, t *testing.T) fixture {
		t.Helper()
		db, _ := dbtestutil.NewDB(t)
		user, org, model := seedInternalChatDeps(t, db)
		chat := dbgen.Chat(t, db, database.Chat{OrganizationID: org.ID, OwnerID: user.ID, LastModelConfigID: model.ID})
		ids := forkCLIPauseInsert(ctx, t, db, chat, forkCLIPauseMessage{
			role:  database.ChatMessageRoleAssistant,
			parts: []codersdk.ChatMessagePart{forkCLIPauseCall(t, callID, "coder tool write_file --path /tmp/a.txt --content hi")},
		})
		return fixture{
			s:     &taskStarter{server: &Server{forkCLITurnSource: source}, opts: chatWorkerOptions{Store: db}},
			db:    db,
			chat:  chat,
			msgID: ids[0],
			agent: &forkCLIScriptAgent{},
		}
	}
	// journal records the literal call of toolID for the bash call in state.
	journal := func(ctx context.Context, t *testing.T, f fixture, toolID string, state forkclitool.EventState) uuid.UUID {
		t.Helper()
		fdb, err := forkdb.From(f.db)
		require.NoError(t, err)
		requestID := forkCLIControlRequestID(f.chat.ID, f.msgID, callID)
		input := json.RawMessage(`{}`)
		now := time.Now()
		params := forkdb.InsertChatNestedCallParams{
			RequestID:          requestID,
			ProviderCallID:     callID,
			ActorID:            f.chat.OwnerID,
			ToolID:             toolID,
			InputDigest:        forkclijournal.InputDigest(requestID, input),
			Input:              pqtype.NullRawMessage{RawMessage: input, Valid: true},
			State:              string(state),
			Now:                now,
			ChatID:             f.chat.ID,
			OrganizationID:     f.chat.OrganizationID,
			AssistantMessageID: f.msgID,
		}
		if state.Terminal() {
			result := json.RawMessage(`{"status":"completed"}`)
			params.Result = pqtype.NullRawMessage{RawMessage: result, Valid: true}
			params.ResultDigest = forkclijournal.InputDigest(requestID, result)
			params.FinishedAt = sql.NullTime{Time: now, Valid: true}
		}
		_, err = fdb.InsertChatNestedCall(ctx, params)
		require.NoError(t, err)
		return requestID
	}
	call := func(t *testing.T, command string) fantasy.ToolCallContent {
		t.Helper()
		return fantasy.ToolCallContent{ToolCallID: callID, ToolName: forkCLIBashToolName, Input: forkCLIShellJSON(t, command)}
	}
	cancel := func(ctx context.Context, f fixture, command string) (fantasy.ToolResponse, error) {
		return f.s.forkCLICancelToolCall(ctx, f.agent, f.chat, f.msgID, call(t, command), chattool.ToolCallID(f.chat.ID, f.msgID, callID))
	}
	writeID := string(forkCLISourceBuiltin) + ":" + chattool.WriteFileToolName
	editID := string(forkCLISourceBuiltin) + ":" + chattool.EditFilesToolName

	t.Run("WriteReceived", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setup(ctx, t)
		requestID := journal(ctx, t, f, writeID, forkclitool.EventStarted)
		f.agent.canceled = workspacesdk.CancelToolCallResponse{Received: true, Status: http.StatusOK, ContentType: "application/json", Body: []byte(`{}`)}

		resp, err := cancel(ctx, f, "coder tool write_file --path /tmp/a.txt --content hi --output json")

		require.NoError(t, err)
		result := forkCLIScriptExecuteResult(t, resp)
		require.Equal(t, 0, result.ExitCode)
		var got forkclitool.CallResult
		require.NoError(t, json.Unmarshal([]byte(result.Output), &got), result.Output)
		require.Equal(t, forkclitool.CallCompleted, got.Status)
		require.Equal(t, requestID, got.RequestID)
		require.Equal(t, writeID, got.ToolID)
		require.Equal(t, []forkclitool.Content{{Type: "text", Text: `{"ok":true}`}}, got.Content)
		require.Equal(t, 1, f.agent.counts().cancels)
	})

	t.Run("EditNotReceived", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setup(ctx, t)
		journal(ctx, t, f, editID, forkclitool.EventStarted)

		resp, err := cancel(ctx, f, `coder tool edit_files --json '{"files":[{"path":"/tmp/a.txt","edits":[{"old_text":"a","new_text":"b"}]}]}'`)

		require.NoError(t, err)
		result := forkCLIScriptExecuteResult(t, resp)
		require.Equal(t, forkclitool.ExitToolError, result.ExitCode)
		require.Contains(t, result.Output, "tool call was canceled before it ran; no changes were made")
		require.Equal(t, 1, f.agent.counts().cancels)
	})

	t.Run("FinishedNotReceived", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setup(ctx, t)
		journal(ctx, t, f, writeID, forkclitool.EventCompleted)

		_, err := cancel(ctx, f, "coder tool write_file --path /tmp/a.txt --content hi")

		require.ErrorContains(t, err, "the agent has no record of the finished literal call")
		require.Equal(t, 1, f.agent.counts().cancels)
	})

	t.Run("OtherLiteral", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setup(ctx, t)
		journal(ctx, t, f, string(forkCLISourceBuiltin)+":spawn_agent", forkclitool.EventStarted)

		_, err := cancel(ctx, f, `coder tool spawn_agent --prompt hi`)

		require.ErrorIs(t, err, errForkCLILiteralNoCancel)
		require.ErrorContains(t, err, "cannot be canceled on the agent")
		require.Zero(t, f.agent.counts().cancels)
	})

	t.Run("LookupError", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setup(ctx, t)
		f.s.opts.Store = newForkCLIPauseStore(f.db, xerrors.New("boom"))

		_, err := cancel(ctx, f, "coder tool write_file --path /tmp/a.txt --content hi")

		require.ErrorContains(t, err, "boom")
		require.Zero(t, f.agent.counts().cancels)
	})
}

// TestForkCLIQuietCancelError checks that the cancel of a literal call
// whose tool cannot be canceled logs at debug level, and that any other
// cancel error is left to the caller's warning.
func TestForkCLIQuietCancelError(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	call := fantasy.ToolCallContent{ToolCallID: "call-1", ToolName: forkCLIBashToolName}

	t.Run("NoCancel", func(t *testing.T) {
		t.Parallel()
		sink := testutil.NewFakeSink(t)
		err := xerrors.Errorf("%q: %w", "builtin:spawn_agent", errForkCLILiteralNoCancel)

		require.True(t, forkCLIQuietCancelError(ctx, sink.Logger(), call, err))
		entries := sink.Entries()
		require.Len(t, entries, 1)
		require.Equal(t, slog.LevelDebug, entries[0].Level)
		require.Equal(t, "literal call gets the default interrupt result", entries[0].Message)
	})

	t.Run("RealFailure", func(t *testing.T) {
		t.Parallel()
		sink := testutil.NewFakeSink(t)

		require.False(t, forkCLIQuietCancelError(ctx, sink.Logger(), call, xerrors.New("the agent has no record of the finished literal call")))
		require.Empty(t, sink.Entries())
	})
}
