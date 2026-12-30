package chatd

// This file tests the loop detection of the fork-runaway-guard experiment on
// histories as the generation loop loads them.

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	promtest "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// runawayHistory builds the messages of a chat.
type runawayHistory []database.ChatMessage

func (h *runawayHistory) add(role database.ChatMessageRole, part codersdk.ChatMessagePart) {
	raw, err := json.Marshal([]codersdk.ChatMessagePart{part})
	if err != nil {
		panic(err)
	}
	// An edit leaves a gap, so the next ID follows the last one.
	id := int64(1)
	if len(*h) > 0 {
		id = (*h)[len(*h)-1].ID + 1
	}
	*h = append(*h, database.ChatMessage{ID: id, Role: role, ContentVersion: chatprompt.ContentVersionV1, Content: pqtype.NullRawMessage{RawMessage: raw, Valid: true}})
}

func (h *runawayHistory) user(origin codersdk.ChatPartOrigin, text string) {
	part := codersdk.ChatMessageText(text)
	part.Origin = origin
	h.add(database.ChatMessageRoleUser, part)
}

// bash adds a call that took took and exited with exit.
func (h *runawayHistory) bash(command, output string, exit int, took time.Duration) {
	h.call("bash", command, fmt.Sprintf(`{"success":%t,"exit_code":%d,"output":%q,"wall_duration_ms":%d}`, exit == 0, exit, output, len(*h)), took)
}

// rows adds the rows that the server writes for a step or a hook.
func (h *runawayHistory) rows(rows []chatstate.Message, err error) {
	if err != nil {
		panic(err)
	}
	for _, row := range rows {
		*h = append(*h, database.ChatMessage{ID: (*h)[len(*h)-1].ID + 1, Role: row.Role, Visibility: row.Visibility, Compressed: row.Compressed, ContentVersion: row.ContentVersion, Content: row.Content})
	}
}

// attach adds a bash call whose script attached a file, with the rows of a real
// step: the call, then the file and the result.
func (h *runawayHistory) attach(command string) {
	id := uuid.NewString()
	step := func(content fantasy.Content) {
		commit, err := buildCommitStepMessages(buildCommitStepMessagesInput{step: stepData{Content: []fantasy.Content{content}}})
		h.rows(commit.Messages, err)
	}
	step(fantasy.ToolCallContent{ToolCallID: id, ToolName: "bash", Input: fmt.Sprintf(`{"command":%q}`, command)})
	resp := chattool.WithAttachments(fantasy.NewTextResponse(`{"success":true}`), chattool.AttachmentMetadata{FileID: uuid.New(), MediaType: "image/png", Name: "a.png"})
	step(fantasy.ToolResultContent{ToolCallID: id, ToolName: "bash", ClientMetadata: resp.Metadata, Result: fantasy.ToolResultOutputContentText{Text: resp.Content}})
}

// call adds a call of tool with result, the JSON that the tool returned.
func (h *runawayHistory) call(tool, command, result string, took time.Duration) {
	id, start := uuid.NewString(), time.Unix(int64(len(*h)), 0)
	end := start.Add(took)
	call := codersdk.ChatMessageToolCall(id, tool, json.RawMessage(fmt.Sprintf(`{"command":%q,"description":"try %d"}`, command, len(*h))))
	call.CreatedAt = &start
	h.add(database.ChatMessageRoleAssistant, call)
	part := codersdk.ChatMessageToolResult(id, tool, json.RawMessage(result), false, false)
	part.CreatedAt = &end
	h.add(database.ChatMessageRoleTool, part)
}

// runawaySettingsStore has the settings of every organization, or err.
type runawaySettingsStore struct {
	database.Store
	row   forkdb.ChatOrganizationRunawaySetting
	err   error
	reads int
}

func (s *runawaySettingsStore) ForkUnwrap() database.Store { return s.Store }
func (s *runawaySettingsStore) ForkWrap(inner forkdb.Store) forkdb.Store {
	return runawaySettingsQueries{inner, s}
}

type runawaySettingsQueries struct {
	forkdb.Store
	settings *runawaySettingsStore
}

func (q runawaySettingsQueries) GetChatOrganizationRunawaySettings(context.Context, uuid.UUID) (forkdb.ChatOrganizationRunawaySetting, error) {
	q.settings.reads++
	return q.settings.row, q.settings.err
}

type runawayFixture struct {
	guard *forkRunawayGuard
	reg   *prometheus.Registry
	sink  *testutil.FakeSink
	turns *runnerTurnSpan
	chat  database.Chat
	store *runawaySettingsStore
}

func newRunawayFixture(t *testing.T) runawayFixture {
	sink := testutil.NewFakeSink(t)
	tracer, _ := newStageTestTracer(t)
	reg := prometheus.NewRegistry()
	store := &runawaySettingsStore{Store: database.New(nil)}
	guard := newForkRunawayGuard(sink.Logger(), store, codersdk.Experiments{codersdk.ExperimentForkRunawayGuard}, reg)
	return runawayFixture{guard: guard, reg: reg, sink: sink, turns: newRunnerTurnSpan(tracer, false), chat: database.Chat{ID: uuid.New()}, store: store}
}

// step runs the detection as the generation loop does before each step.
func (f runawayFixture) step(t *testing.T, h runawayHistory) turnToken {
	return f.stepContext(t.Context(), h)
}

func (f runawayFixture) stepContext(ctx context.Context, h runawayHistory) turnToken {
	_, token := f.turns.Ensure(ctx, uuid.Nil, f.chat, time.Unix(int64(lastUserPromptIndex(h)+1), 0))
	f.turns.forkObserveRunaway(ctx, f.guard, token, f.chat, h)
	return token
}

// replay runs a step after each message of h.
func (f runawayFixture) replay(t *testing.T, h runawayHistory) {
	for i := range h {
		f.step(t, h[:i+1])
	}
}

// crossings returns the counted crossings as rule/action, with their number.
func (f runawayFixture) crossings(known string) map[string]int {
	got := map[string]int{}
	for _, rule := range runawayRuleNames {
		for _, action := range []string{"would_hint", "would_pause"} {
			if n := promtest.ToFloat64(f.guard.total.WithLabelValues(rule, action, known)); n > 0 {
				got[rule+"/"+action] = int(n)
			}
		}
	}
	return got
}

// TestForkRunawayRules replays histories and names the limits that each reaches.
func TestForkRunawayRules(t *testing.T) {
	t.Parallel()
	const fast, slow = time.Second, 20 * time.Second
	repeat := func(n int, add func(h *runawayHistory, i int)) func(*runawayHistory) {
		return func(h *runawayHistory) {
			for i := range n {
				add(h, i)
			}
		}
	}
	same := func(h *runawayHistory, _ int) { h.bash("git status", "clean", 0, fast) }
	fail := func(took time.Duration) func(*runawayHistory, int) {
		return func(h *runawayHistory, i int) {
			h.bash("make", fmt.Sprintf("failed after %d ms, see /tmp/job%sx.log", i, uuid.NewString()), 1, took)
		}
	}
	message := func(origin codersdk.ChatPartOrigin, text string) func(*runawayHistory) {
		return func(h *runawayHistory) {
			repeat(10, same)(h)
			h.user(origin, text)
			repeat(10, same)(h)
		}
	}
	hint := func(rule string) map[string]int { return map[string]int{rule + "/would_hint": 1} }
	pause := func(rule string) map[string]int {
		return map[string]int{rule + "/would_hint": 1, rule + "/would_pause": 1}
	}
	none := map[string]int{}
	for name, tc := range map[string]struct {
		history func(*runawayHistory)
		want    map[string]int
	}{
		"SameResultBelow":  {repeat(14, same), none},
		"SameResultHint":   {repeat(15, same), hint("same_result")},
		"SameResultPause":  {repeat(30, same), pause("same_result")},
		"SameFailureBelow": {repeat(9, fail(fast)), none},
		"SameFailurePause": {repeat(20, fail(fast)), pause("same_failure")},
		"SlowFailureBelow": {repeat(29, fail(slow)), none},
		"SlowFailurePause": {repeat(60, fail(slow)), pause("same_failure_slow")},
		"SlowPolling":      {repeat(200, func(h *runawayHistory, _ int) { h.bash("sleep 60; check", "pending", 0, slow) }), none},
		// The output changes, so only the third rule counts. The first call is new.
		"NoNewCommandBelow": {repeat(50, func(h *runawayHistory, i int) { h.bash("ls", fmt.Sprint(i), 0, fast) }), none},
		"NoNewCommandPause": {repeat(101, func(h *runawayHistory, i int) { h.bash("ls", fmt.Sprint(i), 0, fast) }), pause("no_new_command")},
		"IDsAndTimesInCommand": {repeat(15, func(h *runawayHistory, i int) {
			h.bash(fmt.Sprintf("show%s%s 2026-12-26T10:00:%02dZ", strings.Repeat(" ", 1+i%2), uuid.NewString(), i), "ok", 0, fast)
		}), hint("same_result")},
		"OtherNumberIsANewCommand": {repeat(200, func(h *runawayHistory, i int) { h.bash(fmt.Sprintf("sed -n %dp f", i), "ok", 0, fast) }), none},
		"EditAndTest": {repeat(100, func(h *runawayHistory, i int) {
			h.bash(fmt.Sprintf("edit line %d", i), "", 0, fast)
			h.bash("go test", "FAIL", 1, fast)
		}), none},
		// The old command is no longer among the last 50.
		"ForgottenCommand": {repeat(200, func(h *runawayHistory, i int) { h.bash(fmt.Sprintf("step %d", i%51), "ok", 0, fast) }), none},
		// The two commands have different counts, so each call changes the count.
		"LimitCountsOnce": {repeat(1000, func(h *runawayHistory, i int) {
			if i%13 == 0 {
				same(h, i)
			} else {
				h.bash("ls", fmt.Sprint(i), 0, fast)
			}
		}), map[string]int{"same_result/would_hint": 1, "no_new_command/would_hint": 1, "no_new_command/would_pause": 1}},
		// A post_tool_use hook adds context for the model and a notice.
		"HookContextKeeps": {repeat(30, func(h *runawayHistory, i int) {
			same(h, i)
			h.rows(chathooks.EventMessages(&chathooks.Result{ModelContext: "be careful", UserMessage: "checked"}, uuid.Nil))
		}), pause("same_result")},
		"AttachmentKeepsTheCall": {repeat(30, func(h *runawayHistory, _ int) { h.attach("screenshot") }), pause("same_result")},
		// The summary is a user row, followed by a call and its result.
		"CompactionKeeps": {func(h *runawayHistory) {
			repeat(10, same)(h)
			compaction, err := buildCompactionMessages(buildCompactionMessagesInput{toolCallID: "summary", compaction: chatloop.CompactionResult{SystemSummary: "summary"}})
			h.rows(compaction.Messages, err)
			repeat(10, same)(h)
		}, hint("same_result")},
		"OtherToolIsAnotherCommand": {repeat(10, func(h *runawayHistory, _ int) {
			h.call("bash", "ls", `{"output":"a"}`, fast)
			h.call("execute", "ls", `{"output":"a"}`, fast)
		}), none},
		"OtherFieldIsAnotherResult": {repeat(10, func(h *runawayHistory, _ int) {
			h.call("bash", "ls", `{"output":"a"}`, fast)
			h.call("bash", "ls", `{"command":"a"}`, fast)
		}), none},
		"FileFromAPersonStartsAgain": {func(h *runawayHistory) {
			repeat(10, same)(h)
			h.add(database.ChatMessageRoleUser, codersdk.ChatMessageFile(uuid.New(), "image/png", "a.png"))
			repeat(10, same)(h)
		}, none},
		"NewCommandStartsAgain": {func(h *runawayHistory) {
			repeat(15, same)(h)
			h.bash("ls", "a", 0, fast)
			repeat(15, same)(h)
		}, map[string]int{"same_result/would_hint": 2}},
		"PersonStartsAgain":     {message(codersdk.ChatPartOriginUser, "go on"), none},
		"AutomationStartsAgain": {message(codersdk.ChatPartOriginAutomation, "go on"), none},
		"WakeupStartsAgain":     {message(codersdk.ChatPartOriginAgent, "check again"), none},
		"FamilyMessageKeeps":    {message(codersdk.ChatPartOriginAgent, familyMessageEnvelopePrefix+`x">hi</agent-message>`), hint("same_result")},
		"DelegationKeeps":       {message(codersdk.ChatPartOriginDelegation, "go on"), hint("same_result")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var h runawayHistory
			h.user(codersdk.ChatPartOriginUser, "start")
			tc.history(&h)
			f := newRunawayFixture(t)
			f.replay(t, h)
			require.Equal(t, tc.want, f.crossings("true"))
			require.Empty(t, f.crossings("false"))
			recorded := 0
			for _, n := range tc.want {
				recorded += n
			}
			require.Len(t, f.sink.Entries(), recorded)

			// A new runner counts the same, and records nothing again.
			again := newRunawayFixture(t)
			again.step(t, h)
			require.Empty(t, again.crossings("true"))
			require.Equal(t, f.turns.runaway.turn.highest, again.turns.runaway.turn.highest)
		})
	}
}

// TestForkRunawayBashResult runs the bash tool twice for each output. The two
// results name another process, log and duration, and count as the same.
func TestForkRunawayBashResult(t *testing.T) {
	t.Parallel()
	for name, response := range map[string]workspacesdk.ProcessOutputResponse{
		"Truncated":  {ExitCode: forkCLIScriptExit(0), Truncated: &workspacesdk.ProcessTruncation{OriginalBytes: 9, RetainedBytes: 2, OmittedBytes: 7, Strategy: "head_tail"}},
		"Background": {Running: true, TimedOut: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			harness := newForkCLIScriptHarness(t, nil, nil)
			run := func(output string) string {
				harness.agent.output = func(context.Context, string, *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
					answer := response
					answer.Output = output
					return answer, nil
				}
				call := forkCLIBashCall(forkCLIShellJSON(t, "cat big.log"))
				id := uuid.New()
				resp := harness.run(harness.step(ctx, call), id, call)
				require.Contains(t, resp.Content, "/logs/"+id.String()+".log")
				return resp.Content
			}
			crossings := func(results ...string) map[string]int {
				var h runawayHistory
				h.user(codersdk.ChatPartOriginUser, "start")
				for i := range 16 {
					h.call("bash", "cat big.log", results[i%2], time.Second)
				}
				f := newRunawayFixture(t)
				f.replay(t, h)
				return f.crossings("true")
			}
			first := run("a")
			require.Len(t, crossings(first, run("a")), 1)
			require.Empty(t, crossings(first, run("b")))
		})
	}
}

// TestForkRunawayBashFields lists every field of a bash result and whether it
// counts. For a new field, decide whether it differs in each run.
func TestForkRunawayBashFields(t *testing.T) {
	t.Parallel()
	hash := func(tool, result string) uint64 {
		sum, _ := runawayResultHash(codersdk.ChatMessageToolResult("id", tool, json.RawMessage(result), false, false))
		return sum
	}
	counts := map[string]bool{}
	for _, field := range reflect.VisibleFields(reflect.TypeFor[forkCLIBashResult]()) {
		if name, _, _ := strings.Cut(field.Tag.Get("json"), ","); name != "" {
			result := fmt.Sprintf(`{%q:7}`, name)
			counts[name] = hash("bash", result) != hash("bash", `{}`)
			require.NotEqual(t, hash("mcp_tool", result), hash("mcp_tool", `{}`), "another tool can mean something else with %s", name)
		}
	}
	require.Equal(t, map[string]bool{
		"success": true, "output": true, "exit_code": true, "error": true, "truncated": true, "command": true,
		"running": true, "backgrounded": true, "canceled": true, "attachments": true,
		"wall_duration_ms": false, "background_process_id": false, "job": false, "note": false,
	}, counts)
}

// TestForkRunawayRequestID tests that two outputs of coder tool --output json
// are the same with another request ID, and not with another ID or time.
func TestForkRunawayRequestID(t *testing.T) {
	t.Parallel()
	hash := func(tool, output string) uint64 {
		result, err := json.Marshal(map[string]any{"success": true, "output": output})
		require.NoError(t, err)
		sum, _ := runawayResultHash(codersdk.ChatMessageToolResult("id", tool, result, false, false))
		return sum
	}
	output := func(text string) string {
		out, err := json.MarshalIndent(forkclitool.CallResult{Version: forkclitool.Version, RequestID: uuid.New(), Content: []forkclitool.Content{{Text: text}}}, "", "  ")
		require.NoError(t, err)
		return string(out)
	}
	require.Equal(t, hash("bash", output("a")), hash("bash", output("a")))
	require.NotEqual(t, hash("mcp_tool", output("a")), hash("mcp_tool", output("a")))
	for _, format := range []string{"run %s", `{"request_id": %q}`} {
		require.NotEqual(t, hash("bash", output(fmt.Sprintf(format, uuid.New()))), hash("bash", output(fmt.Sprintf(format, uuid.New()))))
		require.NotEqual(t, hash("bash", fmt.Sprintf(format, uuid.New())), hash("bash", fmt.Sprintf(format, uuid.New())))
	}
	require.NotEqual(t, hash("bash", output("2026-12-27T15:00:00Z")), hash("bash", output("2026-12-27T15:00:01Z")))
}

// TestForkRunawayCounts tests the counts of the last call of a window.
func TestForkRunawayCounts(t *testing.T) {
	t.Parallel()
	// Each letter pair is a call: the command, then the result. A capital
	// result is a failure, "!" marks a new command and "~" a slow call.
	parse := func(text string) (window []runawayRecord) {
		for _, call := range strings.Fields(text) {
			record := runawayRecord{command: uint64(call[0]), result: uint64(call[1]), isNew: strings.Contains(call, "!")}
			failed, slow := call[1] < 'a', strings.Contains(call, "~")
			switch {
			case failed && slow:
				record.rule = runawaySameFailureSlow
			case failed:
				record.rule = runawaySameFailure
			case slow:
				record.rule = runawayNoRule
			}
			window = append(window, record)
		}
		return window
	}
	for window, want := range map[string][runawayRuleCount]int{
		"ax!":                    {1, 0, 0, 0},
		"ax! ax ax":              {3, 0, 0, 2},
		"ax! ay ax":              {2, 0, 0, 2},
		"ax! bx! ax bx ax":       {2, 0, 0, 3},
		"ax! ax bx!":             {1, 0, 0, 0},
		"aX! aX aX":              {0, 3, 0, 2},
		"ax! aX ax":              {2, 0, 0, 2},
		"aX~! aX~ aX aX~":        {0, 0, 3, 0},
		"aX~! aX~ aX":            {0, 1, 0, 1},
		"ax! ax ax~ ax":          {3, 0, 0, 2},
		"ax! ax ax~":             {0, 0, 0, 0},
		"ax ax ax":               {3, 0, 0, 3},
		"ax! ax ax bx! ax bx ax": {2, 0, 0, 3},
	} {
		require.Equal(t, want, runawayCounts(parse(window)), window)
	}
}

// TestForkRunawayWindow requires that the state does not grow with a turn,
// and that a new runner gets the same state from the history.
func TestForkRunawayWindow(t *testing.T) {
	t.Parallel()
	f := newRunawayFixture(t)
	var h runawayHistory
	h.user(codersdk.ChatPartOriginUser, "start")
	for i := range 600 {
		// The last 50 calls before the window hold some of its commands.
		h.bash(fmt.Sprintf("command %d", i%7*(i%5)), fmt.Sprint(i%3), i%2, time.Duration(i%4*10)*time.Second)
		if i == 300 {
			// A stopped call has no result.
			h.add(database.ChatMessageRoleAssistant, codersdk.ChatMessageToolCall("stopped", "bash", nil))
		}
		f.step(t, h)
	}
	state := &f.turns.runaway
	require.Len(t, state.window, runawayWindow)
	require.LessOrEqual(t, cap(state.window), 2*runawayWindow)
	require.Empty(t, state.pending)
	again := newRunawayFixture(t)
	again.step(t, h)
	require.Equal(t, state.window, again.turns.runaway.window)

	// A new runner starts at a call, not at the file of its result.
	for range runawayWindow + runawayRecentCalls {
		h.attach("screenshot")
	}
	require.Equal(t, len(h)-3*(runawayWindow+runawayRecentCalls), runawayRebuildStart(h))

	h.user(codersdk.ChatPartOriginUser, "go on")
	h.bash("ls", "a", 0, time.Second)
	require.Equal(t, len(h)-3, runawayRebuildStart(h), "nothing before the message of a person is read")
}

// TestForkRunawayTurnEnd requires one histogram value per rule for each turn
// that called a tool, also for one that a person stopped, and none for a turn
// that goes on in another runner.
func TestForkRunawayTurnEnd(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		end   func(*runnerTurnSpan, turnToken)
		turns uint64
		calls int
	}{
		"Finished": {func(s *runnerTurnSpan, token turnToken) { s.Complete(token); s.Settle(token) }, 1, 7},
		"Stopped": {func(s *runnerTurnSpan, token turnToken) {
			s.Invalidate(token, chatloop.TurnOutcomeInterrupted, nil)
			s.Settle(token)
		}, 1, 7},
		"NewMessage": {func(s *runnerTurnSpan, _ turnToken) {
			s.Ensure(context.Background(), uuid.Nil, database.Chat{ID: uuid.New()}, time.Unix(1000, 0))
		}, 1, 7},
		"RunnerEnds": {func(s *runnerTurnSpan, _ turnToken) { s.End(nil) }, 0, 7},
		// The turn finished before the server stopped.
		"RunnerEndsAfterTurn": {func(s *runnerTurnSpan, token turnToken) { s.Complete(token); s.End(nil) }, 1, 7},
		"NoCalls":             {func(s *runnerTurnSpan, token turnToken) { s.Complete(token); s.Settle(token) }, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRunawayFixture(t)
			var h runawayHistory
			h.user("", "start")
			for range tc.calls {
				h.bash("git status", "clean", 0, time.Second)
			}
			if tc.calls > 0 {
				h.bash("ls", "a", 0, time.Second) // The highest count stays.
			}
			tc.end(f.turns, f.step(t, h))
			families, err := f.reg.Gather()
			require.NoError(t, err)
			var sums []float64
			for _, family := range families {
				for _, metric := range family.GetMetric() {
					require.Equal(t, "false", metric.GetLabel()[0].GetValue(), "origin_known")
					require.Equal(t, tc.turns, metric.GetHistogram().GetSampleCount())
					sums = append(sums, metric.GetHistogram().GetSampleSum())
				}
			}
			if tc.turns == 0 {
				require.Empty(t, sums)
				return
			}
			// In the order of the rule names: no_new_command, same_failure,
			// same_failure_slow, same_result.
			require.Equal(t, []float64{6, 0, 0, 7}, sums)
		})
	}
}

// TestForkRunawayLogs requires that no command, output or message text
// reaches the log, also when a message does not parse.
func TestForkRunawayLogs(t *testing.T) {
	t.Parallel()
	const secret = "hunter2"
	f := newRunawayFixture(t)
	var h runawayHistory
	h.user(codersdk.ChatPartOriginUser, secret)
	for range 30 {
		h.bash("curl -H "+secret, secret, 1, time.Second)
	}
	broken := h[1]
	broken.ID = int64(len(h)) + 1
	broken.Content.RawMessage = []byte(`[{"type":"tool-call","created_at":"` + secret + `"}]`)
	h = append(h, broken)
	f.replay(t, h)
	entries := f.sink.Entries()
	require.Len(t, entries, 3, "a hint, a pause and the broken message")
	for _, entry := range entries {
		require.NotContains(t, fmt.Sprintf("%+v", entry), secret)
	}
}

// TestForkRunawayEdit edits the history of a turn. The calls that the edit
// removed no longer count, also when as many new messages take their place.
func TestForkRunawayEdit(t *testing.T) {
	t.Parallel()
	f := newRunawayFixture(t)
	var h runawayHistory
	same := func(calls int) {
		for range calls {
			h.bash("git status", "clean", 0, time.Second)
			f.step(t, h)
		}
	}
	h.user(codersdk.ChatPartOriginUser, "start")
	same(14)
	h = h[:len(h)-3]
	h[len(h)-1].ID += 1000
	h.user(codersdk.ChatPartOriginUser, "edited")
	h.bash("ls", "a", 0, time.Second)
	f.step(t, h)
	same(14)
	require.Empty(t, f.crossings("true"))
	same(1)
	require.Equal(t, map[string]int{"same_result/would_hint": 1}, f.crossings("true"))
}
