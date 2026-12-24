package chatd

import (
	"context"
	"slices"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// forkCLICoordinator runs the concurrent tool calls of one script with the
// rules of one model step. Calls are ordered by when they reserve a slot,
// which happens after the call is authorized and before its pre tool use
// hooks run. Calls that reach the server at the same time have no defined
// order between them, so the order only binds a call to the calls that
// reserved before it.
//
// A serial tool's call waits until every earlier call has ended and blocks
// every later call until it ends. Calls with the same order key run one
// after another. A call ends after its post tool use hooks. A halting tool
// stops after one of its calls fails. All calls share one limit.
//
// The first turn failure is recorded before the failing call ends, so no
// call that waits for it starts. After a turn failure or Close no call is
// admitted, and running calls are canceled. Calls that do not wait for the
// failing call may already be running and end as canceled or uncertain. The
// bridge of a bash process runs its calls through one coordinator.
//
// A journal replay of a call that a worker claimed takes a slot of its own
// and settles the recorded outcome in it, so it halts and adds its prior
// result as the call did when it ran. A request ID takes at most one slot
// per coordinator.
type forkCLICoordinator struct {
	dispatcher *forkCLIDispatcher
	// grant is the server's grant for the bash call. Every call is checked
	// against it.
	grant forkclitool.Grant
	// journal, when set, binds each request ID to one call across retries.
	journal  *forkCLIJournalScope
	maxCalls int
	scope    context.Context
	stop     context.CancelFunc
	wg       sync.WaitGroup

	mu       sync.Mutex
	closed   bool
	err      error
	seen     map[uuid.UUID]bool
	inFlight int
	billed   []chatloop.BilledInterval
	// barrier is closed when the last serial call settles. shared holds the
	// calls reserved since then.
	barrier    chan struct{}
	shared     []chan struct{}
	keyTail    map[string]chan struct{}
	keyResults map[string][]fantasy.ToolResultContent
	failed     map[string]bool
	// slotted holds the request IDs that took a slot, so a replay of one of
	// them adds nothing a second time.
	slotted map[string]bool
}

func newForkCLICoordinator(ctx context.Context, dispatcher *forkCLIDispatcher, grant forkclitool.Grant, maxCalls int) *forkCLICoordinator {
	scope, stop := context.WithCancel(ctx)
	return &forkCLICoordinator{
		dispatcher: dispatcher,
		grant:      grant,
		maxCalls:   max(maxCalls, 1),
		scope:      scope,
		stop:       stop,
		seen:       make(map[uuid.UUID]bool),
		keyTail:    make(map[string]chan struct{}),
		keyResults: make(map[string][]fantasy.ToolResultContent),
		failed:     make(map[string]bool),
		slotted:    make(map[string]bool),
	}
}

// newForkCLIJournaledCoordinator is newForkCLICoordinator with each call
// claimed in journal. A retry of a request ID replays the recorded outcome
// instead of being refused, and a retry of a call that is still running is
// refused as busy. A scope that cannot journal, or that journals another
// bash call than grant names, is an error, never a coordinator that runs
// calls without the journal.
func newForkCLIJournaledCoordinator(ctx context.Context, dispatcher *forkCLIDispatcher, grant forkclitool.Grant, maxCalls int, journal *forkCLIJournalScope) (*forkCLICoordinator, error) {
	bound, err := journal.bind()
	if err != nil {
		return nil, err
	}
	if bound.Key.OrganizationID != grant.OrganizationID || bound.Key.ChatID != grant.ChatID ||
		bound.Key.ProviderCallID != grant.ParentCallID || bound.ActorID != grant.ActorID ||
		bound.AgentID != grant.AgentID || bound.ProcessID != grant.ProcessID {
		return nil, xerrors.New("the journal scope is not the bash call of the grant")
	}
	c := newForkCLICoordinator(ctx, dispatcher, grant, maxCalls)
	c.journal = bound
	return c, nil
}

func (c *forkCLICoordinator) Call(ctx context.Context, inv forkCLIInvocation) forkCLIOutcome {
	refuse := func(status forkclitool.CallStatus, code forkclitool.ErrorCode, message string) forkCLIOutcome {
		return forkCLIOutcome{Result: forkclitool.CallResult{
			Version:   forkclitool.Version,
			RequestID: inv.RequestID,
			ToolID:    inv.ToolID,
			Status:    status,
			Error:     forkclitool.NewError(code, message),
		}}
	}
	c.mu.Lock()
	switch {
	case c.closed || c.scope.Err() != nil:
		c.mu.Unlock()
		return refuse(forkclitool.CallCanceled, forkclitool.ErrorCanceled, "the script's tool calls have ended")
	case c.journal == nil && c.seen[inv.RequestID]:
		c.mu.Unlock()
		return refuse(forkclitool.CallError, forkclitool.ErrorInvalidInput, "the request ID was already used")
	case c.inFlight >= c.maxCalls:
		c.mu.Unlock()
		return refuse(forkclitool.CallError, forkclitool.ErrorBusy, "too many tool calls of this script are running")
	}
	if inv.RequestID != uuid.Nil {
		c.seen[inv.RequestID] = true
	}
	c.inFlight++
	c.wg.Add(1)
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.inFlight--
		c.mu.Unlock()
		c.wg.Done()
	}()

	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(c.scope, cancel)()

	out := c.dispatcher.dispatch(callCtx, c.grant, inv, c.reserve, c.journal)
	// A replayed turn failure may settle no slot, so it fails the turn here.
	if out.Err != nil {
		c.fail(out.Err)
	}
	if out.Billed != nil {
		c.mu.Lock()
		c.billed = append(c.billed, *out.Billed)
		c.mu.Unlock()
	}
	return out
}

// fail records the first turn failure and ends the script's calls.
func (c *forkCLICoordinator) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.err = err
		c.stop()
	}
}

// Err returns the first error that failed the turn.
func (c *forkCLICoordinator) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Close ends the script's calls. It cancels the calls still running, waits
// for them and refuses later calls.
func (c *forkCLICoordinator) Close() forkCLIScopeUsage {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.stop()
	c.wg.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	return forkCLIScopeUsage{Billed: slices.Clone(c.billed)}
}

func (c *forkCLICoordinator) reserve(tool fantasy.AgentTool, call fantasy.ToolCallContent, replayed bool) forkCLISlot {
	if s := c.place(tool, call, replayed); s != nil {
		return s
	}
	return forkCLIFreeSlot{}
}

// place takes the next place among the calls for call. It returns nil for
// a replay of a call this coordinator already placed, which would add its
// result twice.
func (c *forkCLICoordinator) place(tool fantasy.AgentTool, call fantasy.ToolCallContent, replayed bool) *forkCLICoordinatorSlot {
	s := &forkCLICoordinatorSlot{c: c, name: call.ToolName, done: make(chan struct{})}
	if serial, ok := tool.(interface{ SerialToolCalls() bool }); ok {
		s.serial = serial.SerialToolCalls()
	}
	if halting, ok := tool.(interface{ HaltedToolCallError() (string, bool) }); ok {
		s.haltText, s.halts = halting.HaltedToolCallError()
	}
	if ordered, ok := tool.(interface{ ToolCallOrderKey(string) string }); ok && !s.serial {
		s.orderKey = ordered.ToolCallOrderKey
		s.key = s.orderKey(call.Input)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if replayed && c.slotted[call.ToolCallID] {
		return nil
	}
	c.slotted[call.ToolCallID] = true
	if c.barrier != nil {
		s.wait = append(s.wait, c.barrier)
	}
	if s.serial {
		s.wait = append(s.wait, c.shared...)
		c.barrier = s.done
		c.shared = nil
	} else {
		c.shared = slices.DeleteFunc(c.shared, forkCLIClosed)
		c.shared = append(c.shared, s.done)
	}
	if s.key != "" {
		if tail := c.keyTail[s.key]; tail != nil {
			s.wait = append(s.wait, tail)
		}
		c.keyTail[s.key] = s.done
	}
	return s
}

func forkCLIClosed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

type forkCLICoordinatorSlot struct {
	c        *forkCLICoordinator
	name     string
	serial   bool
	halts    bool
	haltText string
	key      string
	orderKey func(string) string
	wait     []chan struct{}
	done     chan struct{}

	once     sync.Once
	admitted bool
}

func (s *forkCLICoordinatorSlot) admit(ctx context.Context, call fantasy.ToolCallContent) (forkCLIAdmission, *forkclitool.Error) {
	for _, prior := range s.wait {
		select {
		case <-prior:
		case <-ctx.Done():
			return forkCLIAdmission{}, forkclitool.NewError(forkclitool.ErrorCanceled, "the call was canceled before it started")
		}
	}
	// A hook that adds, changes or removes the key would move the call to
	// another queue after its place was taken, so it fails closed.
	if s.orderKey != nil && s.orderKey(call.Input) != s.key {
		return forkCLIAdmission{}, forkclitool.NewError(forkclitool.ErrorInvalidInput,
			"a pre_tool_use hook changed the resource the call is ordered on")
	}
	s.c.mu.Lock()
	// The call context learns of a turn failure or Close asynchronously,
	// so the coordinator's own state decides admission.
	if s.c.closed || s.c.err != nil || s.c.scope.Err() != nil {
		s.c.mu.Unlock()
		return forkCLIAdmission{}, forkclitool.NewError(forkclitool.ErrorCanceled, "the script's tool calls have ended")
	}
	s.admitted = true
	prior := slices.Clone(s.c.keyResults[s.key])
	halted := s.halts && s.c.failed[s.name]
	s.c.mu.Unlock()
	if halted {
		return forkCLIAdmission{ctx: ctx, halted: &fantasy.ToolResultContent{
			ToolCallID: call.ToolCallID,
			ToolName:   call.ToolName,
			Result:     fantasy.ToolResultOutputContentError{Error: xerrors.New(s.haltText)},
		}}, nil
	}
	if s.key != "" {
		ctx = chatloop.WithPriorOrderedToolResults(ctx, prior)
	}
	return forkCLIAdmission{ctx: ctx}, nil
}

// settle frees the slot. A turn failure is recorded first. A call that was
// not admitted frees its slot only after the calls it follows settle, so a
// later call never overtakes them.
func (s *forkCLICoordinatorSlot) settle(result fantasy.ToolResultContent, turnErr error) {
	s.once.Do(func() {
		if turnErr != nil {
			s.c.fail(turnErr)
		}
		s.free(func() { s.finish(result) })
	})
}

// drop frees a slot whose call never ran, with no result, after the calls
// it follows settle.
func (s *forkCLICoordinatorSlot) drop() {
	s.once.Do(func() {
		s.free(func() { close(s.done) })
	})
}

func (s *forkCLICoordinatorSlot) free(end func()) {
	if s.admitted {
		end()
		return
	}
	s.c.wg.Add(1)
	go func() {
		defer s.c.wg.Done()
		for _, prior := range s.wait {
			select {
			case <-prior:
			case <-s.c.scope.Done():
			}
		}
		end()
	}()
}

func (s *forkCLICoordinatorSlot) finish(result fantasy.ToolResultContent) {
	s.c.mu.Lock()
	if s.key != "" {
		s.c.keyResults[s.key] = append(s.c.keyResults[s.key], result)
	}
	if _, isErr := result.Result.(fantasy.ToolResultOutputContentError); isErr && s.halts {
		s.c.failed[s.name] = true
	}
	s.c.mu.Unlock()
	close(s.done)
}

// forkCLIScopeUsage is the billed runtime of a script's calls.
type forkCLIScopeUsage struct {
	Billed []chatloop.BilledInterval
}

// Runtime counts time when any call ran once.
func (u forkCLIScopeUsage) Runtime() time.Duration {
	return chatloop.BilledIntervalsDuration(u.Billed)
}

// Uncovered is the runtime of the calls that falls outside outer, the
// interval the shell call that ran the script is billed for. Only this part
// adds to the shell call's charge.
func (u forkCLIScopeUsage) Uncovered(outer chatloop.BilledInterval) time.Duration {
	all := append(slices.Clone(u.Billed), outer)
	return chatloop.BilledIntervalsDuration(all) - chatloop.BilledIntervalsDuration([]chatloop.BilledInterval{outer})
}
