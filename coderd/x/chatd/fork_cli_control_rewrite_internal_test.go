package chatd

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// forkCLIControlInputs records the input of every run of the tools it
// wraps, by tool name.
type forkCLIControlInputs struct {
	mu     sync.Mutex
	inputs map[string][]string
}

func (r *forkCLIControlInputs) wrap(tool fantasy.AgentTool) fantasy.AgentTool {
	return forkCLIControlInputTool{AgentTool: tool, record: r}
}

func (r *forkCLIControlInputs) ran(name string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.inputs[name]...)
}

func (r *forkCLIControlInputs) all() map[string][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string][]string, len(r.inputs))
	for name, inputs := range r.inputs {
		out[name] = append([]string(nil), inputs...)
	}
	return out
}

type forkCLIControlInputTool struct {
	fantasy.AgentTool
	record *forkCLIControlInputs
}

func (t forkCLIControlInputTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	name := t.Info().Name
	t.record.mu.Lock()
	if t.record.inputs == nil {
		t.record.inputs = map[string][]string{}
	}
	t.record.inputs[name] = append(t.record.inputs[name], call.Input)
	t.record.mu.Unlock()
	return t.AgentTool.Run(ctx, call)
}

// forkCLIInnerRewrite answers the pre_tool_use hook of the bound tool name
// with an allow that replaces its input with override, and every other
// event with "{}".
func forkCLIInnerRewrite(name, override string) func(forkCLIHookEvent) (int, string) {
	return func(event forkCLIHookEvent) (int, string) {
		if event.Type == agenthooks.EventPreToolUse && event.ToolName == name {
			return http.StatusOK, forkCLIAllowOverride(override)
		}
		return http.StatusOK, "{}"
	}
}

// requireForkCLIRewrittenRow checks that row is a completed call of toolID
// that the inner pre_tool_use hook rewrote: the digest is over requested,
// the input the step admitted, and the side table holds effective, the
// exact input the tool ran with.
func requireForkCLIRewrittenRow(ctx context.Context, t *testing.T, db database.Store, row forkdb.ChatNestedCall, toolID, requested, effective string) {
	t.Helper()
	require.Equal(t, toolID, row.ToolID)
	require.Equal(t, string(forkclitool.EventCompleted), row.State)
	require.Equal(t, string(agenthooks.EventPreToolUse), row.RewrittenBy)
	require.Equal(t, forkclijournal.InputDigest(row.RequestID, json.RawMessage(requested)), row.InputDigest)
	got, err := forkclijournal.New(db, nil, 0).EffectiveInput(ctx, forkclitool.JournalKey{
		OrganizationID:     row.OrganizationID,
		ChatID:             row.ChatID,
		AssistantMessageID: row.AssistantMessageID,
		ProviderCallID:     row.ProviderCallID,
		RequestID:          row.RequestID,
	})
	require.NoError(t, err)
	require.Equal(t, forkclijournal.InputStored, got.State)
	require.Equal(t, effective, string(got.Input))
}

// TestForkCLIControlRewriteInner rewrites a server control action in the
// bound tool's pre hook: the tool runs with the rewritten input, the journal
// records the admission under the tool that admitShell chose, the digest is
// over the input the step admitted, and the side table holds the input the
// tool ran with.
func TestForkCLIControlRewriteInner(t *testing.T) {
	t.Parallel()
	var ran forkCLIControlInputs
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:     forkCLIControlScope(),
		steps:       [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIControlCommand)},
		respondAll:  forkCLIInnerRewrite(forkCLIListTemplates, `{"query":"b"}`),
		wrapControl: ran.wrap,
	})
	f.wait(t, database.ChatStatusWaiting)
	require.Equal(t, forkCLIControlEvents, f.toolEvents())
	pre := f.pre()
	require.Len(t, pre, 2)
	require.JSONEq(t, `{"query":"go"}`, pre[1].Input)

	inputs := ran.ran(forkCLIListTemplates)
	require.Len(t, inputs, 1)
	require.JSONEq(t, `{"query":"b"}`, inputs[0])
	f.requireControlRow(t, forkclitool.EventCompleted)
	requireForkCLIRewrittenRow(f.ctx, t, f.store.db, f.controlRows(t)[0], "builtin:"+forkCLIListTemplates, pre[1].Input, inputs[0])
	require.Len(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolResult), 1)
	require.Len(t, f.streams(), 2)
}

// TestForkCLIControlRewriteRetry fails the commit of a rewritten control
// action once, after the call ran: the retry replays the journal's record
// with no hook and no second run, and the side table keeps the input the
// tool ran with.
func TestForkCLIControlRewriteRetry(t *testing.T) {
	t.Parallel()
	var armed, failed atomic.Bool
	var ran forkCLIControlInputs
	rewrite := forkCLIInnerRewrite(forkCLIListTemplates, `{"query":"b"}`)
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIControlCommand)},
		respondAll: func(event forkCLIHookEvent) (int, string) {
			if event.Type == agenthooks.EventPostToolUse && event.ToolName == chattool.ExecuteToolName {
				armed.Store(true)
			}
			return rewrite(event)
		},
		wrapControl: ran.wrap,
		wrap: func(db database.Store) database.Store {
			return forkCLIControlFailStore{Store: db, messages: func() error {
				if armed.CompareAndSwap(true, false) {
					failed.Store(true)
					return xerrors.New("connection reset by peer")
				}
				return nil
			}}
		},
	})
	f.wait(t, database.ChatStatusWaiting)
	require.True(t, failed.Load())
	require.Equal(t, forkCLIControlEvents, f.toolEvents())
	inputs := ran.ran(forkCLIListTemplates)
	require.Len(t, inputs, 1, "the retry replays the journal and does not run the tool again")
	require.Len(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolResult), 1)
	f.requireControlRow(t, forkclitool.EventCompleted)
	requireForkCLIRewrittenRow(f.ctx, t, f.store.db, f.controlRows(t)[0], "builtin:"+forkCLIListTemplates, f.pre()[1].Input, inputs[0])
	streams := f.streams()
	require.Len(t, streams, 2)
	require.Contains(t, promptLoadRequestText(t, streams[1]), "No templates are available to this chat")
}

// TestForkCLIControlRewriteOtherTool rewrites the bash command of a server
// control action to the discovery command: the step refuses the change of
// kind before any inner hook, no tool runs and the journal has no row.
func TestForkCLIControlRewriteOtherTool(t *testing.T) {
	t.Parallel()
	var ran forkCLIControlInputs
	override := forkCLIAllowOverride(forkCLIOverrideCommand(t, "coder tool list"))
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIControlCommand)},
		respondAll: func(event forkCLIHookEvent) (int, string) {
			if event.Type == agenthooks.EventPreToolUse && event.ToolName == chattool.ExecuteToolName {
				return http.StatusOK, override
			}
			return http.StatusOK, "{}"
		},
		wrapControl: ran.wrap,
	})
	f.wait(t, database.ChatStatusWaiting)
	streams := f.streams()
	require.Len(t, streams, 2)
	require.Contains(t, promptLoadRequestText(t, streams[1]), "the rewrite changes how the call runs")
	require.Equal(t, forkCLIControlEvents[:1], f.toolEvents())
	require.Empty(t, ran.all())
	require.Empty(t, f.controlRows(t))
}

// TestForkCLIControlRewriteInvalid rewrites a server control action in the
// bound tool's pre hook to an input its schema refuses: the turn fails as a
// hook dispatch failure and the tool does not run.
func TestForkCLIControlRewriteInvalid(t *testing.T) {
	t.Parallel()
	var ran forkCLIControlInputs
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:     forkCLIControlScope(),
		steps:       [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIControlCommand)},
		respondAll:  forkCLIInnerRewrite(forkCLIListTemplates, `{"query":1}`),
		wrapControl: ran.wrap,
	})
	chat := f.wait(t, database.ChatStatusError)
	require.Contains(t, string(chat.LastError.RawMessage), "hook input override for tool "+forkCLIListTemplates)
	require.Empty(t, ran.all())
	require.Len(t, f.streams(), 1)
	require.NotContains(t, f.toolEvents(), forkCLIToolEvent(agenthooks.EventPostToolUse, forkCLIListTemplates))
	for _, row := range f.controlRows(t) {
		require.Empty(t, row.RewrittenBy)
	}
}

// TestForkCLIControlRewriteAskUserQuestion rewrites the question of a plan
// mode chat in the bound tool's pre hook: the real ask_user_question asks
// the rewritten question, the journal holds it, and the turn ends after it.
func TestForkCLIControlRewriteAskUserQuestion(t *testing.T) {
	t.Parallel()
	const override = `{"questions":[{"header":"h","question":"rewritten?","options":[{"label":"x"},{"label":"y"}]}]}`
	var ran forkCLIControlInputs
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:     forkCLIControlScope(),
		planMode:    true,
		steps:       [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIPauseAsk)},
		respondAll:  forkCLIInnerRewrite(askUserQuestionToolName, override),
		wrapControl: ran.wrap,
	})
	f.wait(t, database.ChatStatusWaiting)
	require.Len(t, f.streams(), 1, "the turn ends after the question")
	inputs := ran.ran(askUserQuestionToolName)
	require.Len(t, inputs, 1)
	require.JSONEq(t, override, inputs[0])
	var requested string
	for _, event := range f.pre() {
		if event.ToolName == askUserQuestionToolName {
			requested = event.Input
		}
	}
	require.Contains(t, requested, `"q?"`)
	rows := f.controlRows(t)
	require.Len(t, rows, 1)
	requireForkCLIRewrittenRow(f.ctx, t, f.store.db, rows[0], forkCLIControlPauseToolID(askUserQuestionToolName), requested, inputs[0])
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 1)
	require.False(t, results[0].IsError, string(results[0].Result))
}

// TestForkCLIControlRewriteNewContext answers new_context's pre hook with
// an input override, which counts as a rewrite even when it keeps the
// input: the journal records the rewrite, and the next step still starts
// the next window, as the unrewritten call does.
func TestForkCLIControlRewriteNewContext(t *testing.T) {
	t.Parallel()
	ready := make(chan struct{})
	var ran forkCLIControlInputs
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:     forkCLIControlScope(),
		experiments: codersdk.Experiments{codersdk.ExperimentForkTokenBudget},
		seed: func(db database.Store, org database.Organization, _ database.ChatModelConfig) {
			setForkTokenBudget(t, db, org.ID, codersdk.ForkTokenBudgetStrategyTokenBudget, codersdk.ForkTokenBudgetFallbackNewWindow)
		},
		onStream: func(i int) {
			if i == 0 {
				<-ready
			}
		},
		steps:       [][]chattest.AnthropicChunk{forkCLIBashStep(t, `coder tool new_context --json '{}'`)},
		respondAll:  forkCLIInnerRewrite(newContextToolName, `{}`),
		wrapControl: ran.wrap,
	})
	_, err := f.store.fdb.WriteChatNote(f.ctx, forkdb.WriteChatNoteParams{
		ChatID: f.chat.ID, Path: chatCheckpointNotePath, Content: "goal: finish", MaxNotes: 10,
	})
	require.NoError(t, err)
	close(ready)
	f.wait(t, database.ChatStatusWaiting)

	inputs := ran.ran(newContextToolName)
	require.Equal(t, []string{`{}`}, inputs)
	var requested string
	for _, event := range f.pre() {
		if event.ToolName == newContextToolName {
			requested = event.Input
		}
	}
	rows := f.controlRows(t)
	require.Len(t, rows, 1)
	requireForkCLIRewrittenRow(f.ctx, t, f.store.db, rows[0], forkCLIControlPauseToolID(newContextToolName), requested, inputs[0])
	streams := f.streams()
	require.Len(t, streams, 2)
	next, err := json.Marshal(streams[1].Messages)
	require.NoError(t, err)
	require.Contains(t, string(next), `\u003ccontext_window id=\"w:2\"\u003e`)
}

// TestForkCLIControlRewriteWorkflowReport rewrites a workflow report in the
// bound tool's pre hook in the child of a live workflow step: the run takes
// the rewritten value, and the child's history yields the same value to a
// resume.
func TestForkCLIControlRewriteWorkflowReport(t *testing.T) {
	t.Parallel()
	var ran forkCLIControlInputs
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:     forkCLIControlScope(),
		experiments: codersdk.Experiments{codersdk.ExperimentForkWorkflows},
		steps: [][]chattest.AnthropicChunk{
			chattest.AnthropicTextChunks("ready"),
			forkCLIBashStep(t, `coder tool workflow_report --answer yes`),
		},
		respondAll:  forkCLIInnerRewrite(workflowReportToolName, `{"answer":"no"}`),
		wrapControl: ran.wrap,
	})
	parent := f.wait(t, database.ChatStatusWaiting)
	run, err := f.server.startWorkflowRun(f.ctx, parent, f.store.model.ID, runWorkflowArgs{
		Script: `def main(args):
    return agent("Answer.", title = "answer", schema = {"type": "object", "properties": {"answer": {"type": "string"}}, "required": ["answer"]})
`,
	}, uuid.New())
	require.NoError(t, err)
	res := testutil.RequireReceive(f.ctx, t, awaitRegistered(f.ctx, t, run))
	require.Equal(t, workflowStatusCompleted, res.Status, res.Error)
	require.JSONEq(t, `{"answer":"no"}`, string(res.Result))
	require.Len(t, res.Steps, 1)

	childID := uuid.MustParse(res.Steps[0].ChatID)
	testutil.Eventually(f.ctx, t, func(ctx context.Context) bool {
		child, err := f.store.db.GetChatByID(ctx, childID)
		return err == nil && child.Status == database.ChatStatusWaiting
	}, testutil.IntervalFast)
	require.NoError(t, WaitUntilIdleForTest(f.ctx, f.server))
	inputs := ran.ran(workflowReportToolName)
	require.Len(t, inputs, 1)
	require.JSONEq(t, `{"answer":"no"}`, inputs[0])
	var requested string
	for _, event := range f.pre() {
		if event.ToolName == workflowReportToolName {
			requested = event.Input
		}
	}
	require.JSONEq(t, `{"answer":"yes"}`, requested)
	rows, err := f.store.fdb.ListChatNestedCalls(f.ctx, forkdb.ListChatNestedCallsParams{ChatID: childID, LimitCount: 100})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	requireForkCLIRewrittenRow(f.ctx, t, f.store.db, rows[0], forkCLIControlPauseToolID(workflowReportToolName), requested, inputs[0])
	got, _, err := workflowStepReport(f.ctx, f.store.db, childID)
	require.NoError(t, err)
	require.JSONEq(t, `{"answer":"no"}`, string(got))
}
