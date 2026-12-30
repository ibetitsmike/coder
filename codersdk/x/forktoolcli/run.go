package forktoolcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

const (
	// DefaultRetryDelay is the first wait before a call the bridge did not
	// dispatch is sent again. Each later wait doubles.
	DefaultRetryDelay = 250 * time.Millisecond
	// MaxCallAttempts bounds how often one call is sent.
	MaxCallAttempts = 3
	// DefaultCallGrace lets the bridge answer a call that ran into its
	// own timeout before the CLI gives up on it.
	DefaultCallGrace = 10 * time.Second
	// cancelTimeout bounds the wait for the answer to a cancel.
	cancelTimeout = 5 * time.Second
)

// Env is everything Run may use on the host.
type Env struct {
	Stdout io.Writer
	Stderr io.Writer
	// Dial opens the bridge connection. Nil means there is no bridge.
	Dial Dialer
	// Inputs serve --json. Run bounds them by the negotiated request
	// limit and drops Stdin unless the bridge negotiated stdin.
	Inputs Inputs
	Client forkclitool.ClientInfo
	// RetryDelay replaces DefaultRetryDelay when it is set.
	RetryDelay time.Duration
	// CallGrace replaces DefaultCallGrace when it is set.
	CallGrace time.Duration
}

// Run runs one coder tool command line and returns its exit code. It talks
// only to the bridge, and never falls back to a Coder login.
func Run(ctx context.Context, env Env, args []string) int {
	r := runner{env: env}
	if r.env.RetryDelay <= 0 {
		r.env.RetryDelay = DefaultRetryDelay
	}
	if r.env.CallGrace <= 0 {
		r.env.CallGrace = DefaultCallGrace
	}
	if r.env.Dial == nil {
		r.env.Dial = func(context.Context) (io.ReadWriteCloser, error) { return nil, ErrNoBridge }
	}
	return r.run(ctx, args)
}

// Discovery answers the read-only bridge methods. A *Conn is one.
type Discovery interface {
	Whoami(ctx context.Context, req forkclitool.WhoamiRequest) (forkclitool.Whoami, error)
	List(ctx context.Context, req forkclitool.ListRequest) (forkclitool.ListResult, error)
	Describe(ctx context.Context, req forkclitool.DescribeRequest) (forkclitool.DescribeResult, error)
}

// Discover runs a help, list or whoami invocation, or a tool invocation
// that asks for help, with the code Run uses for it, against d instead of
// a bridge connection. It writes what Run writes and returns the same exit
// code. It reads no input. handled is false only for a tool invocation
// that does not ask for help, which Discover finds once d described the
// tool, and then it has written nothing.
func Discover(ctx context.Context, stdout, stderr io.Writer, invocation Invocation, d Discovery) (code int, handled bool) {
	r := runner{env: Env{Stdout: stdout, Stderr: stderr}}
	if invocation.Kind != KindTool {
		return r.read(ctx, invocation, func(context.Context) (Discovery, error) { return d, nil }), true
	}
	describe, code, ok := r.describe(ctx, d, invocation.Tool)
	if !ok {
		return code, true
	}
	call, err := ParseCall(describe.InputSchema, invocation.Args, Inputs{})
	if err != nil || !call.Help {
		return 0, false
	}
	return r.write(WriteToolHelp(r.env.Stdout, call.Output, describe)), true
}

type runner struct {
	env Env
}

func (r runner) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(r.env.Stderr, "coder tool: "+format+"\n", args...)
}

// fail reports err and returns its exit code.
func (r runner) fail(err error) int {
	r.printf("%s", err)
	if cerr, ok := errors.AsType[*forkclitool.Error](err); ok {
		return cerr.Code.ExitCode()
	}
	return forkclitool.ExitToolError
}

// failCtx reports err, or the interrupt that caused it.
func (r runner) failCtx(ctx context.Context, err error) int {
	if ctx.Err() != nil {
		r.printf("interrupted")
		return forkclitool.ExitToolError
	}
	return r.fail(err)
}

func (r runner) write(err error) int {
	if err == nil {
		return forkclitool.ExitOK
	}
	r.printf("write the output: %s", err)
	return forkclitool.ExitToolError
}

func (r runner) run(ctx context.Context, args []string) int {
	invocation, err := ParseInvocation(args)
	if err != nil {
		return r.fail(err)
	}
	if invocation.Kind == KindTool {
		return r.tool(ctx, invocation)
	}
	var conn *Conn
	defer func() {
		if conn != nil {
			_ = conn.Close()
		}
	}()
	return r.read(ctx, invocation, func(ctx context.Context) (Discovery, error) {
		var err error
		conn, err = Connect(ctx, r.env.Dial, r.env.Client)
		return conn, err
	})
}

// read runs a help, list or whoami invocation. It calls connect only once
// the flags parsed and do not ask for help.
func (r runner) read(ctx context.Context, invocation Invocation, connect func(context.Context) (Discovery, error)) int {
	if invocation.Kind == KindHelp {
		return r.write(WriteHelp(r.env.Stdout))
	}
	options, err := ParseOptions(invocation.Args)
	if err != nil {
		return r.fail(err)
	}
	if options.Help {
		return r.write(WriteHelp(r.env.Stdout))
	}
	d, err := connect(ctx)
	if err != nil {
		return r.failCtx(ctx, err)
	}
	if invocation.Kind == KindWhoami {
		whoami, err := d.Whoami(ctx, forkclitool.WhoamiRequest{Version: forkclitool.Version})
		if err != nil {
			return r.failCtx(ctx, err)
		}
		if err := checkVersion("whoami", whoami.Version); err != nil {
			return r.fail(err)
		}
		return r.write(WriteWhoami(r.env.Stdout, options.Output, whoami))
	}
	list, err := d.List(ctx, forkclitool.ListRequest{Version: forkclitool.Version})
	if err != nil {
		return r.failCtx(ctx, err)
	}
	if err := checkVersion("list", list.Version); err != nil {
		return r.fail(err)
	}
	if options.Output == OutputText && len(ListedTools(list).Tools) == 0 {
		r.printf("no tools are available")
	}
	return r.write(WriteList(r.env.Stdout, options.Output, list))
}

// describe describes the tool a call names and checks that a script may
// call it. ok is false once it reported a failure with code.
func (r runner) describe(ctx context.Context, d Discovery, name string) (forkclitool.DescribeResult, int, bool) {
	describe, err := d.Describe(ctx, forkclitool.DescribeRequest{Version: forkclitool.Version, Name: name})
	if err != nil {
		return describe, r.failCtx(ctx, err), false
	}
	if err := checkDescribe(name, describe); err != nil {
		return describe, r.fail(err), false
	}
	if !describe.Tool.Disposition.Listed() {
		return describe, r.fail(usageError("%s cannot be called through coder tool (disposition %s)", name, describe.Tool.Disposition)), false
	}
	return describe, 0, true
}

func (r runner) tool(ctx context.Context, invocation Invocation) int {
	conn, err := Connect(ctx, r.env.Dial, r.env.Client)
	if err != nil {
		return r.failCtx(ctx, err)
	}
	defer conn.Close()
	describe, code, ok := r.describe(ctx, conn, invocation.Tool)
	if !ok {
		return code
	}

	hello, _ := conn.Negotiated()
	inputs := r.env.Inputs
	inputs.MaxBytes = hello.Limits.MaxRequestBytes
	if !slices.Contains(hello.Capabilities, forkclitool.CapabilityStdin) {
		inputs.Stdin = nil
	}
	call, err := interruptibleParse(ctx, describe.InputSchema, invocation.Args, inputs)
	if err != nil {
		return r.failCtx(ctx, err)
	}
	if call.Help {
		return r.write(WriteToolHelp(r.env.Stdout, call.Output, describe))
	}

	req := forkclitool.CallRequest{
		Version: forkclitool.Version,
		// One RequestID for every attempt, so the bridge can tell a
		// resend from a new call.
		RequestID: uuid.New(),
		ToolID:    describe.Tool.ID,
		Input:     call.Input,
		NoAttach:  call.NoAttach,
	}
	timeout := time.Duration(hello.Limits.CallTimeoutMS)*time.Millisecond + r.env.CallGrace
	for attempt := 1; ; attempt++ {
		result, timedOut, err := callOnce(ctx, conn, req, timeout)
		switch {
		case err == nil && result.Version != forkclitool.Version:
			return r.lost(xerrors.Errorf("the bridge answered the call with version %q, not %s", result.Version, forkclitool.Version))
		case err == nil && result.RequestID != req.RequestID:
			return r.lost(xerrors.Errorf("the bridge answered request %s instead of %s", result.RequestID, req.RequestID))
		case err == nil && result.ToolID != req.ToolID:
			return r.lost(xerrors.Errorf("the bridge answered for tool %q instead of %s", result.ToolID, req.ToolID))
		case err == nil:
			if werr := WriteResult(r.env.Stdout, r.env.Stderr, call.Output, result); werr != nil {
				return r.write(werr)
			}
			return ResultExitCode(result)
		case ctx.Err() != nil:
			return r.cancel(ctx, conn, req.RequestID, forkclitool.CancelSignal)
		case timedOut:
			return r.cancel(ctx, conn, req.RequestID, forkclitool.CancelTimeout)
		}
		cerr, answered := frameError(conn, err)
		switch {
		case !answered:
			return r.lost(err)
		case !cerr.Code.Retryable() || attempt >= MaxCallAttempts:
			// A frame error means the bridge did not dispatch the call,
			// so it is safe to report as it is.
			return r.fail(cerr)
		}
		delay := r.env.RetryDelay << (attempt - 1)
		r.printf("%s; sending the same call again in %s (attempt %d of %d)", cerr, delay, attempt+1, MaxCallAttempts)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			r.printf("interrupted; the call was not dispatched and was not sent again")
			return forkclitool.ExitToolError
		case <-timer.C:
		}
		if connErr := conn.Err(); connErr != nil {
			r.printf("the bridge connection closed before the call could be sent again (%s); the call was not dispatched", connErr)
			return r.fail(cerr)
		}
	}
}

// checkVersion rejects a result of another contract version.
func checkVersion(method, version string) error {
	if version != forkclitool.Version {
		return xerrors.Errorf("the bridge answered %s with version %q, not %s", method, version, forkclitool.Version)
	}
	return nil
}

// checkDescribe rejects a describe result for another tool, or one whose
// tool ID is not a valid ID of the tool's source, before any call is sent.
func checkDescribe(name string, describe forkclitool.DescribeResult) error {
	if err := checkVersion("describe", describe.Version); err != nil {
		return err
	}
	if describe.Tool.Name != name {
		return xerrors.Errorf("the bridge described %q instead of %q", describe.Tool.Name, name)
	}
	id, err := forkclitool.ParseToolID(describe.Tool.ID)
	if err != nil {
		return xerrors.Errorf("the bridge described %q: %w", name, err)
	}
	if id.Source != describe.Tool.Source {
		return xerrors.Errorf("the bridge described %q with tool id %s, which does not match source %q", name, describe.Tool.ID, describe.Tool.Source)
	}
	// An MCP tool ID carries the name the server listed, while the
	// display name is sanitized, truncated or prefixed. The other sources
	// name the tool in their ID.
	switch id.Source {
	case forkclitool.SourceBuiltin, forkclitool.SourceDynamic, forkclitool.SourceProvider:
		if id.Name != name {
			return xerrors.Errorf("the bridge described %q with tool id %s, which names another tool", name, describe.Tool.ID)
		}
	}
	return nil
}

// interruptibleParse gives up on an input that blocks past an interrupt,
// such as a pipe whose writer stays open. The read itself runs on until
// it ends or the process exits.
// TODO(#719): restricted mode reads no host input, so it can call
// ParseCall directly instead of leaving a blocked read behind.
func interruptibleParse(ctx context.Context, schema json.RawMessage, args []string, inputs Inputs) (Call, error) {
	type parsed struct {
		call Call
		err  error
	}
	done := make(chan parsed, 1)
	go func() {
		call, err := ParseCall(schema, args, inputs)
		done <- parsed{call: call, err: err}
	}()
	select {
	case p := <-done:
		return p.call, p.err
	case <-ctx.Done():
		return Call{}, ctx.Err()
	}
}

// callOnce sends the call once. timedOut reports that the call context
// ended, which is the backstop unless ctx ended too.
func callOnce(ctx context.Context, conn *Conn, req forkclitool.CallRequest, timeout time.Duration) (forkclitool.CallResult, bool, error) {
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := conn.Call(callCtx, req)
	return result, err != nil && callCtx.Err() != nil, err
}

// frameError returns the error the bridge answered the call with. Any
// other failure, such as a lost connection or an unreadable result, leaves
// the outcome of the call unknown.
func frameError(conn *Conn, err error) (*forkclitool.Error, bool) {
	cerr, ok := errors.AsType[*forkclitool.Error](err)
	if !ok {
		return nil, false
	}
	if connErr := conn.Err(); connErr != nil && errors.Is(err, connErr) {
		// The relay rejected the stream and closed it, which says nothing
		// about this call.
		return nil, false
	}
	return cerr, true
}

func (r runner) lost(err error) int {
	r.printf("%s; the outcome of the call is unknown, so it was not sent again", err)
	return forkclitool.ExitToolError
}

// cancel asks the bridge to stop the call on the same connection.
func (r runner) cancel(ctx context.Context, conn *Conn, requestID uuid.UUID, reason forkclitool.CancelReason) int {
	what := "interrupted"
	if reason == forkclitool.CancelTimeout {
		what = "the call timed out"
	}
	if err := conn.Err(); err != nil {
		r.printf("%s, and the bridge connection was lost (%s); the outcome of the call is unknown", what, err)
		return forkclitool.ExitToolError
	}
	hello, _ := conn.Negotiated()
	if !slices.Contains(hello.Capabilities, forkclitool.CapabilityCancel) {
		r.printf("%s; the bridge cannot cancel calls, so the call may still run", what)
		return forkclitool.ExitToolError
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cancelTimeout)
	defer cancel()
	result, err := conn.Cancel(ctx, forkclitool.CancelRequest{
		Version:   forkclitool.Version,
		RequestID: requestID,
		Reason:    reason,
	})
	switch {
	case err != nil:
		r.printf("%s, and the cancel failed (%s); the outcome of the call is unknown", what, err)
	case result.Version != forkclitool.Version:
		r.printf("%s, and the bridge answered the cancel with version %q, not %s; the outcome of the call is unknown", what, result.Version, forkclitool.Version)
	case result.RequestID != requestID:
		r.printf("%s, and the bridge answered the cancel for request %s instead of %s; the outcome of the call is unknown", what, result.RequestID, requestID)
	case result.Status == forkclitool.CallCanceled:
		r.printf("%s; the call was canceled", what)
	case result.Status == forkclitool.CallCompleted:
		r.printf("%s; the call completed before it could be canceled, but its output was lost", what)
	default:
		r.printf("%s; the bridge reported the call as %s", what, result.Status)
	}
	return forkclitool.ExitToolError
}
