package agentproc

// This file is fork code: it serves the bridged process stream of the Bash
// CLI (#717), which starts one bash process whose `coder tool` calls go
// back to coderd over the stream. Upstream does not have it.

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"time"

	"github.com/google/uuid"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/agent/agentchat"
	"github.com/coder/coder/v2/agent/agenttoolcall"
	"github.com/coder/coder/v2/agent/x/forktoolbridge"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/websocket"
)

const (
	// forkBridgedStartTimeout bounds the wait for BridgedStart and the
	// write of BridgedStarted.
	forkBridgedStartTimeout = 10 * time.Second
	// forkMaxBridgedStreams bounds the open bridged process streams.
	forkMaxBridgedStreams = 128
)

// ForkSetToolCalls gives the bridged route the tool call table of the
// agent. Without it the route answers 501.
func (api *API) ForkSetToolCalls(t *agenttoolcall.Table) {
	api.fork.toolCalls.Store(t)
}

// forkHandleBridged serves one forkclitool.BridgedStart. It answers with an
// HTTP error only before it accepts the websocket, and nothing has started
// then, so coderd may run the command unbridged after a 404 or 501. A 503
// means too many bridged streams are open. Nothing has started then either,
// but coderd must report it as a busy error that the bash call may retry,
// and must not run the command unbridged.
//
// The TTL of the start counts from the moment the agent reads it, so a slow
// claim or process start does not extend the binding.
func (api *API) forkHandleBridged(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	chat, _ := agentchat.FromContext(ctx)
	if chat.ID == uuid.Nil || chat.ToolCallID != uuid.Nil {
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message: "A bridged process needs a chat and takes its tool call ID from the start message.",
		})
		return
	}
	table := api.fork.toolCalls.Load()
	if !forktoolbridge.Supported() || table == nil {
		httpapi.Write(ctx, rw, http.StatusNotImplemented, codersdk.Response{
			Message: "This agent cannot bridge processes.",
		})
		return
	}
	if api.fork.bridgedStreams.Add(1) > forkMaxBridgedStreams {
		api.fork.bridgedStreams.Add(-1)
		httpapi.Write(ctx, rw, http.StatusServiceUnavailable, codersdk.Response{
			Message: "Too many bridged processes are open.",
		})
		return
	}
	defer api.fork.bridgedStreams.Add(-1)

	ws, err := websocket.Accept(rw, r, &websocket.AcceptOptions{
		CompressionMode: websocket.CompressionNoContextTakeover,
	})
	if err != nil {
		return
	}
	ws.SetReadLimit(forkclitool.MaxBridgedStartBytes)
	readCtx, cancel := context.WithTimeout(ctx, forkBridgedStartTimeout)
	typ, data, err := ws.Read(readCtx)
	cancel()
	if err != nil {
		_ = ws.Close(websocket.StatusPolicyViolation, "no start")
		return
	}
	start, err := forkclitool.ParseBridgedStart(data)
	if typ == websocket.MessageText && err != nil {
		// A start of another version gets a refusal it can read. Nothing has
		// started, so coderd may report it at once.
		var head struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(data, &head) == nil && head.Version != forkclitool.BridgedVersion {
			forkWriteStarted(ctx, api.logger, ws, forkclitool.BridgedStarted{
				Error: forkclitool.NewError(forkclitool.ErrorVersionMismatch, "this agent speaks "+forkclitool.BridgedVersion),
			})
			_ = ws.Close(websocket.StatusNormalClosure, "")
			return
		}
	}
	if typ != websocket.MessageText || err != nil {
		_ = ws.Close(websocket.StatusPolicyViolation, "invalid start")
		return
	}
	expiresAt := api.manager.clock.Now("agentproc", "bridged").Add(start.TTL())
	logger := api.logger.With(slog.F("chat_id", chat.ID), slog.F("tool_call_id", start.ToolCallID))
	if !api.forkStartBridged(ctx, logger, r, table, ws, chat.ID, start, expiresAt) {
		_ = ws.Close(websocket.StatusNormalClosure, "")
	}
}

// forkStartBridged claims the tool call, starts or replays its process and
// writes BridgedStarted. For a bridged process it serves the bridge until
// the process exits, the stream closes or expiresAt passes, and then
// reports true: the Relay closed ws.
func (api *API) forkStartBridged(ctx context.Context, logger slog.Logger, r *http.Request, table *agenttoolcall.Table, ws *websocket.Conn, chatID uuid.UUID, start forkclitool.BridgedStart, expiresAt time.Time) bool {
	id := start.ToolCallID.String()
	claim, state := table.ForkClaim(chatID, start.ToolCallID)
	switch state {
	case agenttoolcall.ClaimCanceled:
		forkWriteStarted(ctx, logger, ws, forkclitool.BridgedStarted{Error: forkclitool.NewError(forkclitool.ErrorCanceled, "the tool call was canceled")})
		return false
	case agenttoolcall.ClaimExisting:
		if _, err := claim.Wait(ctx); err != nil {
			return false
		}
		api.forkReplay(ctx, logger, ws, chatID, id, start)
		return false
	}
	defer claim.Finish(ctx, http.StatusInternalServerError, codersdk.Response{
		Message: "Tool call failed with an internal error. Its outcome is unknown.",
	})
	if proc, ok := api.manager.get(chatID, id); ok {
		claim.Finish(ctx, http.StatusOK, workspacesdk.StartProcessResponse{ID: proc.id, Started: true, Shell: proc.forkShell()})
		api.forkReplay(ctx, logger, ws, chatID, id, start)
		return false
	}

	digest, err := forkclitool.HexLaunchDigest(forkclitool.BridgedLaunch(start, chatID))
	if err != nil {
		claim.Finish(ctx, http.StatusBadRequest, codersdk.Response{Message: "Invalid start.", Detail: err.Error()})
		forkWriteStarted(ctx, logger, ws, forkclitool.BridgedStarted{Error: forkclitool.NewError(forkclitool.ErrorUsage, "invalid start")})
		return false
	}
	req := workspacesdk.StartProcessRequest(start.Process)
	req.Env = maps.Clone(req.Env)
	api.forkApplyChatScratch(r, chatID, &req)

	// A process that gets no socket still runs, unbridged.
	fork := forkLaunch{setsid: true}
	ln, err := forktoolbridge.ListenTemp()
	if err != nil {
		logger.Warn(ctx, "listen for tool bridge", slog.Error(err))
	} else {
		fork.env = []string{forkclitool.BridgeEnv + "=" + ln.Locator()}
	}
	proc, err := api.manager.start(req, chatID, id, fork)
	if err != nil {
		if ln != nil {
			_ = ln.Close()
		}
		claim.Finish(ctx, http.StatusInternalServerError, codersdk.Response{Message: "Failed to start process.", Detail: err.Error()})
		forkWriteStarted(ctx, logger, ws, forkclitool.BridgedStarted{Error: forkclitool.NewError(forkclitool.ErrorInternal, "failed to start process")})
		return false
	}
	api.forkProcessStarted(proc, chatID)
	api.forkNotifyPathsAfter(ctx, proc)
	claim.Finish(ctx, http.StatusOK, workspacesdk.StartProcessResponse{ID: proc.id, Started: true, Shell: proc.forkShell()})

	var srv *forktoolbridge.Server
	var relay *forktoolbridge.Relay
	if ln != nil {
		verifier, err := forktoolbridge.NewSessionVerifier(proc.cmd.Process.Pid)
		if err == nil {
			relay = forktoolbridge.NewRelay(ws, start.Limits.MaxResultBytes)
			srv, err = forktoolbridge.Serve(ln, forktoolbridge.Config{
				Upstream:     relay,
				Verifier:     verifier,
				Limits:       start.Limits,
				Capabilities: start.Capabilities,
				ExpiresAt:    expiresAt,
				Clock:        api.manager.clock,
				Logger:       logger.Named("tool_bridge"),
			})
		}
		if err != nil {
			forkLogServeBridge(ctx, logger, err)
			_ = ln.Close()
			srv, relay = nil, nil
		}
	}
	forkWriteStarted(ctx, logger, ws, forkclitool.BridgedStarted{ProcessID: proc.id, Bridged: srv != nil, LaunchDigest: digest, Shell: forkStartedShell(start, proc)})
	if srv == nil {
		return false
	}

	relay.Start()
	ttl := api.manager.clock.NewTimer(api.manager.clock.Until(expiresAt), "agentproc", "bridged")
	defer ttl.Stop()
	select {
	case <-proc.done:
	case <-relay.Done():
	case <-ttl.C:
	case <-ctx.Done():
	}
	// Tool access ends here. The process keeps running.
	_ = srv.Close()
	_ = relay.Close()
	return true
}

// forkLogServeBridge logs why a bridged process got no bridge. A command that
// ended before the bridge opened is no failure.
func forkLogServeBridge(ctx context.Context, logger slog.Logger, err error) {
	if errors.Is(err, forktoolbridge.ErrProcessExited) {
		logger.Debug(ctx, "command ended before the tool bridge opened")
		return
	}
	logger.Warn(ctx, "serve tool bridge", slog.Error(err))
}

// forkReplay writes the BridgedStarted of the process an earlier start of
// tool call id left, without a bridge.
func (api *API) forkReplay(ctx context.Context, logger slog.Logger, ws *websocket.Conn, chatID uuid.UUID, id string, start forkclitool.BridgedStart) {
	proc, ok := api.manager.get(chatID, id)
	if !ok {
		forkWriteStarted(ctx, logger, ws, forkclitool.BridgedStarted{Error: forkclitool.NewError(forkclitool.ErrorInternal, "the tool call has no process")})
		return
	}
	forkWriteStarted(ctx, logger, ws, forkclitool.BridgedStarted{ProcessID: proc.id, Replayed: true, Shell: forkStartedShell(start, proc)})
}

// forkStartedShell returns the shell BridgedStarted reports for start: the
// shell of proc when start named one, else "", because a server from before
// #723 refuses an answer with a field it does not know. A process an earlier
// start without a shell left reports "sh".
func forkStartedShell(start forkclitool.BridgedStart, proc *process) string {
	if start.Process.Shell == "" {
		return ""
	}
	if shell := proc.forkShell(); shell != "" {
		return shell
	}
	return forkclitool.ShellSh
}

// forkNotifyPathsAfter does for a bridged process what handleStartProcess
// does for its process: it notifies git watchers once the process exits.
func (api *API) forkNotifyPathsAfter(ctx context.Context, proc *process) {
	if api.pathStore == nil {
		return
	}
	chatContext, ok := agentchat.FromContext(ctx)
	if !ok {
		return
	}
	allIDs := append([]uuid.UUID{chatContext.ID}, chatContext.AncestorIDs...)
	go func() {
		<-proc.done
		if proc.workDir != "" {
			api.pathStore.AddPaths(allIDs, []string{proc.workDir})
		} else {
			api.pathStore.Notify(allIDs)
		}
	}()
}

func forkWriteStarted(ctx context.Context, logger slog.Logger, ws *websocket.Conn, started forkclitool.BridgedStarted) {
	started.Version = forkclitool.BridgedVersion
	data, err := json.Marshal(started)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, forkBridgedStartTimeout)
	defer cancel()
	if err := ws.Write(ctx, websocket.MessageText, data); err != nil {
		logger.Debug(ctx, "write bridged started", slog.Error(err))
	}
}
