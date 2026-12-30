package chatd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// These tests extend TestForkCLIDispatchRedaction to the surfaces it does
// not reach: the next model request, the bridge and the CLI output, the
// parts and logs of a control action, and a hook override. The secret holds
// quotes and backslashes, so it reads differently in every JSON layer.
//
// A script call inside a bash step has no route to a live model request
// yet, because the turn runs only control actions from bash. The request
// test uses a server control action for that reason.

const forkCLIHygieneValue = `Hq7Vw3KpAa9e"\Zt5Nb8Lc2Xj0'/\"Rm6Yd9Gs4Tf1`

// forkCLIHygieneFragments are the runs of forkCLIHygieneValue that no
// encoder changes. A search for the whole secret would miss an escaped one.
var forkCLIHygieneFragments = []string{"Hq7Vw3KpAa9e", "Zt5Nb8Lc2Xj0", "Rm6Yd9Gs4Tf1"}

var (
	forkCLIHygienePlaceholder = secretPlaceholder("ask")
	forkCLIHygieneAnswers     = []forkdb.ChatSecretAnswer{{ToolCallID: "ask", Value: forkCLIHygieneValue}}
)

// requireForkCLIHygiene requires surface to hold no fragment of the secret
// and no UI-only value.
func requireForkCLIHygiene(t *testing.T, surface, s string) {
	t.Helper()
	requireForkCLIHygieneNoSecret(t, surface, s)
	require.NotContains(t, s, forkCLIRedactionUIOnly, "%s holds the UI-only value", surface)
}

// requireForkCLIHygieneNoSecret requires surface to hold no fragment of the
// secret. The journal and the UI read keep the UI-only value.
func requireForkCLIHygieneNoSecret(t *testing.T, surface, s string) {
	t.Helper()
	for _, fragment := range forkCLIHygieneFragments {
		require.NotContains(t, s, fragment, "%s holds the secret", surface)
	}
}

// requireForkCLIHygieneUIRead reads the journal as the UI does. The one
// call holds the user-only result, scrubbed, and its result does not.
func requireForkCLIHygieneUIRead(ctx context.Context, t *testing.T, db database.Store, chatID uuid.UUID, userResult string) {
	t.Helper()
	_, read, _, err := forkclijournal.New(db, quartz.NewReal(), time.Minute).Snapshot(ctx, chatID, forkclijournal.Page{}, 10)
	require.NoError(t, err)
	require.Len(t, read, 1)
	requireForkCLIHygieneNoSecret(t, "UI read", forkCLIRedactionJSON(t, read[0]))
	requireForkCLIHygiene(t, "UI read result", forkCLIRedactionJSON(t, read[0].Result))
	if userResult == "" {
		require.Empty(t, read[0].UserResult)
		return
	}
	require.JSONEq(t, userResult, string(read[0].UserResult), "the UI reads the user-only result")
}

// forkCLIHygieneEscaped is text that holds the secret plain, in a JSON
// string and in a JSON string inside a JSON string.
func forkCLIHygieneEscaped(t *testing.T) string {
	t.Helper()
	once := forkCLIRedactionJSON(t, map[string]string{"token": forkCLIHygieneValue})
	return "plain " + forkCLIHygieneValue + "\n" + once + "\n" + forkCLIRedactionJSON(t, map[string]string{"body": once})
}

// forkCLIHygieneOutcome is one way a tool returns the secret.
type forkCLIHygieneOutcome struct {
	name   string
	status forkclitool.CallStatus
	run    func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error)
}

// forkCLIHygieneOutcomes return the escaped secret as a result with a
// UI-only projection, as an error result and as a run error.
func forkCLIHygieneOutcomes(t *testing.T) []forkCLIHygieneOutcome {
	t.Helper()
	escaped := forkCLIHygieneEscaped(t)
	return []forkCLIHygieneOutcome{
		{name: "Result", status: forkclitool.CallCompleted, run: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return chattool.WithUserResult(fantasy.NewTextResponse(escaped), map[string]string{"shown": forkCLIHygieneValue, "ui_only": forkCLIRedactionUIOnly}), nil
		}},
		{name: "ErrorResult", status: forkclitool.CallError, run: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextErrorResponse(escaped), nil
		}},
		{name: "RunError", status: forkclitool.CallError, run: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.ToolResponse{}, xerrors.Errorf("boom %s %q", escaped, forkCLIHygieneValue)
		}},
	}
}

// TestForkCLIHygieneProviderRequest runs a bash step whose tool handles the
// secret on a running server, and checks everything the next model request
// sends and everything the step left in the database and the hooks.
func TestForkCLIHygieneProviderRequest(t *testing.T) {
	t.Parallel()
	for _, tt := range forkCLIHygieneOutcomes(t) {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			inner := newForkCLITestTool(forkCLIListTemplates)
			inner.params = map[string]any{"query": map[string]any{"type": "string"}}
			inner.run = tt.run
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				control: forkCLIControlScope(),
				steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, "coder tool "+forkCLIListTemplates+" --query '"+forkCLIHygienePlaceholder+"'")},
				wrapControl: func(tool fantasy.AgentTool) fantasy.AgentTool {
					if tool.Info().Name != forkCLIListTemplates {
						return tool
					}
					return secretAnswerTool{AgentTool: inner, answers: forkCLIHygieneAnswers}
				},
			})
			f.wait(t, database.ChatStatusWaiting)
			require.Equal(t, []string{`{"query":"` + forkCLIHygienePlaceholder + `"}`}, inner.calls())

			require.Len(t, f.streams(), 2)
			next := f.streams()[1]
			require.Contains(t, promptLoadRequestText(t, next), "plain "+forkCLIHygienePlaceholder, "the model sees the scrubbed output")
			for _, req := range f.recorder.all() {
				requireForkCLIHygiene(t, "model request", string(req.System))
				requireForkCLIHygiene(t, "model request", forkCLIRedactionJSON(t, req.Messages))
			}

			var persisted strings.Builder
			for _, msg := range f.store.allMessages(t, f.chat.ID) {
				_, _ = persisted.Write(msg.Content.RawMessage)
			}
			require.Contains(t, persisted.String(), "plain "+forkCLIHygienePlaceholder)
			requireForkCLIHygiene(t, "chat messages", persisted.String())
			events, err := f.store.fdb.ListChatNestedCallEvents(f.ctx, forkdb.ListChatNestedCallEventsParams{ChatID: f.chat.ID, LimitCount: 100})
			require.NoError(t, err)
			require.NotEmpty(t, events)
			require.Len(t, f.controlRows(t), 1)
			journal := forkCLIRedactionJSON(t, map[string]any{"rows": f.controlRows(t), "events": events})
			requireForkCLIHygieneNoSecret(t, "journal", journal)
			userResult := ""
			if tt.status == forkclitool.CallCompleted {
				require.Contains(t, journal, forkCLIRedactionUIOnly, "the journal keeps the user-only result")
				userResult = `{"shown":"` + forkCLIHygienePlaceholder + `","ui_only":"` + forkCLIRedactionUIOnly + `"}`
			} else {
				require.NotContains(t, journal, forkCLIRedactionUIOnly)
			}
			requireForkCLIHygieneUIRead(f.ctx, t, f.server.db, f.chat.ID, userResult)
			require.Equal(t, forkCLIControlEvents, f.toolEvents(), "every hook saw the call")
			requireForkCLIHygiene(t, "hook events", forkCLIRedactionJSON(t, f.consumer.recorded()))
		})
	}
}

// TestForkCLIHygieneControl checks what a control action that handles the
// secret publishes and logs. The published part is the card the user sees,
// so it alone carries the UI-only projection, with the secret scrubbed.
func TestForkCLIHygieneControl(t *testing.T) {
	t.Parallel()
	for _, tt := range forkCLIHygieneOutcomes(t) {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			c := newForkCLIControlFixture(t, nil)
			sink := &forkCLIRedactionSink{}
			c.d.Logger = slog.Make(sink).Leveled(slog.LevelDebug)
			inner := c.tool(askUserQuestionToolName)
			inner.run = tt.run
			for i, tool := range c.d.Env.Tools {
				if tool.Info().Name == askUserQuestionToolName {
					c.d.Env.Tools[i] = secretAnswerTool{AgentTool: inner, answers: forkCLIHygieneAnswers}
				}
			}
			call := c.call(t, `coder tool ask_user_question --question '`+forkCLIHygienePlaceholder+`'`)
			call.Journal.Logger = c.d.Logger
			var (
				mu    sync.Mutex
				parts []codersdk.ChatMessagePart
			)
			call.Publish = func(_ codersdk.ChatMessageRole, part codersdk.ChatMessagePart) {
				mu.Lock()
				defer mu.Unlock()
				parts = append(parts, part)
			}

			out := c.d.control(ctx, call)
			require.NoError(t, out.Err)
			require.Equal(t, tt.status, out.Result.Status)
			require.Len(t, inner.calls(), 1)
			result := forkCLIRedactionJSON(t, out.Result)
			require.Contains(t, result, "plain "+forkCLIHygienePlaceholder)
			requireForkCLIHygiene(t, "result", result)
			requireForkCLIHygiene(t, "hook results", forkCLIRedactionJSON(t, out.HookResults))

			mu.Lock()
			defer mu.Unlock()
			require.Len(t, parts, 1)
			published := forkCLIRedactionJSON(t, parts[0])
			require.Contains(t, published, forkCLIHygienePlaceholder)
			if tt.status == forkclitool.CallCompleted {
				require.JSONEq(t, `{"shown":"`+forkCLIHygienePlaceholder+`","ui_only":"`+forkCLIRedactionUIOnly+`"}`, string(parts[0].Result))
				published = strings.ReplaceAll(published, forkCLIRedactionUIOnly, "")
			}
			requireForkCLIHygiene(t, "published part", published)

			logs := strings.Join(sink.recorded(), "\n")
			require.Contains(t, logs, "tool execution", "the control: the run is logged")
			if tt.status == forkclitool.CallError {
				require.Contains(t, logs, "plain "+forkCLIHygienePlaceholder, "the scrubbed error is logged")
			}
			requireForkCLIHygiene(t, "logs", logs)
		})
	}
}

// TestForkCLIHygieneBridge calls a tool that takes the secret over the
// bridge of a bash process, and checks each frame the process gets, what
// the CLI prints for it, the start of the process, the report of the bridge
// and the logs.
func TestForkCLIHygieneBridge(t *testing.T) {
	t.Parallel()
	for _, tt := range forkCLIHygieneOutcomes(t) {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			hooks, consumer := newForkCLIHookTrigger(t, nil)
			inner := newForkCLIPathTool("write_file")
			inner.run = tt.run
			d := newForkCLITestDispatcher(t, hooks, secretAnswerTool{AgentTool: inner, answers: forkCLIHygieneAnswers, substitute: true})
			sink := &forkCLIRedactionSink{}
			d.Logger = slog.Make(sink).Leveled(slog.LevelDebug)
			h := newForkCLIBridgeHarness(t, d)
			// A pipe keeps this a script: a lone literal call may not need a
			// process.
			h.req.Process.Command = "coder tool write_file --content '" + forkCLIHygienePlaceholder + "' | cat"
			b, peer := h.startBridged(ctx, t)
			start := forkCLIRedactionJSON(t, testutil.RequireReceive(ctx, t, h.agent.starts))
			require.Contains(t, start, forkCLIHygienePlaceholder)
			requireForkCLIHygiene(t, "bridged start", start)

			frames := []forkclitool.Frame{
				peer.do(ctx, 1, forkclitool.MethodList, forkclitool.ListRequest{Version: forkclitool.Version}),
				peer.do(ctx, 2, forkclitool.MethodDescribe, forkclitool.DescribeRequest{Version: forkclitool.Version, Name: "write_file"}),
				peer.do(ctx, 3, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "write_file",
					`{"path":"/home/coder/`+forkCLIHygienePlaceholder+`","content":"key=`+forkCLIHygienePlaceholder+`"}`)),
			}
			for _, frame := range frames {
				require.Nil(t, frame.Error)
				requireForkCLIHygiene(t, "bridge frame", forkCLIRedactionJSON(t, frame))
			}
			called := forkCLIBridgeResult[forkclitool.CallResult](t, frames[2])
			require.Equal(t, tt.status, called.Status)

			// The tool got the exact value, so its escaping was undone once.
			require.Len(t, inner.calls(), 1)
			var got struct{ Path, Content string }
			require.NoError(t, json.Unmarshal([]byte(inner.calls()[0]), &got))
			require.Equal(t, "/home/coder/"+forkCLIHygieneValue, got.Path)
			require.Equal(t, "key="+forkCLIHygieneValue, got.Content)

			for _, output := range []forktoolcli.Output{forktoolcli.OutputText, forktoolcli.OutputJSON} {
				var stdout, stderr bytes.Buffer
				require.NoError(t, forktoolcli.WriteResult(&stdout, &stderr, output, called))
				if tt.status == forkclitool.CallCompleted {
					require.Contains(t, stdout.String(), "plain "+forkCLIHygienePlaceholder)
					require.Empty(t, stderr.String())
				} else {
					require.Contains(t, stderr.String(), "plain "+forkCLIHygienePlaceholder)
				}
				requireForkCLIHygiene(t, "CLI stdout", stdout.String())
				requireForkCLIHygiene(t, "CLI stderr", stderr.String())
			}

			report := b.Close()
			require.NoError(t, report.Err)
			require.Len(t, report.HookResults, 2)
			requireForkCLIHygiene(t, "bridge report", forkCLIRedactionJSON(t, report.HookResults)+strings.Join(report.touchedPaths, "\n"))
			require.Len(t, consumer.recorded(), 2)
			require.Contains(t, consumer.recorded()[1].Response+consumer.recorded()[1].Error, "plain "+forkCLIHygienePlaceholder)
			requireForkCLIHygiene(t, "hook events", forkCLIRedactionJSON(t, consumer.recorded()))
			logs := strings.Join(sink.recorded(), "\n")
			require.Contains(t, logs, "tool execution", "the control: the run is logged")
			requireForkCLIHygiene(t, "logs", logs)
		})
	}
}

// TestForkCLIHygieneHookOverride has a hook write the placeholder into an
// input that held none. The tool gets the value, and the journal keeps the
// placeholder in the effective input, the touched path and the result.
func TestForkCLIHygieneHookOverride(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkCLIJournalFixture(t)
	override := `{"path":"/home/coder/` + forkCLIHygienePlaceholder + `.env","content":"key=` + forkCLIHygienePlaceholder + `"}`
	hooks, consumer := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
		return http.StatusOK, forkCLIAllowOverride(override)
	})
	inner := newForkCLIPathTool("write_file")
	inner.run = func(_ context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
		return chattool.WithUserResult(fantasy.NewTextResponse("wrote "+call.Input), map[string]string{"ui_only": forkCLIRedactionUIOnly}), nil
	}
	d := newForkCLITestDispatcher(t, hooks, secretAnswerTool{AgentTool: inner, answers: forkCLIHygieneAnswers, substitute: true})
	sink := &forkCLIRedactionSink{}
	d.Logger = slog.Make(sink).Leveled(slog.LevelDebug)
	scope := f.scope(t)
	scope.Logger = d.Logger
	c := f.coordinator(t, d, scope)
	inv := forkCLITestCall("write_file", `{"path":"/home/coder/a.env","content":"none"}`)

	out := c.Call(ctx, inv)
	require.NoError(t, out.Err)
	require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
	require.Len(t, inner.calls(), 1)
	var got struct{ Path, Content string }
	require.NoError(t, json.Unmarshal([]byte(inner.calls()[0]), &got))
	require.Equal(t, "/home/coder/"+forkCLIHygieneValue+".env", got.Path)
	require.Equal(t, "key="+forkCLIHygieneValue, got.Content)
	require.Equal(t, []forkclitool.Content{{Type: "text", Text: "wrote " + override}}, out.Result.Content)

	effective := f.effectiveInput(ctx, t, scope, inv.RequestID)
	require.Equal(t, forkclijournal.InputStored, effective.State)
	require.Equal(t, override, string(effective.Input), "the journal keeps the override as the hook wrote it")
	row, ok := f.row(ctx, t, inv.RequestID)
	require.True(t, ok)
	require.Equal(t, string(agenthooks.EventPreToolUse), row.RewrittenBy)
	require.Equal(t, []string{"/home/coder/" + forkCLIHygienePlaceholder + ".env"}, row.TouchedPaths)
	require.Equal(t, row.TouchedPaths, out.touchedPaths)

	stored := f.stored(ctx, t)
	requireForkCLIHygieneNoSecret(t, "journal", stored)
	require.Contains(t, stored, forkCLIRedactionUIOnly, "the journal keeps the user-only result")
	requireForkCLIHygieneUIRead(ctx, t, f.db, f.chat.ID, `{"ui_only":"`+forkCLIRedactionUIOnly+`"}`)
	require.Len(t, consumer.recorded(), 2)
	require.Contains(t, consumer.recorded()[1].Response, forkCLIHygienePlaceholder)
	requireForkCLIHygiene(t, "hook events", forkCLIRedactionJSON(t, consumer.recorded()))
	requireForkCLIHygiene(t, "hook results", forkCLIRedactionJSON(t, out.HookResults))
	logs := strings.Join(sink.recorded(), "\n")
	require.Contains(t, logs, "tool execution", "the control: the run is logged")
	requireForkCLIHygiene(t, "logs", logs)
}

// forkCLIHygieneConn returns content for each file read.
type forkCLIHygieneConn struct {
	forkCLIRedactionConn
	content string
}

func (c forkCLIHygieneConn) ReadFileLines(_ context.Context, path string, _, _ int64, _ workspacesdk.ReadFileLinesLimits) (workspacesdk.ReadFileLinesResponse, error) {
	c.record("read " + path)
	return workspacesdk.ReadFileLinesResponse{Success: true, FileSize: int64(len(c.content)), TotalLines: 2, LinesRead: 2, Content: c.content}, nil
}

// TestForkCLIHygieneEscapedSecret runs the real file tools, which encode
// their results as JSON, in a child chat whose stored answer has quotes and
// backslashes. Both the model path and the script path scrub it.
func TestForkCLIHygieneEscapedSecret(t *testing.T) {
	t.Parallel()
	ctx := chatdTestContext(t)
	sink := &forkCLIRedactionSink{}
	logger := slog.Make(sink).Leveled(slog.LevelDebug)
	b := newForkCLIParityBase(t,
		withInternalTestServerExperiments(codersdk.Experiments{codersdk.ExperimentForkNestedSubagents}),
		func(cfg *internalTestServerConfig) { cfg.logger = logger },
	)
	child := b.spawnChild(t, b.rootChat(t, database.NullChatPlanMode{}), map[string]any{})
	fdb, err := forkdb.From(b.db)
	require.NoError(t, err)
	require.NoError(t, fdb.InsertChatSecretAnswer(ctx, forkdb.InsertChatSecretAnswerParams{ChatID: child.ID, ToolCallID: "ask", Value: forkCLIHygieneValue}))
	// The file holds the secret plain and inside one, two and three JSON
	// documents. The result of read_file encodes the file once more, so the
	// result holds the secret under one to four layers.
	layers := []string{forkCLIHygieneValue}
	for range 3 {
		layers = append(layers, forkCLIRedactionJSON(t, map[string]string{"token": layers[len(layers)-1]}))
	}
	layers[0] = "plain " + layers[0]
	conn := forkCLIHygieneConn{
		forkCLIRedactionConn: forkCLIRedactionConn{b.conn},
		content:              strings.Join(layers, "\n"),
	}
	b.server.agentConnFn = func(context.Context, uuid.UUID) (workspacesdk.AgentConn, func(), error) {
		return conn, func() {}, nil
	}
	p := newForkCLIParity(t, b.server, b.db, child, b.conn, nil)
	p.cli.Logger = logger

	for _, tc := range []struct {
		tool, input string
		// conn is what the workspace gets, or empty for a read.
		conn   string
		failed bool
	}{
		{tool: "read_file", input: `{"path":"/home/coder/a.txt"}`},
		{tool: "edit_files", input: `{"files":[{"path":"/home/coder/a.txt","edits":[{"old_text":"old","new_text":"key=` + forkCLIHygienePlaceholder + `"}]}]}`, conn: `"new_text":` + forkCLIRedactionJSON(t, "key="+forkCLIHygieneValue)},
		// The connection quotes the content it refuses in its error.
		{tool: "write_file", input: `{"path":"/home/coder/fail.txt","content":"` + forkCLIHygienePlaceholder + `"}`, conn: "write /home/coder/fail.txt " + forkCLIHygieneValue, failed: true},
	} {
		model, modelEffects, cli, cliEffects := p.both(t, tc.tool, tc.input)
		if tc.failed {
			requireForkCLIParityRejected(t, model, modelEffects, cli, cliEffects, forkclitool.CallError, forkclitool.ErrorToolFailed)
		} else {
			requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
		}
		require.Len(t, cliEffects.Conn, 1, tc.tool)
		require.Contains(t, cliEffects.Conn[0], tc.conn, "%s gets the exact value", tc.tool)
		text, _ := forkCLIParityModelText(t, model.Result)
		require.Contains(t, text, forkCLIHygienePlaceholder, tc.tool)
		requireForkCLIHygiene(t, tc.tool+" model result", fmt.Sprintf("%+v", model.Result))
		requireForkCLIHygiene(t, tc.tool+" model parts", forkCLIRedactionJSON(t, model.Parts))
		requireForkCLIHygiene(t, tc.tool+" script result", forkCLIRedactionJSON(t, cli.Result))
		requireForkCLIHygiene(t, tc.tool+" hook events", forkCLIRedactionJSON(t, cliEffects.Hooks))
		if tc.tool == "read_file" {
			// Each layer reads as one placeholder, so no part was left.
			require.Equal(t, len(layers), strings.Count(text, forkCLIHygienePlaceholder), "read_file scrubs every layer")
		}
	}
	logs := strings.Join(sink.recorded(), "\n")
	require.Contains(t, logs, forkCLIHygienePlaceholder, "the scrubbed write error is logged")
	requireForkCLIHygiene(t, "logs", logs)
}
