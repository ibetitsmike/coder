package chatd

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkCLIScriptUnknown runs a bash call that may have been sent before
// on an agent that cannot say what became of it. The command does not start
// again, and the result tells the model what the server knows.
func TestForkCLIScriptUnknown(t *testing.T) {
	t.Parallel()
	notFound := codersdk.NewError(http.StatusNotFound, codersdk.Response{Message: "Process not found"})
	for _, tc := range []struct {
		name string
		// lostStart loses the answer to the start of a first attempt. The
		// other attempts are the second one, on a server without a memory.
		lostStart bool
		// unreachable fails the binding of the agent.
		unreachable bool
		read        error
		want        error
	}{
		{name: "Gone", read: notFound, want: errForkCLIScriptGone},
		{name: "GoneAfterLostStart", lostStart: true, read: notFound, want: errForkCLIScriptGone},
		{name: "Unreadable", read: xerrors.New("connection reset"), want: errForkCLIScriptUnknown},
		{name: "Refused", read: forkCLIScriptDialStatus(http.StatusInternalServerError), want: errForkCLIScriptUnknown},
		{name: "Unreachable", unreachable: true, want: errForkCLIScriptUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIScriptHarness(t, nil, nil)
			if tc.unreachable {
				h.prepared.forkBinding = func(context.Context) (workspaceBinding, error) {
					return workspaceBinding{}, xerrors.New("agent not reachable")
				}
			}
			h.agent.loseFirst = tc.lostStart
			logs := testutil.NewFakeSink(t)
			h.s.opts.Logger = logs.Logger()
			h.agent.output = func(context.Context, string, *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
				return workspacesdk.ProcessOutputResponse{}, tc.read
			}
			input, dials := chatWorkerTaskStartInput{GenerationAttempt: 2}, 0
			if tc.lostStart {
				input.GenerationAttempt, dials = 1, 1
			}
			call := forkCLIBashCall(forkCLIShellJSON(t, "coder tool read_file --path x | head"))
			id := uuid.New()

			result := forkCLIScriptExecuteResult(t, h.run(h.attempt(ctx, input, call), id, call))

			require.False(t, result.Success)
			require.Equal(t, -1, result.ExitCode)
			require.Equal(t, tc.want.Error(), result.Error)
			require.Empty(t, result.Note)
			require.Empty(t, result.BackgroundProcessID)
			counts := h.agent.counts()
			require.Zero(t, counts.starts)
			require.Equal(t, dials, counts.dials)
			require.Len(t, counts.launched, dials)
			entries := logs.Entries(func(e slog.SinkEntry) bool { return e.Message == "the outcome of a bash call is unknown" })
			require.Len(t, entries, 1)
			require.Equal(t, slog.LevelInfo, entries[0].Level)
			require.Subset(t, entries[0].Fields, slog.M(slog.F("chat_id", h.chat.ID), slog.F("process_id", id),
				slog.F("process_not_found", errors.Is(tc.want, errForkCLIScriptGone)), slog.F("generation_attempt", input.GenerationAttempt)))
		})
	}
}

// TestForkCLIScriptUnsent runs a bash call again on the same server. Only a
// call whose attempt right before sent nothing starts.
func TestForkCLIScriptUnsent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// reached lets the first attempt reach the agent.
		reached bool
		again   chatWorkerTaskStartInput
		starts  bool
	}{
		{name: "FailedDials", again: chatWorkerTaskStartInput{GenerationAttempt: 2}, starts: true},
		{name: "Started", reached: true, again: chatWorkerTaskStartInput{GenerationAttempt: 2}},
		{name: "AttemptElsewhere", again: chatWorkerTaskStartInput{GenerationAttempt: 3}},
		{name: "HistoryMoved", again: chatWorkerTaskStartInput{GenerationAttempt: 1, HistoryVersion: 1}},
		{name: "HistoryMovedAndAttemptElsewhere", again: chatWorkerTaskStartInput{GenerationAttempt: 2, HistoryVersion: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIScriptHarness(t, nil, nil)
			call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
			id := uuid.New()
			if !tc.reached {
				h.agent.dial = func(int) error { return xerrors.New("agent not reachable") }
			}
			h.run(h.step(ctx, call), id, call)
			h.agent.dial = nil
			dials := h.agent.counts().dials
			if tc.starts {
				dials++
			}

			h.run(h.attempt(ctx, tc.again, call), id, call)

			require.Equal(t, dials, h.agent.counts().dials)
		})
	}
}

// TestForkCLIScriptUnsentPlain runs a bash call twice on an agent without the
// bridge. A start that worked is not sent again. A start that the agent
// refused started nothing, so the call fails with that error and without a
// lookup, and the second attempt starts it.
func TestForkCLIScriptUnsentPlain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		refusal error
		starts  int
	}{
		{name: "Started", starts: 1},
		{name: "Refused", refusal: forkCLIScriptDialStatus(http.StatusInternalServerError), starts: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIScriptHarness(t, nil, nil)
			h.conn = h.agent
			h.agent.startErr = tc.refusal
			call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
			id := uuid.New()

			result := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), id, call))

			require.Equal(t, 1, h.agent.counts().starts)
			if tc.refusal != nil {
				require.False(t, result.Success)
				require.Contains(t, result.Error, tc.refusal.Error())
				require.Zero(t, h.agent.counts().outputs, "the server looked the process up")
			} else {
				require.True(t, result.Success)
			}

			h.agent.startErr = nil
			again := h.attempt(ctx, chatWorkerTaskStartInput{GenerationAttempt: 2}, call)
			require.True(t, forkCLIScriptExecuteResult(t, h.run(again, id, call)).Success)

			counts := h.agent.counts()
			require.Equal(t, tc.starts, counts.starts)
			require.Equal(t, map[string]int{id.String(): 1}, counts.launched)
		})
	}
}

// TestForkCLIScriptUnreadStart runs a bash call on an agent that parses no
// start level and closes the stream. It started nothing, so the call fails
// with that error and without a lookup, and a later attempt may start it.
func TestForkCLIScriptUnreadStart(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	h.agent.bridge.refuse = true
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	id := uuid.New()

	result := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), id, call))

	require.False(t, result.Success)
	require.Contains(t, result.Error, "it closed the stream: invalid start")
	counts := h.agent.counts()
	require.Equal(t, int(forkCLIStartLevels), counts.dials)
	require.Zero(t, counts.outputs)
	require.Empty(t, counts.launched)

	h.agent.bridge.refuse = false
	again := h.attempt(ctx, chatWorkerTaskStartInput{GenerationAttempt: 2}, call)
	require.True(t, forkCLIScriptExecuteResult(t, h.run(again, id, call)).Success)
	require.Equal(t, map[string]int{id.String(): 1}, h.agent.counts().launched)
}
