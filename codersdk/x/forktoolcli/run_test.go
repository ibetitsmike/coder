package forktoolcli_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli/forktoolclitest"
	"github.com/coder/coder/v2/testutil"
)

var allCapabilities = []forkclitool.Capability{
	forkclitool.CapabilityStdin,
	forkclitool.CapabilityAttach,
	forkclitool.CapabilityCancel,
}

// runTools are the tools of the fake catalog, out of order on purpose.
var runTools = map[string]forkclitool.DescribeResult{
	"search": {
		Version:     forkclitool.Version,
		Tool:        forkclitool.ToolSummary{ID: "builtin:search", Name: "search", Source: forkclitool.SourceBuiltin, Disposition: forkclitool.DispositionWorkspaceCLI, Summary: "Search things.\nMore detail."},
		Description: "Search things by query.",
		InputSchema: json.RawMessage(testSchema),
	},
	"attach_file": {
		Version:     forkclitool.Version,
		Tool:        forkclitool.ToolSummary{ID: "builtin:attach_file", Name: "attach_file", Source: forkclitool.SourceBuiltin, Disposition: forkclitool.DispositionNative, Summary: "Attach a file."},
		InputSchema: json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"},"attach":{"type":"boolean","description":"Attach it."}}}`),
	},
	"ask": {
		Version:     forkclitool.Version,
		Tool:        forkclitool.ToolSummary{ID: "builtin:ask", Name: "ask", Source: forkclitool.SourceBuiltin, Disposition: forkclitool.DispositionStandaloneCLI, Summary: "Ask."},
		InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
	},
	"execute": {
		Version:     forkclitool.Version,
		Tool:        forkclitool.ToolSummary{ID: "builtin:execute", Name: "execute", Source: forkclitool.SourceBuiltin, Disposition: forkclitool.DispositionShell, Summary: "Run a command."},
		InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
	},
}

// harness serves a fake bridge over net.Pipe and counts dials and calls.
type harness struct {
	t      *testing.T
	bridge *forktoolclitest.Bridge

	mu      sync.Mutex
	dials   int
	server  net.Conn
	calls   []forkclitool.CallRequest
	cancels []forkclitool.CancelRequest
}

// newHarness answers List and Describe from runTools. call answers each
// call; it gets the attempt number, starting at 1.
func newHarness(t *testing.T, call func(ctx context.Context, attempt int, req forkclitool.CallRequest) (forkclitool.CallResult, error)) *harness {
	h := &harness{t: t}
	h.bridge = &forktoolclitest.Bridge{
		Capabilities: allCapabilities,
		Whoami: func(context.Context, forkclitool.WhoamiRequest) (forkclitool.Whoami, error) {
			return fixture[forkclitool.Whoami](t, "whoami"), nil
		},
		List: func(context.Context, forkclitool.ListRequest) (forkclitool.ListResult, error) {
			list := forkclitool.ListResult{Version: forkclitool.Version}
			for _, name := range []string{"search", "execute", "attach_file", "ask"} {
				list.Tools = append(list.Tools, runTools[name].Tool)
			}
			return list, nil
		},
		Describe: func(_ context.Context, req forkclitool.DescribeRequest) (forkclitool.DescribeResult, error) {
			describe, ok := runTools[req.Name]
			if !ok {
				return forkclitool.DescribeResult{}, forkclitool.NewError(forkclitool.ErrorUnknownTool, "no tool named "+req.Name)
			}
			return describe, nil
		},
		Call: func(ctx context.Context, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
			h.mu.Lock()
			h.calls = append(h.calls, req)
			attempt := len(h.calls)
			h.mu.Unlock()
			if call == nil {
				t.Errorf("unexpected call of %s", req.ToolID)
				return forkclitool.CallResult{}, forkclitool.NewError(forkclitool.ErrorInternal, "unexpected call")
			}
			return call(ctx, attempt, req)
		},
		Cancel: func(_ context.Context, req forkclitool.CancelRequest) (forkclitool.CancelResult, error) {
			h.mu.Lock()
			h.cancels = append(h.cancels, req)
			h.mu.Unlock()
			return forkclitool.CancelResult{Version: forkclitool.Version, RequestID: req.RequestID, Status: forkclitool.CallCanceled}, nil
		},
	}
	return h
}

func (h *harness) dial(context.Context) (io.ReadWriteCloser, error) {
	client, server := net.Pipe()
	h.mu.Lock()
	h.dials++
	h.server = server
	h.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = h.bridge.Serve(ctx, server)
	}()
	h.t.Cleanup(func() {
		cancel()
		<-done
	})
	return client, nil
}

// closeServer drops the connection from the bridge side.
func (h *harness) closeServer() {
	h.mu.Lock()
	defer h.mu.Unlock()
	_ = h.server.Close()
}

func (h *harness) env() forktoolcli.Env {
	return forktoolcli.Env{Dial: h.dial}
}

func (h *harness) recorded() (dials int, calls []forkclitool.CallRequest, cancels []forkclitool.CancelRequest) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dials, append([]forkclitool.CallRequest(nil), h.calls...), append([]forkclitool.CancelRequest(nil), h.cancels...)
}

type runOutput struct {
	code   int
	stdout string
	stderr string
}

func runCtx(ctx context.Context, env forktoolcli.Env, args ...string) runOutput {
	var stdout, stderr bytes.Buffer
	env.Stdout, env.Stderr = &stdout, &stderr
	env.Client = testClient
	if env.RetryDelay == 0 {
		env.RetryDelay = time.Millisecond
	}
	code := forktoolcli.Run(ctx, env, args)
	return runOutput{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func run(t *testing.T, env forktoolcli.Env, args ...string) runOutput {
	t.Helper()
	return runCtx(testutil.Context(t, testutil.WaitMedium), env, args...)
}

// completed answers a call with text content.
func completed(text string) func(context.Context, int, forkclitool.CallRequest) (forkclitool.CallResult, error) {
	return func(_ context.Context, _ int, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
		return forkclitool.CallResult{
			Version:   forkclitool.Version,
			RequestID: req.RequestID,
			ToolID:    req.ToolID,
			Status:    forkclitool.CallCompleted,
			Content:   []forkclitool.Content{{Type: "text", Text: text}},
		}, nil
	}
}

func TestRunHelp(t *testing.T) {
	t.Parallel()
	// Help needs no bridge.
	for _, args := range [][]string{nil, {"--help"}, {"-h"}, {"help"}, {"list", "--help"}, {"whoami", "-h"}} {
		out := run(t, forktoolcli.Env{}, args...)
		require.Equal(t, forkclitool.ExitOK, out.code, args)
		require.Contains(t, out.stdout, "Usage: coder tool <command>", args)
		require.Contains(t, out.stdout, forktoolcli.EnvBridge, args)
		require.Empty(t, out.stderr, args)
	}
}

func TestRunNoBridge(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"list"}, {"whoami"}, {"search", "--query", "a"}, {"search", "--help"}} {
		out := run(t, forktoolcli.Env{}, args...)
		require.Equal(t, forkclitool.ExitToolError, out.code, args)
		require.Empty(t, out.stdout, args)
		require.Contains(t, out.stderr, forktoolcli.EnvBridge+" is not set", args)
		require.Contains(t, out.stderr, "never uses a Coder login", args)
	}

	dial, err := forktoolcli.BridgeDialer("unix:" + filepath.Join(t.TempDir(), "gone.sock"))
	require.NoError(t, err)
	out := run(t, forktoolcli.Env{Dial: dial}, "list")
	require.Equal(t, forkclitool.ExitToolError, out.code)
	require.Contains(t, out.stderr, "the bash call that started this command may have ended")
}

func TestRunUsage(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{args: []string{"--output", "json"}, want: "must follow a subcommand"},
		{args: []string{"list", "--nope"}, want: "--nope"},
		{args: []string{"list", "--output", "yaml"}, want: "yaml"},
		{args: []string{"nope"}, want: "unknown_tool: no tool named nope"},
		{args: []string{"execute"}, want: "execute cannot be called through coder tool (disposition shell)"},
		{args: []string{"execute", "--help"}, want: "disposition shell"},
		{args: []string{"search", "--nope", "1"}, want: "unknown flag --nope"},
		{args: []string{"search", "--json", "[1]"}, want: "must hold a JSON object"},
		{args: []string{"search", "--json", " "}, want: "is empty"},
		{args: []string{"search", "--json", "@" + filepath.Join(t.TempDir(), "missing.json")}, want: "files cannot be read"},
	} {
		out := run(t, h.env(), tc.args...)
		require.Equal(t, forkclitool.ExitUsage, out.code, tc.args)
		require.Empty(t, out.stdout, tc.args)
		require.Contains(t, out.stderr, tc.want, tc.args)
	}
	_, calls, _ := h.recorded()
	require.Empty(t, calls)
}

func TestRunList(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)

	out := run(t, h.env(), "list")
	require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
	require.Empty(t, out.stderr)
	require.Equal(t, "ask          Ask.\nattach_file  Attach a file.\nsearch       Search things.\n", out.stdout)

	out = run(t, h.env(), "list", "--output", "json")
	require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
	var list forkclitool.ListResult
	require.NoError(t, json.Unmarshal([]byte(out.stdout), &list))
	names := make([]string, 0, len(list.Tools))
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	require.Equal(t, []string{"ask", "attach_file", "search"}, names)

	h.bridge.List = func(context.Context, forkclitool.ListRequest) (forkclitool.ListResult, error) {
		return forkclitool.ListResult{Version: forkclitool.Version, Tools: []forkclitool.ToolSummary{runTools["execute"].Tool}}, nil
	}
	out = run(t, h.env(), "list")
	require.Equal(t, forkclitool.ExitOK, out.code)
	require.Empty(t, out.stdout)
	require.Equal(t, "coder tool: no tools are available\n", out.stderr)
	out = run(t, h.env(), "list", "--output", "json")
	require.Equal(t, forkclitool.ExitOK, out.code)
	require.Empty(t, out.stderr)
	require.JSONEq(t, `{"version":"coder-tool/v1","tools":[]}`, out.stdout)
}

func TestListedToolsTieBreak(t *testing.T) {
	t.Parallel()
	list := forktoolcli.ListedTools(forkclitool.ListResult{Tools: []forkclitool.ToolSummary{
		{ID: "mcp:b/x", Name: "x", Disposition: forkclitool.DispositionWorkspaceCLI},
		{ID: "builtin:y", Name: "y", Disposition: forkclitool.DispositionUnavailable},
		{ID: "mcp:a/x", Name: "x", Disposition: forkclitool.DispositionWorkspaceCLI},
		{ID: "builtin:z", Name: "z", Disposition: forkclitool.DispositionComputerAction},
	}})
	require.Len(t, list.Tools, 2)
	require.Equal(t, "mcp:a/x", list.Tools[0].ID)
	require.Equal(t, "mcp:b/x", list.Tools[1].ID)
}

func TestRunWhoami(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	whoami := fixture[forkclitool.Whoami](t, "whoami")

	out := run(t, h.env(), "whoami")
	require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
	require.Empty(t, out.stderr)
	require.Contains(t, out.stdout, "chat_id:         "+whoami.Grant.ChatID.String()+"\n")
	require.Contains(t, out.stdout, "parent_call_id:  call_bash_1\n")
	require.Contains(t, out.stdout, "expires_at:      2026-01-02T03:04:05Z\n")
	require.Contains(t, out.stdout, "capabilities:    stdin, attach, cancel\n")

	out = run(t, h.env(), "whoami", "--output", "json")
	require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
	var got forkclitool.Whoami
	require.NoError(t, json.Unmarshal([]byte(out.stdout), &got))
	require.Equal(t, whoami, got)
}

func TestRunToolHelp(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)

	out := run(t, h.env(), "search", "--help")
	require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
	require.Empty(t, out.stderr)
	for _, want := range []string{
		"Usage: coder tool search [flags]\n\nSearch things by query.\n\nTool: builtin:search (source builtin, workspace_cli)\n",
		"  --query string (required)\n      What to search for.\n",
		"  --verbose, --no-verbose\n",
		"  --tags string (repeatable)\n",
		"  --mode string (one of fast, deep)\n",
		"Fields set only through --json:\n",
		`  "output" (string): `,
		`  "no-cache" (string): `,
		"--no-attach",
	} {
		require.Contains(t, out.stdout, want)
	}

	// --no-attach is taken, so --attach cannot negate.
	out = run(t, h.env(), "help", "attach_file")
	require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
	require.Contains(t, out.stdout, "Attach a file.\n")
	require.Contains(t, out.stdout, "  --attach[=true|false]\n      Attach it.\n")
	require.NotContains(t, out.stdout, "--no-attach,")
	require.NotContains(t, out.stdout, "Fields set only through --json")

	out = run(t, h.env(), "ask", "--help")
	require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
	require.Contains(t, out.stdout, "Input flags:\n  (none)\n")

	// Help ignores other mistakes and reads no input.
	out = run(t, h.env(), "search", "--json", "-", "--nope", "--help", "--output", "json")
	require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
	var describe forkclitool.DescribeResult
	require.NoError(t, json.Unmarshal([]byte(out.stdout), &describe))
	require.Equal(t, runTools["search"].Tool, describe.Tool)
	require.JSONEq(t, testSchema, string(describe.InputSchema))

	_, calls, _ := h.recorded()
	require.Empty(t, calls)
}

func TestRunCall(t *testing.T) {
	t.Parallel()

	t.Run("Input", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, completed("ok"))
		path := filepath.Join(t.TempDir(), "input.json")
		require.NoError(t, os.WriteFile(path, []byte(`{"query":"file","filter":{"a":[1,{"b":null}]}}`), 0o600))
		env := h.env()
		env.Inputs = forktoolcli.Inputs{
			Stdin: strings.NewReader(`{"query":"stdin","rows":[{"x":1}]}`),
			Open:  func(name string) (io.ReadCloser, error) { return os.Open(name) },
		}

		for _, tc := range []struct {
			args []string
			want string
		}{
			{args: []string{"--json", `{"query":"a","limit":1}`, "--query", "b", "--no-verbose", "--tags", "x", "--tags", "y"}, want: `{"query":"b","limit":1,"verbose":false,"tags":["x","y"]}`},
			{args: []string{"--json", "-", "--limit", "3"}, want: `{"query":"stdin","rows":[{"x":1}],"limit":3}`},
			{args: []string{"--json", "@" + path, "--ids", "1", "--ids", "2"}, want: `{"query":"file","filter":{"a":[1,{"b":null}]},"ids":[1,2]}`},
		} {
			out := run(t, env, append([]string{"search"}, tc.args...)...)
			require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
			require.Equal(t, "ok\n", out.stdout)
			require.Empty(t, out.stderr)
			_, calls, _ := h.recorded()
			last := calls[len(calls)-1]
			require.Equal(t, "builtin:search", last.ToolID)
			require.Equal(t, forkclitool.Version, last.Version)
			require.NotEqual(t, uuid.Nil, last.RequestID)
			require.False(t, last.NoAttach)
			require.JSONEq(t, tc.want, string(last.Input), tc.args)
		}

		_, calls, _ := h.recorded()
		require.NotEqual(t, calls[0].RequestID, calls[1].RequestID, "every invocation gets its own request ID")

		out := run(t, env, "attach_file", "--path", "/a", "--attach=false", "--no-attach")
		require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
		_, calls, _ = h.recorded()
		require.True(t, calls[len(calls)-1].NoAttach)
		require.JSONEq(t, `{"path":"/a","attach":false}`, string(calls[len(calls)-1].Input))
	})

	t.Run("StdinNeedsCapability", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		h.bridge.Capabilities = []forkclitool.Capability{forkclitool.CapabilityCancel}
		env := h.env()
		env.Inputs.Stdin = strings.NewReader(`{"query":"a"}`)
		out := run(t, env, "search", "--json", "-")
		require.Equal(t, forkclitool.ExitUsage, out.code)
		require.Contains(t, out.stderr, "stdin cannot be read")
	})

	t.Run("TooLarge", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		h.bridge.Limits = forktoolclitest.DefaultLimits
		h.bridge.Limits.MaxRequestBytes = 512
		env := h.env()
		env.Inputs.Stdin = strings.NewReader(`{"query":"` + strings.Repeat("a", 600) + `"}`)
		out := run(t, env, "search", "--json", "-")
		require.Equal(t, forkclitool.ExitUsage, out.code)
		require.Contains(t, out.stderr, "too_large: the input is larger than 512 bytes")

		// Flags fit no source limit, so the request limit stops them.
		out = run(t, env, "search", "--query", strings.Repeat("a", 600))
		require.Equal(t, forkclitool.ExitUsage, out.code)
		require.Contains(t, out.stderr, "too_large: the call request is")
		_, calls, _ := h.recorded()
		require.Empty(t, calls)
	})

	t.Run("Output", func(t *testing.T) {
		t.Parallel()
		result := fixture[struct {
			Result forkclitool.CallResult `json:"result"`
		}](t, "call").Result
		h := newHarness(t, func(_ context.Context, _ int, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
			result := result
			result.RequestID = req.RequestID
			return result, nil
		})

		out := run(t, h.env(), "attach_file", "--path", "/home/coder/report.pdf")
		require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
		require.Equal(t, "Attached report.pdf.\n{\"size\":1024}\n", out.stdout)
		require.Equal(t, "notice: The docs MCP server is unavailable this turn.\n"+
			"attached report.pdf (application/pdf, file 88888888-8888-4888-8888-888888888888)\n", out.stderr)

		out = run(t, h.env(), "attach_file", "--path", "/home/coder/report.pdf", "--output", "json")
		require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
		require.Equal(t, "notice: The docs MCP server is unavailable this turn.\n", out.stderr)
		_, calls, _ := h.recorded()
		want := result
		want.RequestID = calls[len(calls)-1].RequestID
		wantJSON, err := json.Marshal(want)
		require.NoError(t, err)
		require.JSONEq(t, string(wantJSON), out.stdout)
	})

	// Saved and withheld files print their own lines, and a withheld file
	// prints no ID.
	t.Run("AttachmentStates", func(t *testing.T) {
		t.Parallel()
		id := uuid.MustParse("88888888-8888-4888-8888-888888888888")
		h := newHarness(t, func(_ context.Context, _ int, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
			return forkclitool.CallResult{
				Version: forkclitool.Version, RequestID: req.RequestID, ToolID: req.ToolID, Status: forkclitool.CallCompleted,
				Attachments: []forkclitool.Attachment{
					{FileID: &id, Name: "a.txt", MediaType: "text/plain", Kind: forkclitool.AttachmentKindFile, State: forkclitool.AttachmentSaved},
					{Name: "b.txt", MediaType: "text/plain", Kind: forkclitool.AttachmentKindFile, State: forkclitool.AttachmentWithheld},
				},
			}, nil
		})
		out := run(t, h.env(), "attach_file", "--path", "/a", "--no-attach")
		require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
		require.Equal(t, "saved a.txt (text/plain, file "+id.String()+")\nwithheld b.txt (text/plain)\n", out.stderr)
	})

	t.Run("ExitCodes", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			result forkclitool.CallResult
			code   int
			stderr string
		}{
			{name: "InvalidInput", result: forkclitool.CallResult{Status: forkclitool.CallError, Error: forkclitool.NewError(forkclitool.ErrorInvalidInput, "path is required")}, code: forkclitool.ExitUsage, stderr: "coder tool: the call failed: invalid_input: path is required\n"},
			{name: "ToolFailed", result: forkclitool.CallResult{Status: forkclitool.CallError, Error: forkclitool.NewError(forkclitool.ErrorToolFailed, "boom")}, code: forkclitool.ExitToolError, stderr: "coder tool: the call failed: tool_failed: boom\n"},
			{name: "ErrorWithoutDetail", result: forkclitool.CallResult{Status: forkclitool.CallError}, code: forkclitool.ExitToolError, stderr: "coder tool: the call failed\n"},
			{name: "Denied", result: forkclitool.CallResult{Status: forkclitool.CallDenied, Error: forkclitool.NewError(forkclitool.ErrorInvalidInput, "policy")}, code: forkclitool.ExitToolError, stderr: "coder tool: the call was denied: invalid_input: policy\n"},
			{name: "Canceled", result: forkclitool.CallResult{Status: forkclitool.CallCanceled}, code: forkclitool.ExitToolError, stderr: "coder tool: the call was canceled\n"},
			{name: "Uncertain", result: forkclitool.CallResult{Status: forkclitool.CallUncertain, Error: forkclitool.NewError(forkclitool.ErrorUncertain, "link lost")}, code: forkclitool.ExitToolError, stderr: "outcome of the call is unknown"},
			// A tool error is the tool's answer, so busy or unavailable
			// in a result is never retried.
			{name: "ResultBusy", result: forkclitool.CallResult{Status: forkclitool.CallError, Error: forkclitool.NewError(forkclitool.ErrorBusy, "tool busy")}, code: forkclitool.ExitToolError, stderr: "busy: tool busy"},
			{name: "ResultUnavailable", result: forkclitool.CallResult{Status: forkclitool.CallError, Error: forkclitool.NewError(forkclitool.ErrorUnavailable, "mcp down")}, code: forkclitool.ExitToolError, stderr: "unavailable: mcp down"},
		} {
			h := newHarness(t, func(_ context.Context, _ int, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
				result := tc.result
				result.Version, result.RequestID, result.ToolID = forkclitool.Version, req.RequestID, req.ToolID
				result.Content = []forkclitool.Content{{Type: "text", Text: "partial"}}
				return result, nil
			})
			out := run(t, h.env(), "search", "--query", "a")
			require.Equal(t, tc.code, out.code, tc.name)
			require.Equal(t, "partial\n", out.stdout, tc.name)
			require.Contains(t, out.stderr, tc.stderr, tc.name)
			require.NotContains(t, out.stderr, "again in", tc.name)
			dials, calls, cancels := h.recorded()
			require.Equal(t, 1, dials, tc.name)
			require.Len(t, calls, 1, tc.name)
			require.Empty(t, cancels, tc.name)
		}
	})
}

func TestRunRetry(t *testing.T) {
	t.Parallel()

	t.Run("PredispatchThenCompleted", func(t *testing.T) {
		t.Parallel()
		for _, code := range []forkclitool.ErrorCode{forkclitool.ErrorBusy, forkclitool.ErrorUnavailable} {
			h := newHarness(t, func(ctx context.Context, attempt int, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
				if attempt < forktoolcli.MaxCallAttempts {
					return forkclitool.CallResult{}, forkclitool.NewError(code, "not now")
				}
				return completed("done")(ctx, attempt, req)
			})
			out := run(t, h.env(), "search", "--query", "a")
			require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
			require.Equal(t, "done\n", out.stdout)
			require.Contains(t, out.stderr, string(code)+": not now; sending the same call again in 1ms (attempt 2 of 3)")
			require.Contains(t, out.stderr, "again in 2ms (attempt 3 of 3)")
			dials, calls, _ := h.recorded()
			require.Equal(t, 1, dials, "a retry never dials again")
			require.Len(t, calls, forktoolcli.MaxCallAttempts)
			for _, call := range calls {
				require.Equal(t, calls[0].RequestID, call.RequestID, "a retry keeps the request ID")
				require.JSONEq(t, `{"query":"a"}`, string(call.Input))
			}
		}
	})

	t.Run("GivesUp", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, func(context.Context, int, forkclitool.CallRequest) (forkclitool.CallResult, error) {
			return forkclitool.CallResult{}, forkclitool.NewError(forkclitool.ErrorBusy, "too many calls")
		})
		out := run(t, h.env(), "search", "--query", "a")
		require.Equal(t, forkclitool.ExitToolError, out.code)
		require.Empty(t, out.stdout)
		require.True(t, strings.HasSuffix(out.stderr, "coder tool: busy: too many calls\n"), out.stderr)
		_, calls, _ := h.recorded()
		require.Len(t, calls, forktoolcli.MaxCallAttempts)
	})

	t.Run("ClosedAfterPredispatchError", func(t *testing.T) {
		t.Parallel()
		// The bridge answers busy and closes. The call was not
		// dispatched, and there is no connection to send it again on.
		var dials, calls atomic.Int32
		dial := func(context.Context) (io.ReadWriteCloser, error) {
			dials.Add(1)
			client, server := net.Pipe()
			go scriptedBridge(server, func(frame forkclitool.Frame) (*forkclitool.Frame, bool) {
				if frame.Method != forkclitool.MethodCall {
					return nil, false
				}
				calls.Add(1)
				return &forkclitool.Frame{Version: forkclitool.Version, ID: frame.ID, Error: forkclitool.NewError(forkclitool.ErrorBusy, "too many calls")}, true
			})
			return client, nil
		}
		out := run(t, forktoolcli.Env{Dial: dial, RetryDelay: 200 * time.Millisecond}, "search", "--query", "a")
		require.Equal(t, forkclitool.ExitToolError, out.code)
		require.Contains(t, out.stderr, "the bridge connection closed before the call could be sent again")
		require.True(t, strings.HasSuffix(out.stderr, "coder tool: busy: too many calls\n"), out.stderr)
		require.NotContains(t, out.stderr, "outcome of the call is unknown")
		require.EqualValues(t, 1, dials.Load())
		require.EqualValues(t, 1, calls.Load())
	})

	t.Run("FrameErrorsNotRetried", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			code forkclitool.ErrorCode
			exit int
		}{
			{code: forkclitool.ErrorUncertain, exit: forkclitool.ExitToolError},
			{code: forkclitool.ErrorCanceled, exit: forkclitool.ExitToolError},
			{code: forkclitool.ErrorDenied, exit: forkclitool.ExitToolError},
			{code: forkclitool.ErrorGrantExpired, exit: forkclitool.ExitToolError},
			{code: forkclitool.ErrorInvalidInput, exit: forkclitool.ExitUsage},
		} {
			h := newHarness(t, func(context.Context, int, forkclitool.CallRequest) (forkclitool.CallResult, error) {
				return forkclitool.CallResult{}, forkclitool.NewError(tc.code, "no")
			})
			out := run(t, h.env(), "search", "--query", "a")
			require.Equal(t, tc.exit, out.code, tc.code)
			require.Equal(t, "coder tool: "+string(tc.code)+": no\n", out.stderr)
			_, calls, _ := h.recorded()
			require.Len(t, calls, 1, tc.code)
		}
	})

	t.Run("InterruptedWhileWaiting", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitMedium))
		h := newHarness(t, func(context.Context, int, forkclitool.CallRequest) (forkclitool.CallResult, error) {
			return forkclitool.CallResult{}, forkclitool.NewError(forkclitool.ErrorUnavailable, "not yet")
		})
		env := h.env()
		env.RetryDelay = time.Hour
		var stdout bytes.Buffer
		stderr := &cancelOnWrite{cancel: cancel}
		env.Stdout, env.Stderr = &stdout, stderr
		code := forktoolcli.Run(ctx, env, []string{"search", "--query", "a"})
		require.Equal(t, forkclitool.ExitToolError, code)
		require.Equal(t, "coder tool: unavailable: not yet; sending the same call again in 1h0m0s (attempt 2 of 3)\n"+
			"coder tool: interrupted; the call was not dispatched and was not sent again\n", stderr.String())
		_, calls, cancels := h.recorded()
		require.Len(t, calls, 1)
		require.Empty(t, cancels)
	})
}

func TestRunLost(t *testing.T) {
	t.Parallel()

	t.Run("ConnectionClosed", func(t *testing.T) {
		t.Parallel()
		var h *harness
		h = newHarness(t, func(context.Context, int, forkclitool.CallRequest) (forkclitool.CallResult, error) {
			h.closeServer()
			return forkclitool.CallResult{}, forkclitool.NewError(forkclitool.ErrorUnavailable, "never seen")
		})
		out := run(t, h.env(), "search", "--query", "a")
		require.Equal(t, forkclitool.ExitToolError, out.code)
		require.Empty(t, out.stdout)
		require.Contains(t, out.stderr, "the outcome of the call is unknown, so it was not sent again")
		require.NotContains(t, out.stderr, "never seen")
		dials, calls, _ := h.recorded()
		require.Equal(t, 1, dials)
		require.Len(t, calls, 1)
	})

	t.Run("WrongRequestID", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, func(ctx context.Context, attempt int, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
			req.RequestID = uuid.New()
			return completed("other")(ctx, attempt, req)
		})
		out := run(t, h.env(), "search", "--query", "a")
		require.Equal(t, forkclitool.ExitToolError, out.code)
		require.Empty(t, out.stdout)
		require.Contains(t, out.stderr, "the outcome of the call is unknown")
		_, calls, _ := h.recorded()
		require.Len(t, calls, 1)
	})

	t.Run("StreamError", func(t *testing.T) {
		t.Parallel()
		// A retryable code on frame ID 0 closes the stream. It says
		// nothing about the call, so the call is not sent again.
		var dials, calls atomic.Int32
		dial := func(context.Context) (io.ReadWriteCloser, error) {
			dials.Add(1)
			client, server := net.Pipe()
			go scriptedBridge(server, func(frame forkclitool.Frame) (*forkclitool.Frame, bool) {
				if frame.Method != forkclitool.MethodCall {
					return nil, false
				}
				calls.Add(1)
				return &forkclitool.Frame{Version: forkclitool.Version, Error: forkclitool.NewError(forkclitool.ErrorUnavailable, "unreadable frame")}, true
			})
			return client, nil
		}
		out := run(t, forktoolcli.Env{Dial: dial}, "search", "--query", "a")
		require.Equal(t, forkclitool.ExitToolError, out.code)
		require.Contains(t, out.stderr, "unavailable: unreadable frame; the outcome of the call is unknown, so it was not sent again")
		require.EqualValues(t, 1, dials.Load())
		require.EqualValues(t, 1, calls.Load())
	})
}

// cancelOnWrite cancels a context once the CLI announces a retry.
type cancelOnWrite struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	cancel context.CancelFunc
}

func (w *cancelOnWrite) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if bytes.Contains(p, []byte("again in")) {
		w.cancel()
	}
	return w.buf.Write(p)
}

func (w *cancelOnWrite) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// scriptedBridge answers hello and describe like the relay. answer may
// replace the answer to any other frame and close the connection after it.
func scriptedBridge(rwc net.Conn, answer func(forkclitool.Frame) (*forkclitool.Frame, bool)) {
	defer rwc.Close()
	reader := bufio.NewReader(rwc)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return
		}
		frame, err := forkclitool.UnmarshalFrame(bytes.TrimSuffix(line, []byte("\n")))
		if err != nil {
			return
		}
		response := forkclitool.Frame{Version: forkclitool.Version, ID: frame.ID}
		closeAfter := false
		switch frame.Method {
		case forkclitool.MethodHello:
			response.Result, _ = json.Marshal(forkclitool.HelloResult{Version: forkclitool.Version, Capabilities: allCapabilities, Limits: forktoolclitest.DefaultLimits})
		case forkclitool.MethodDescribe:
			response.Result, _ = json.Marshal(runTools["search"])
		default:
			var replaced *forkclitool.Frame
			replaced, closeAfter = answer(frame)
			if replaced == nil {
				return
			}
			response = *replaced
		}
		out, err := forkclitool.MarshalFrame(response)
		if err != nil {
			return
		}
		if _, err := rwc.Write(out); err != nil || closeAfter {
			return
		}
	}
}

func TestRunCancel(t *testing.T) {
	t.Parallel()

	blocking := func(started chan<- uuid.UUID, release <-chan struct{}) func(context.Context, int, forkclitool.CallRequest) (forkclitool.CallResult, error) {
		return func(ctx context.Context, _ int, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
			started <- req.RequestID
			select {
			case <-release:
			case <-ctx.Done():
			}
			return forkclitool.CallResult{Version: forkclitool.Version, RequestID: req.RequestID, Status: forkclitool.CallCanceled}, nil
		}
	}

	t.Run("Signal", func(t *testing.T) {
		t.Parallel()
		started := make(chan uuid.UUID, 1)
		release := make(chan struct{})
		h := newHarness(t, blocking(started, release))
		h.bridge.Cancel = func(_ context.Context, req forkclitool.CancelRequest) (forkclitool.CancelResult, error) {
			h.mu.Lock()
			h.cancels = append(h.cancels, req)
			h.mu.Unlock()
			close(release)
			return forkclitool.CancelResult{Version: forkclitool.Version, RequestID: req.RequestID, Status: forkclitool.CallCanceled}, nil
		}
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitMedium))
		done := make(chan runOutput, 1)
		go func() { done <- runCtx(ctx, h.env(), "search", "--query", "a") }()
		requestID := testutil.RequireReceive(testutil.Context(t, testutil.WaitMedium), t, started)
		cancel()
		out := testutil.RequireReceive(testutil.Context(t, testutil.WaitMedium), t, done)
		require.Equal(t, forkclitool.ExitToolError, out.code)
		require.Empty(t, out.stdout)
		require.Equal(t, "coder tool: interrupted; the call was canceled\n", out.stderr)
		dials, calls, cancels := h.recorded()
		require.Equal(t, 1, dials)
		require.Len(t, calls, 1)
		require.Equal(t, []forkclitool.CancelRequest{{Version: forkclitool.Version, RequestID: requestID, Reason: forkclitool.CancelSignal}}, cancels)
	})

	t.Run("CompletedFirst", func(t *testing.T) {
		t.Parallel()
		started := make(chan uuid.UUID, 1)
		release := make(chan struct{})
		h := newHarness(t, blocking(started, release))
		h.bridge.Cancel = func(_ context.Context, req forkclitool.CancelRequest) (forkclitool.CancelResult, error) {
			close(release)
			return forkclitool.CancelResult{Version: forkclitool.Version, RequestID: req.RequestID, Status: forkclitool.CallCompleted}, nil
		}
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitMedium))
		done := make(chan runOutput, 1)
		go func() { done <- runCtx(ctx, h.env(), "search", "--query", "a") }()
		testutil.RequireReceive(testutil.Context(t, testutil.WaitMedium), t, started)
		cancel()
		out := testutil.RequireReceive(testutil.Context(t, testutil.WaitMedium), t, done)
		require.Equal(t, forkclitool.ExitToolError, out.code)
		require.Contains(t, out.stderr, "completed before it could be canceled, but its output was lost")
	})

	t.Run("NoCapability", func(t *testing.T) {
		t.Parallel()
		started := make(chan uuid.UUID, 1)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		h := newHarness(t, blocking(started, release))
		h.bridge.Capabilities = nil
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitMedium))
		done := make(chan runOutput, 1)
		go func() { done <- runCtx(ctx, h.env(), "search", "--query", "a") }()
		testutil.RequireReceive(testutil.Context(t, testutil.WaitMedium), t, started)
		cancel()
		out := testutil.RequireReceive(testutil.Context(t, testutil.WaitMedium), t, done)
		require.Equal(t, forkclitool.ExitToolError, out.code)
		require.Equal(t, "coder tool: interrupted; the bridge cannot cancel calls, so the call may still run\n", out.stderr)
		_, _, cancels := h.recorded()
		require.Empty(t, cancels)
	})

	t.Run("CancelFails", func(t *testing.T) {
		t.Parallel()
		started := make(chan uuid.UUID, 1)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		h := newHarness(t, blocking(started, release))
		h.bridge.Cancel = nil
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitMedium))
		done := make(chan runOutput, 1)
		go func() { done <- runCtx(ctx, h.env(), "search", "--query", "a") }()
		testutil.RequireReceive(testutil.Context(t, testutil.WaitMedium), t, started)
		cancel()
		out := testutil.RequireReceive(testutil.Context(t, testutil.WaitMedium), t, done)
		require.Equal(t, forkclitool.ExitToolError, out.code)
		assert.Contains(t, out.stderr, "interrupted, and the cancel failed (unavailable: the fake bridge has no handler); the outcome of the call is unknown")
	})

	t.Run("BeforeConnect", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		out := runCtx(ctx, h.env(), "search", "--query", "a")
		require.Equal(t, forkclitool.ExitToolError, out.code)
		require.Equal(t, "coder tool: interrupted\n", out.stderr)
	})

	t.Run("Timeout", func(t *testing.T) {
		t.Parallel()
		started := make(chan uuid.UUID, 1)
		release := make(chan struct{})
		h := newHarness(t, blocking(started, release))
		h.bridge.Limits = forktoolclitest.DefaultLimits
		h.bridge.Limits.CallTimeoutMS = 1
		h.bridge.Cancel = func(_ context.Context, req forkclitool.CancelRequest) (forkclitool.CancelResult, error) {
			h.mu.Lock()
			h.cancels = append(h.cancels, req)
			h.mu.Unlock()
			close(release)
			return forkclitool.CancelResult{Version: forkclitool.Version, RequestID: req.RequestID, Status: forkclitool.CallCanceled}, nil
		}
		env := h.env()
		env.CallGrace = 50 * time.Millisecond
		// The deadline is shorter than DefaultCallGrace, so only the
		// configured grace can time the call out.
		out := runCtx(testutil.Context(t, testutil.WaitShort/2), env, "search", "--query", "a")
		require.Equal(t, forkclitool.ExitToolError, out.code)
		require.Empty(t, out.stdout)
		require.Equal(t, "coder tool: the call timed out; the call was canceled\n", out.stderr)
		requestID := testutil.RequireReceive(testutil.Context(t, testutil.WaitShort), t, started)
		_, calls, cancels := h.recorded()
		require.Len(t, calls, 1)
		require.Equal(t, []forkclitool.CancelRequest{{Version: forkclitool.Version, RequestID: requestID, Reason: forkclitool.CancelTimeout}}, cancels)
	})
}

func TestRunValidate(t *testing.T) {
	t.Parallel()

	t.Run("Describe", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			edit   func(*forkclitool.DescribeResult)
			stderr string
		}{
			{name: "Version", edit: func(d *forkclitool.DescribeResult) { d.Version = "0.9" }, stderr: `the bridge answered describe with version "0.9"`},
			{name: "Name", edit: func(d *forkclitool.DescribeResult) { d.Tool.Name = "other" }, stderr: `the bridge described "other" instead of "search"`},
			{name: "InvalidID", edit: func(d *forkclitool.DescribeResult) { d.Tool.ID = "search" }, stderr: `the bridge described "search": `},
			{name: "IDSource", edit: func(d *forkclitool.DescribeResult) { d.Tool.ID = "mcp:" + uuid.NewString() + "/search" }, stderr: `/search, which does not match source "builtin"`},
			{name: "IDName", edit: func(d *forkclitool.DescribeResult) { d.Tool.ID = "builtin:other" }, stderr: `with tool id builtin:other, which names another tool`},
			{name: "DynamicIDName", edit: func(d *forkclitool.DescribeResult) {
				d.Tool.ID, d.Tool.Source = "dynamic:other", forkclitool.SourceDynamic
			}, stderr: `with tool id dynamic:other, which names another tool`},
			{name: "ProviderIDName", edit: func(d *forkclitool.DescribeResult) {
				d.Tool.ID, d.Tool.Source = "provider:other", forkclitool.SourceProvider
			}, stderr: `with tool id provider:other, which names another tool`},
			{name: "BuiltinScope", edit: func(d *forkclitool.DescribeResult) { d.Tool.ID = "builtin:x/search" }, stderr: `builtin ids have no scope`},
		} {
			h := newHarness(t, completed("never"))
			h.bridge.Describe = func(context.Context, forkclitool.DescribeRequest) (forkclitool.DescribeResult, error) {
				describe := runTools["search"]
				tc.edit(&describe)
				return describe, nil
			}
			for _, args := range [][]string{{"search", "--query", "a"}, {"search", "--help"}} {
				out := run(t, h.env(), args...)
				require.Equal(t, forkclitool.ExitToolError, out.code, tc.name)
				require.Empty(t, out.stdout, tc.name)
				require.Contains(t, out.stderr, tc.stderr, tc.name)
			}
			_, calls, _ := h.recorded()
			require.Empty(t, calls, tc.name)
		}
	})

	t.Run("WhoamiAndList", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		h.bridge.Whoami = func(context.Context, forkclitool.WhoamiRequest) (forkclitool.Whoami, error) {
			whoami := fixture[forkclitool.Whoami](t, "whoami")
			whoami.Version = "0.9"
			return whoami, nil
		}
		h.bridge.List = func(context.Context, forkclitool.ListRequest) (forkclitool.ListResult, error) {
			return forkclitool.ListResult{Version: "0.9", Tools: []forkclitool.ToolSummary{runTools["search"].Tool}}, nil
		}
		for _, method := range []string{"whoami", "list"} {
			out := run(t, h.env(), method)
			require.Equal(t, forkclitool.ExitToolError, out.code, method)
			require.Empty(t, out.stdout, method)
			require.Equal(t, "coder tool: the bridge answered "+method+" with version \"0.9\", not "+forkclitool.Version+"\n", out.stderr)
		}
	})

	t.Run("CallResult", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			edit   func(*forkclitool.CallResult)
			stderr string
		}{
			{name: "Version", edit: func(r *forkclitool.CallResult) { r.Version = "0.9" }, stderr: `the bridge answered the call with version "0.9", not ` + forkclitool.Version},
			{name: "ToolID", edit: func(r *forkclitool.CallResult) { r.ToolID = "builtin:ask" }, stderr: `the bridge answered for tool "builtin:ask" instead of builtin:search`},
		} {
			h := newHarness(t, func(ctx context.Context, attempt int, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
				result, err := completed("other")(ctx, attempt, req)
				tc.edit(&result)
				return result, err
			})
			out := run(t, h.env(), "search", "--query", "a")
			require.Equal(t, forkclitool.ExitToolError, out.code, tc.name)
			require.Empty(t, out.stdout, tc.name)
			require.Contains(t, out.stderr, tc.stderr+"; the outcome of the call is unknown, so it was not sent again", tc.name)
			dials, calls, cancels := h.recorded()
			require.Equal(t, 1, dials, tc.name)
			require.Len(t, calls, 1, tc.name)
			require.Empty(t, cancels, tc.name)
		}
	})

	t.Run("CancelResult", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			edit   func(*forkclitool.CancelResult)
			stderr string
		}{
			{name: "Version", edit: func(r *forkclitool.CancelResult) { r.Version = "0.9" }, stderr: `interrupted, and the bridge answered the cancel with version "0.9", not ` + forkclitool.Version},
			{name: "RequestID", edit: func(r *forkclitool.CancelResult) { r.RequestID = uuid.New() }, stderr: "interrupted, and the bridge answered the cancel for request "},
		} {
			started := make(chan uuid.UUID, 1)
			release := make(chan struct{})
			h := newHarness(t, func(ctx context.Context, _ int, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
				started <- req.RequestID
				select {
				case <-release:
				case <-ctx.Done():
				}
				return forkclitool.CallResult{Version: forkclitool.Version, RequestID: req.RequestID, ToolID: req.ToolID, Status: forkclitool.CallCanceled}, nil
			})
			h.bridge.Cancel = func(_ context.Context, req forkclitool.CancelRequest) (forkclitool.CancelResult, error) {
				close(release)
				result := forkclitool.CancelResult{Version: forkclitool.Version, RequestID: req.RequestID, Status: forkclitool.CallCanceled}
				tc.edit(&result)
				return result, nil
			}
			ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitMedium))
			done := make(chan runOutput, 1)
			go func() { done <- runCtx(ctx, h.env(), "search", "--query", "a") }()
			testutil.RequireReceive(testutil.Context(t, testutil.WaitMedium), t, started)
			cancel()
			out := testutil.RequireReceive(testutil.Context(t, testutil.WaitMedium), t, done)
			require.Equal(t, forkclitool.ExitToolError, out.code, tc.name)
			require.Empty(t, out.stdout, tc.name)
			require.Contains(t, out.stderr, tc.stderr, tc.name)
			require.True(t, strings.HasSuffix(out.stderr, "; the outcome of the call is unknown\n"), out.stderr)
			require.NotContains(t, out.stderr, "the call was canceled", tc.name)
			_, calls, _ := h.recorded()
			require.Len(t, calls, 1, tc.name)
		}
	})
}

func TestRunInterruptBlockedInput(t *testing.T) {
	t.Parallel()
	// The writer of a real pipe stays open, so the read of --json - never
	// ends. An interrupt still ends the command, and no call is sent.
	h := newHarness(t, completed("never"))
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = writer.Close()
		_ = reader.Close()
	})
	_, err = writer.WriteString(`{"query":`)
	require.NoError(t, err)
	reading := make(chan struct{})
	env := h.env()
	env.Inputs.Stdin = &signalReader{Reader: reader, reading: reading}
	ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitMedium))
	done := make(chan runOutput, 1)
	go func() { done <- runCtx(ctx, env, "search", "--json", "-") }()
	testutil.TryReceive(testutil.Context(t, testutil.WaitShort), t, reading)
	cancel()
	out := testutil.RequireReceive(testutil.Context(t, testutil.WaitShort), t, done)
	require.Equal(t, forkclitool.ExitToolError, out.code)
	require.Empty(t, out.stdout)
	require.Equal(t, "coder tool: interrupted\n", out.stderr)
	_, calls, cancels := h.recorded()
	require.Empty(t, calls)
	require.Empty(t, cancels)
}

// signalReader closes reading on its first read.
type signalReader struct {
	io.Reader
	once    sync.Once
	reading chan struct{}
}

func (r *signalReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.reading) })
	return r.Reader.Read(p)
}

func TestRunMCPNames(t *testing.T) {
	t.Parallel()
	// An MCP tool ID carries the name the server listed. The display name
	// is sanitized, truncated or prefixed, so it can differ.
	serverID := uuid.NewString()
	for _, tc := range []struct {
		source forkclitool.Source
		scope  string
	}{
		{source: forkclitool.SourceMCP, scope: serverID},
		{source: forkclitool.SourceMCPInline, scope: serverID},
		{source: forkclitool.SourceMCPInternal, scope: serverID},
		{source: forkclitool.SourceMCPWorkspace, scope: "github"},
	} {
		t.Run(string(tc.source), func(t *testing.T) {
			t.Parallel()
			const display = "srv__search_files_by_patt"
			id := string(tc.source) + ":" + tc.scope + "/search.files-by pattern"
			mcpDescribe := func(id string) forkclitool.DescribeResult {
				return forkclitool.DescribeResult{
					Version:     forkclitool.Version,
					Tool:        forkclitool.ToolSummary{ID: id, Name: display, Source: tc.source, Disposition: forkclitool.DispositionWorkspaceCLI, Summary: "Search files."},
					InputSchema: json.RawMessage(testSchema),
				}
			}
			serve := func(h *harness, describe forkclitool.DescribeResult) {
				h.bridge.Describe = func(_ context.Context, req forkclitool.DescribeRequest) (forkclitool.DescribeResult, error) {
					if req.Name != display {
						return forkclitool.DescribeResult{}, forkclitool.NewError(forkclitool.ErrorUnknownTool, "no tool named "+req.Name)
					}
					return describe, nil
				}
			}

			t.Run("HelpAndCall", func(t *testing.T) {
				t.Parallel()
				h := newHarness(t, completed("found"))
				serve(h, mcpDescribe(id))
				out := run(t, h.env(), display, "--help")
				require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
				require.Contains(t, out.stdout, "Usage: coder tool "+display+" [flags]")
				require.Empty(t, out.stderr)

				out = run(t, h.env(), display, "--query", "a")
				require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
				require.Equal(t, "found\n", out.stdout)
				require.Empty(t, out.stderr)
				_, calls, _ := h.recorded()
				require.Len(t, calls, 1)
				require.Equal(t, id, calls[0].ToolID, "the call names the exact described ID")
			})

			t.Run("ResultForDisplayName", func(t *testing.T) {
				t.Parallel()
				// The result must name the exact ID, not one built from the
				// display name.
				wrong := string(tc.source) + ":" + tc.scope + "/" + display
				h := newHarness(t, func(ctx context.Context, attempt int, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
					result, err := completed("other")(ctx, attempt, req)
					result.ToolID = wrong
					return result, err
				})
				serve(h, mcpDescribe(id))
				out := run(t, h.env(), display, "--query", "a")
				require.Equal(t, forkclitool.ExitToolError, out.code)
				require.Empty(t, out.stdout)
				require.Contains(t, out.stderr, "the bridge answered for tool \""+wrong+"\" instead of "+id+"; the outcome of the call is unknown, so it was not sent again")
				_, calls, _ := h.recorded()
				require.Len(t, calls, 1)
			})

			t.Run("Rejected", func(t *testing.T) {
				t.Parallel()
				other := forkclitool.SourceMCP
				if tc.source == forkclitool.SourceMCP {
					other = forkclitool.SourceMCPInline
				}
				cases := []struct {
					name   string
					edit   func(*forkclitool.DescribeResult)
					stderr string
				}{
					{name: "NoScope", edit: func(d *forkclitool.DescribeResult) { d.Tool.ID = string(tc.source) + ":search" }, stderr: "ids need <scope>/<name>"},
					{name: "EmptyScope", edit: func(d *forkclitool.DescribeResult) { d.Tool.ID = string(tc.source) + ":/search" }, stderr: "ids need <scope>/<name>"},
					{name: "EmptyName", edit: func(d *forkclitool.DescribeResult) { d.Tool.ID = string(tc.source) + ":" + tc.scope + "/" }, stderr: "ids need <scope>/<name>"},
					{name: "UnknownSource", edit: func(d *forkclitool.DescribeResult) { d.Tool.ID = "mcpx:" + tc.scope + "/search" }, stderr: "invalid tool id"},
					{name: "SourceMismatch", edit: func(d *forkclitool.DescribeResult) { d.Tool.Source = other }, stderr: "which does not match source \"" + string(other) + "\""},
					{name: "DisplayName", edit: func(d *forkclitool.DescribeResult) { d.Tool.Name = "search" }, stderr: "the bridge described \"search\" instead of \"" + display + "\""},
				}
				if tc.source != forkclitool.SourceMCPWorkspace {
					cases = append(cases, struct {
						name   string
						edit   func(*forkclitool.DescribeResult)
						stderr string
					}{name: "ScopeNotServerID", edit: func(d *forkclitool.DescribeResult) { d.Tool.ID = string(tc.source) + ":github/search" }, stderr: "scope must be a server config id"})
				}
				for _, c := range cases {
					describe := mcpDescribe(id)
					c.edit(&describe)
					h := newHarness(t, completed("never"))
					serve(h, describe)
					for _, args := range [][]string{{display, "--query", "a"}, {display, "--help"}} {
						out := run(t, h.env(), args...)
						require.Equal(t, forkclitool.ExitToolError, out.code, c.name)
						require.Empty(t, out.stdout, c.name)
						require.Contains(t, out.stderr, c.stderr, c.name)
					}
					_, calls, _ := h.recorded()
					require.Empty(t, calls, c.name)
				}
			})
		})
	}
}

// harnessDiscovery answers Discover from the harness bridge's handlers.
type harnessDiscovery struct{ bridge *forktoolclitest.Bridge }

func (d harnessDiscovery) Whoami(ctx context.Context, req forkclitool.WhoamiRequest) (forkclitool.Whoami, error) {
	return d.bridge.Whoami(ctx, req)
}

func (d harnessDiscovery) List(ctx context.Context, req forkclitool.ListRequest) (forkclitool.ListResult, error) {
	return d.bridge.List(ctx, req)
}

func (d harnessDiscovery) Describe(ctx context.Context, req forkclitool.DescribeRequest) (forkclitool.DescribeResult, error) {
	return d.bridge.Describe(ctx, req)
}

// TestDiscover runs help, list, whoami and tool help through Discover and
// through Run on the same answers: both write the same output and return
// the same exit code. A tool invocation that does not ask for help is not
// handled and writes nothing.
func TestDiscover(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	for _, args := range [][]string{
		{"help"},
		{"--help"},
		{"list"},
		{"list", "--output", "json"},
		{"list", "--help"},
		{"list", "--nope"},
		{"whoami"},
		{"whoami", "--output", "json"},
		{"search", "--help"},
		{"search", "--json", "-", "--nope", "--help", "--output", "json"},
		{"help", "attach_file"},
		{"nope", "--help"},
		{"execute", "--help"},
	} {
		want := run(t, h.env(), args...)
		invocation, err := forktoolcli.ParseInvocation(args)
		require.NoError(t, err, args)
		var stdout, stderr bytes.Buffer
		code, handled := forktoolcli.Discover(testutil.Context(t, testutil.WaitMedium), &stdout, &stderr, invocation, harnessDiscovery{bridge: h.bridge})
		require.True(t, handled, args)
		require.Equal(t, want.code, code, args)
		require.Equal(t, want.stdout, stdout.String(), args)
		require.Equal(t, want.stderr, stderr.String(), args)
	}

	invocation, err := forktoolcli.ParseInvocation([]string{"search", "--query", "a"})
	require.NoError(t, err)
	var stdout, stderr bytes.Buffer
	_, handled := forktoolcli.Discover(testutil.Context(t, testutil.WaitMedium), &stdout, &stderr, invocation, harnessDiscovery{bridge: h.bridge})
	require.False(t, handled)
	require.Empty(t, stdout.String())
	require.Empty(t, stderr.String())
	_, calls, _ := h.recorded()
	require.Empty(t, calls)
}
