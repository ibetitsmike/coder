package chatd

// This file holds the loop detection of the fork-runaway-guard experiment. It
// counts the repeated tool calls of a chat before each model call. In mode
// observe it only records where a hint or a pause would come. In mode pause,
// fork_runaway_pause.go sends the hint and pauses the chat. It never logs a
// command, a result or a hash.
//
// The last calls of the chat are in memory with its runner. A new runner reads
// them again from the history, without recording anything twice.

import (
	"context"
	"encoding/json"
	"hash/maphash"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
)

const (
	// A call that takes this long waits for something. It is not a fast loop.
	runawaySlowCall = 20 * time.Second
	// A command that is not among this many last calls is progress.
	runawayRecentCalls = 50
	// The counts cover this many last calls, so no limit can be higher.
	runawayWindow = codersdk.MaxForkRunawayThreshold
)

type runawayRule uint8

const (
	runawaySameResult runawayRule = iota
	runawaySameFailure
	runawaySameFailureSlow
	runawayNoNewCommand
	runawayRuleCount
	runawayNoRule // a slow call that succeeded
)

var runawayRuleNames = [runawayRuleCount]string{"same_result", "same_failure", "same_failure_slow", "no_new_command"}

// runawayLevel is how far a count got.
type runawayLevel int

const (
	runawayHint runawayLevel = iota + 1
	runawayPause
	runawayLevelCount
)

var runawayActions = [runawayLevelCount]string{runawayHint: "would_hint", runawayPause: "would_pause"}

// runawayLimits has the count at which each rule reaches each level.
type runawayLimits [runawayRuleCount][runawayLevelCount]int

func newRunawayLimits(settings codersdk.ForkRunawaySettingValues) runawayLimits {
	return runawayLimits{
		runawaySameResult:      {runawayHint: int(settings.SameResultHint), runawayPause: int(settings.SameResultPause)},
		runawaySameFailure:     {runawayHint: int(settings.SameFailureHint), runawayPause: int(settings.SameFailurePause)},
		runawaySameFailureSlow: {runawayHint: int(settings.SameFailureSlowHint), runawayPause: int(settings.SameFailureSlowPause)},
		runawayNoNewCommand:    {runawayHint: int(settings.NoNewCommandHint), runawayPause: int(settings.NoNewCommandPause)},
	}
}

// forkRunawayGuard records what the detection finds. It is nil when the
// experiment is off, and nothing is counted then.
type forkRunawayGuard struct {
	logger  slog.Logger
	db      database.Store
	total   *prometheus.CounterVec
	turnMax *prometheus.HistogramVec
}

func newForkRunawayGuard(logger slog.Logger, db database.Store, experiments codersdk.Experiments, registerer prometheus.Registerer) *forkRunawayGuard {
	if !experiments.Enabled(codersdk.ExperimentForkRunawayGuard) {
		return nil
	}
	g := &forkRunawayGuard{
		logger: logger.Named("runaway"),
		db:     db,
		total: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "coderd", Subsystem: "chatd", Name: "runaway_total",
			Help: "Number of times that repeated tool calls reached the count at which a rule acts, or would act in mode observe. origin_known is false when the sender of the last message is not recorded.",
		}, []string{"rule", "action", "origin_known"}),
		turnMax: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "coderd", Subsystem: "chatd", Name: "runaway_turn_max_repeats",
			Help:    "Highest count of repeated tool calls per rule in each turn that called a tool.",
			Buckets: []float64{1, 2, 3, 5, 7, 10, 15, 20, 30, 50, 75, 100, 200},
		}, []string{"rule", "origin_known"}),
	}
	if registerer != nil {
		registerer.MustRegister(g.total, g.turnMax)
	}
	return g
}

// runawayTurn is what the current turn reached so far.
type runawayTurn struct {
	guard       *forkRunawayGuard
	originKnown bool
	calls       int
	highest     [runawayRuleCount]int
}

// runawayCall is a call without a result yet.
type runawayCall struct {
	tool    string
	command uint64
	at      *time.Time
}

// runawayRecord is a finished call. Its hashes are only valid in this process.
type runawayRecord struct {
	command, result uint64
	// rule counts the same command and result.
	rule runawayRule
	// isNew is set when the command is not among the calls right before.
	isNew bool
}

// runawayTracker holds the last calls since the last message of a person. Its
// size does not grow with the turn.
type runawayTracker struct {
	mu sync.Mutex
	// token is the turn that settings and limits were read for.
	token    turnToken
	settings codersdk.ForkRunawaySettingValues
	limits   runawayLimits
	// messages is how many messages of the history it read, and lastID the
	// ID of the last one.
	messages int
	lastID   int64
	turn     runawayTurn
	pending  map[string]runawayCall
	window   []runawayRecord
	// reported is the highest level of each rule that was reached since the
	// last new command. Calls of two commands in turn have two counts, a count
	// goes down when calls leave the window, and the limits can change between
	// turns, so a level can be reached more than once.
	reported [runawayRuleCount]runawayLevel
	// hint and pause come before the next model call. Only mode pause sets
	// them.
	hint, pause *runawayAction
}

// forkObserveRunaway counts the calls of messages, the whole history of the
// chat, that are new since the last step of the turn token. A step without a
// turn, which has token 0, ends right away. The next turn counts its calls.
func (t *runnerTurnSpan) forkObserveRunaway(ctx context.Context, guard *forkRunawayGuard, token turnToken, chat database.Chat, messages []database.ChatMessage) {
	if t == nil || guard == nil || token == 0 {
		return
	}
	turn := t.runaway.observe(ctx, guard, token, chat, messages)
	t.mu.Lock()
	defer t.mu.Unlock()
	if state := t.turns[token]; state != nil {
		state.runaway = turn
	}
}

// forkRecordRunaway writes the histogram when turn ends, also when a person
// stopped it. A turn that ends with its runner goes on in another one.
func (t *runnerTurnSpan) forkRecordRunaway(turn *turnState, outcome chatloop.TurnOutcome) {
	guard := turn.runaway.guard
	if guard == nil || turn.runaway.calls == 0 || (t.shutDown && outcome == chatloop.TurnOutcomeAbandoned) {
		return
	}
	for rule, highest := range turn.runaway.highest {
		guard.turnMax.WithLabelValues(runawayRuleNames[rule], strconv.FormatBool(turn.runaway.originKnown)).Observe(float64(highest))
	}
}

func (t *runawayTracker) observe(ctx context.Context, guard *forkRunawayGuard, token turnToken, chat database.Chat, messages []database.ChatMessage) runawayTurn {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != token {
		settings, err := organizationRunawaySettings(ctx, guard.db, chat.OrganizationID)
		if err != nil {
			guard.logger.Warn(ctx, "use the default runaway settings", slog.F("chat_id", chat.ID), slog.Error(err))
		}
		t.token, t.settings, t.limits = token, settings, newRunawayLimits(settings)
		if settings.Mode != codersdk.ForkRunawayModePause {
			t.hint, t.pause = nil, nil
		}
	}
	if t.settings.Mode == codersdk.ForkRunawayModeOff {
		// A later turn with another mode reads the history again.
		t.reset()
		t.messages = 0
		return runawayTurn{}
	}
	start := t.messages
	// An edit removes messages that were counted.
	rebuild := start == 0 || start > len(messages) || messages[start-1].ID != t.lastID
	if rebuild {
		t.reset()
		start = runawayRebuildStart(messages)
		// The message that the first of these steps answers says who sent it.
		if prompt := lastUserPromptIndex(messages[:start]); prompt >= 0 {
			t.prompt(guard, messages[prompt])
		}
	}
	for _, msg := range messages[start:] {
		if !runawayReads(msg) {
			continue
		}
		if msg.Role == database.ChatMessageRoleUser {
			t.prompt(guard, msg)
			continue
		}
		parts, err := chatprompt.ParseContent(msg)
		if err != nil {
			// The error can hold a part of the message.
			guard.logger.Warn(ctx, "skip a message that does not parse", slog.F("chat_id", chat.ID), slog.F("message_id", msg.ID))
			continue
		}
		if runawayCalls(msg, parts) {
			clear(t.pending)
		}
		for _, part := range parts {
			switch part.Type {
			case codersdk.ChatMessagePartTypeToolCall:
				t.pending[part.ToolCallID] = runawayCall{tool: part.ToolName, command: runawayCommandHash(part), at: part.CreatedAt}
			case codersdk.ChatMessagePartTypeToolResult:
				call, ok := t.pending[part.ToolCallID]
				if !ok {
					continue
				}
				delete(t.pending, part.ToolCallID)
				t.add(call, part)
				for rule, count := range runawayCounts(t.window) {
					t.turn.highest[rule] = max(t.turn.highest[rule], count)
					level := t.reached(rule, count)
					switch {
					case rebuild:
					case t.settings.Mode == codersdk.ForkRunawayModePause:
						t.act(rule, count, level, call.tool)
					case level > 0:
						guard.record(ctx, chat.ID, rule, runawayActions[level], t.limits[rule][level], call.tool, t.turn.originKnown)
					}
				}
			}
		}
	}
	t.messages = len(messages)
	if t.messages > 0 {
		t.lastID = messages[t.messages-1].ID
	}
	return t.turn
}

// reached returns the level of rule that count reaches for the first time
// since the last new command, or 0.
func (t *runawayTracker) reached(rule, count int) runawayLevel {
	level := runawayPause
	for level > 0 && count < t.limits[rule][level] {
		level--
	}
	if level <= t.reported[rule] {
		return 0
	}
	t.reported[rule] = level
	return level
}

func (g *forkRunawayGuard) record(ctx context.Context, chatID uuid.UUID, rule int, action string, count int, tool string, originKnown bool) {
	name := runawayRuleNames[rule]
	g.total.WithLabelValues(name, action, strconv.FormatBool(originKnown)).Inc()
	g.logger.Info(ctx, "repeated tool calls", slog.F("chat_id", chatID), slog.F("rule", name),
		slog.F("action", action), slog.F("count", count), slog.F("tool", tool), slog.F("origin_known", originKnown))
}

// runawayReads reports whether the detection reads msg. It has the rule of
// lastUserPromptIndex for every role. The context that a hook adds for the model
// is a user row, but no prompt. A compaction adds a user row, a call and a
// result that the model did not make.
func runawayReads(msg database.ChatMessage) bool {
	return !msg.Deleted && !msg.Compressed && msg.Visibility != database.ChatMessageVisibilityModel
}

// runawayCalls reports whether msg with parts starts a step with tool calls. The
// files that a tool attaches are in an assistant row of their own, between the
// calls and their results.
func runawayCalls(msg database.ChatMessage, parts []codersdk.ChatMessagePart) bool {
	return msg.Role == database.ChatMessageRoleAssistant && slices.ContainsFunc(parts, func(part codersdk.ChatMessagePart) bool {
		return part.Type == codersdk.ChatMessagePartTypeToolCall
	})
}

// runawayRebuildStart returns where a new runner starts to count: at the last
// message that starts the counts again, or at the step that begins the window.
// The calls right before the window decide which of its commands are new.
func runawayRebuildStart(messages []database.ChatMessage) int {
	start, results := len(messages), 0
	for ; start > 0; start-- {
		msg := messages[start-1]
		switch {
		case !runawayReads(msg):
		case msg.Role == database.ChatMessageRoleTool:
			results++
		case msg.Role == database.ChatMessageRoleAssistant && results >= runawayWindow+runawayRecentCalls:
			if parts, err := chatprompt.ParseContent(msg); err == nil && runawayCalls(msg, parts) {
				return start - 1
			}
		case msg.Role == database.ChatMessageRoleUser:
			if _, resets := runawayPrompt(msg); resets {
				return start - 1
			}
		}
	}
	return start
}

func (t *runawayTracker) reset() {
	t.window, t.pending, t.reported = nil, map[string]runawayCall{}, [runawayRuleCount]runawayLevel{}
	t.hint, t.pause = nil, nil
}

// prompt starts the turn of the user message msg.
func (t *runawayTracker) prompt(guard *forkRunawayGuard, msg database.ChatMessage) {
	known, resets := runawayPrompt(msg)
	t.turn = runawayTurn{guard: guard, originKnown: known}
	if resets {
		t.reset()
	}
}

// runawayPrompt reports whether the sender of the user message msg is known,
// and whether the counts start again. Only a message of another agent keeps
// them: a delegated task, or a family message, which has the envelope that
// the server writes. A wake-up has limits of its own. Without
// fork-versioned-parts the sender is not recorded, so the counts start again.
func runawayPrompt(msg database.ChatMessage) (known, resets bool) {
	parts, err := chatprompt.ParseContent(msg)
	if err != nil {
		return false, true
	}
	for _, part := range parts {
		if part.Type != codersdk.ChatMessagePartTypeText {
			continue
		}
		if part.Origin == "" {
			return false, true
		}
		known = true
		if part.Origin != codersdk.ChatPartOriginDelegation &&
			(part.Origin != codersdk.ChatPartOriginAgent || !strings.HasPrefix(part.Text, familyMessageEnvelopePrefix)) {
			resets = true
		}
	}
	return known, resets || !known
}

// add puts a finished call at the end of the window.
func (t *runawayTracker) add(call runawayCall, result codersdk.ChatMessagePart) {
	hash, failed := runawayResultHash(result)
	record := runawayRecord{command: call.command, result: hash, rule: runawaySameResult}
	slow := call.at != nil && result.CreatedAt != nil && result.CreatedAt.Sub(*call.at) >= runawaySlowCall
	switch {
	case failed && slow:
		record.rule = runawaySameFailureSlow
	case failed:
		record.rule = runawaySameFailure
	case slow:
		record.rule = runawayNoRule
	}
	recent := t.window[max(0, len(t.window)-runawayRecentCalls):]
	record.isNew = !slices.ContainsFunc(recent, func(r runawayRecord) bool { return r.command == record.command })
	if record.isNew {
		t.reported = [runawayRuleCount]runawayLevel{}
		t.hint, t.pause = nil, nil
	}
	if len(t.window) == runawayWindow {
		t.window = slices.Delete(t.window, 0, 1)
	}
	t.window = append(t.window, record)
	t.turn.calls++
}

// runawayCounts returns how often each rule counts the last call of window,
// back to the last new command. A rule that does not count it has 0.
func runawayCounts(window []runawayRecord) [runawayRuleCount]int {
	var counts [runawayRuleCount]int
	last := window[len(window)-1]
	fast := func(r runawayRecord) bool { return r.rule == runawaySameResult || r.rule == runawaySameFailure }
	for _, record := range slices.Backward(window) {
		if last.rule != runawayNoRule && record.command == last.command && record.result == last.result && record.rule == last.rule {
			counts[last.rule]++
		}
		if record.isNew {
			break
		}
		if fast(last) && fast(record) {
			counts[runawayNoNewCommand]++
		}
	}
	return counts
}

var (
	runawaySeed = maphash.MakeSeed()
	// A UUID, a date with a time, or a Unix time.
	runawayVolatile = regexp.MustCompile(`[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}|\d{4}-\d\d-\d\d[T ]\d\d:\d\d(:\d\d(\.\d+)?)?|\b1\d{9}(\d{3})?\b`)
	// A number, or an ID or a date with one.
	runawayNumber = regexp.MustCompile(`[0-9a-fA-F-]*\d[0-9a-fA-F-]*`)
	// The request ID in the output of coder tool --output json, as it stands in
	// the JSON string of a bash result.
	runawayRequestID = regexp.MustCompile(`(\\"version\\":\s*\\"coder-tool/v1\\",(\\n|\s)*\\"request_id\\":\s*\\")[0-9a-f-]+`)
	// The tools that return the fields of a forkCLIBashResult, and the fields
	// that differ in each run: its duration, process, log and a note on them.
	runawayShellTools = []string{forkCLIBashToolName, "execute", "process_output"}
	runawayRunFields  = []string{"wall_duration_ms", "background_process_id", "job", "note"}
)

// runawayCommandHash hashes a call. bash and execute count only the command,
// because a model changes the other arguments freely.
func runawayCommandHash(call codersdk.ChatMessagePart) uint64 {
	command := string(call.Args)
	var shell struct{ Command string }
	if (call.ToolName == forkCLIBashToolName || call.ToolName == "execute") && json.Unmarshal(call.Args, &shell) == nil {
		command = shell.Command
	}
	command = strings.Join(strings.Fields(command), " ")
	return maphash.String(runawaySeed, call.ToolName+"\x00"+runawayVolatile.ReplaceAllString(command, "#"))
}

// runawayResultHash hashes a result and reports whether the call failed. A
// failure is hashed without its numbers, and the result of a command without
// the fields and the request ID of coder tool that differ in each run. Another
// ID or a time can be progress, so it counts.
func runawayResultHash(result codersdk.ChatMessagePart) (uint64, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(result.Result, &fields) != nil {
		fields = map[string]json.RawMessage{"": result.Result}
	}
	is := func(field string, values ...string) bool {
		return len(fields[field]) == 0 || slices.Contains(values, string(fields[field]))
	}
	failed := result.IsError || !is("success", "true") || !is("exit_code", "0", "null") || !is("error", `""`, "null", "false")
	var hash maphash.Hash
	hash.SetSeed(runawaySeed)
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		if slices.Contains(runawayShellTools, result.ToolName) && slices.Contains(runawayRunFields, name) {
			continue
		}
		value := []byte(fields[name])
		switch {
		case failed:
			value = runawayNumber.ReplaceAll(value, []byte("#"))
		case name == "output" && (result.ToolName == forkCLIBashToolName || result.ToolName == "execute"):
			value = runawayRequestID.ReplaceAll(value, []byte("$1"))
		}
		_, _ = hash.WriteString(name + "\x00")
		_, _ = hash.Write(value)
	}
	return hash.Sum64(), failed
}
