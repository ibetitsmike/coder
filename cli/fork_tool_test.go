package cli_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/cli/clitest"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli/forktoolclitest"
	"github.com/coder/coder/v2/testutil"
)

type forkToolOutput struct {
	code   int
	stdout string
	stderr string
}

func runForkTool(t *testing.T, bridge string, stdin string, args ...string) forkToolOutput {
	t.Helper()
	inv, _ := clitest.New(t, append([]string{"tool"}, args...)...)
	if bridge != "" {
		inv.Environ.Set(forktoolcli.EnvBridge, bridge)
	}
	var stdout, stderr bytes.Buffer
	inv.Stdout, inv.Stderr = &stdout, &stderr
	inv.Stdin = strings.NewReader(stdin)
	err := inv.WithContext(testutil.Context(t, testutil.WaitMedium)).Run()
	out := forkToolOutput{stdout: stdout.String(), stderr: stderr.String()}
	if err != nil {
		var exit interface{ ExitCode() int }
		require.ErrorAs(t, err, &exit, "coder tool %v: %v", args, err)
		out.code = exit.ExitCode()
	}
	return out
}

func TestForkTool(t *testing.T) {
	t.Parallel()

	t.Run("HelpWithoutBridge", func(t *testing.T) {
		t.Parallel()
		for _, args := range [][]string{nil, {"--help"}, {"-h"}, {"help"}} {
			out := runForkTool(t, "", "", args...)
			require.Equal(t, forkclitool.ExitOK, out.code, args)
			require.Contains(t, out.stdout, "Usage: coder tool <command>", args)
			require.Empty(t, out.stderr, args)
		}
	})

	t.Run("NoBridge", func(t *testing.T) {
		t.Parallel()
		for _, args := range [][]string{{"list"}, {"whoami"}, {"search", "--help"}} {
			out := runForkTool(t, "", "", args...)
			require.Equal(t, forkclitool.ExitToolError, out.code, args)
			require.Empty(t, out.stdout, args)
			require.Contains(t, out.stderr, forktoolcli.EnvBridge+" is not set", args)
		}
	})

	t.Run("BadBridgeAddress", func(t *testing.T) {
		t.Parallel()
		out := runForkTool(t, "tcp:127.0.0.1:1", "", "list")
		require.Equal(t, forkclitool.ExitToolError, out.code)
		require.Contains(t, out.stderr, "must be unix:<absolute socket path>")
	})

	t.Run("Bridge", func(t *testing.T) {
		t.Parallel()
		search := forkclitool.ToolSummary{ID: "builtin:search", Name: "search", Source: forkclitool.SourceBuiltin, Disposition: forkclitool.DispositionWorkspaceCLI, Summary: "Search things."}
		addr := forktoolclitest.Listen(t, &forktoolclitest.Bridge{
			Capabilities: forktoolcli.Capabilities,
			List: func(context.Context, forkclitool.ListRequest) (forkclitool.ListResult, error) {
				return forkclitool.ListResult{Version: forkclitool.Version, Tools: []forkclitool.ToolSummary{search}}, nil
			},
			Describe: func(_ context.Context, req forkclitool.DescribeRequest) (forkclitool.DescribeResult, error) {
				if req.Name != "search" {
					return forkclitool.DescribeResult{}, forkclitool.NewError(forkclitool.ErrorUnknownTool, "no tool named "+req.Name)
				}
				return forkclitool.DescribeResult{
					Version:     forkclitool.Version,
					Tool:        search,
					InputSchema: []byte(`{"type":"object","required":["query"],"properties":{"query":{"type":"string"},"limit":{"type":"integer"}}}`),
				}, nil
			},
			Call: func(_ context.Context, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
				return forkclitool.CallResult{
					Version:   forkclitool.Version,
					RequestID: req.RequestID,
					ToolID:    req.ToolID,
					Status:    forkclitool.CallCompleted,
					Content:   []forkclitool.Content{{Type: "json", JSON: req.Input}},
				}, nil
			},
		})

		out := runForkTool(t, addr, "", "list")
		require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
		require.Contains(t, out.stdout, "search")
		require.Contains(t, out.stdout, "Search things.")

		out = runForkTool(t, addr, "", "search", "--help")
		require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
		require.Contains(t, out.stdout, "--query")

		out = runForkTool(t, addr, `{"query":"a","limit":1}`, "search", "--json", "-", "--limit", "2")
		require.Equal(t, forkclitool.ExitOK, out.code, out.stderr)
		require.JSONEq(t, `{"query":"a","limit":2}`, out.stdout)

		out = runForkTool(t, addr, "", "search", "--limit", "x")
		require.Equal(t, forkclitool.ExitUsage, out.code)
		require.Contains(t, out.stderr, "--limit")

		out = runForkTool(t, addr, "", "missing")
		require.Equal(t, forkclitool.ExitUsage, out.code)
		require.Contains(t, out.stderr, "no tool named missing")
	})

	t.Run("OtherCommandsUnaffected", func(t *testing.T) {
		t.Parallel()
		var stdout bytes.Buffer
		inv, _ := clitest.New(t, "version")
		inv.Stdout = &stdout
		require.NoError(t, inv.WithContext(testutil.Context(t, testutil.WaitMedium)).Run())
		require.Contains(t, stdout.String(), "Coder")

		stdout.Reset()
		inv, _ = clitest.New(t, "--help")
		inv.Stdout = &stdout
		require.NoError(t, inv.WithContext(testutil.Context(t, testutil.WaitMedium)).Run())
		require.NotContains(t, stdout.String(), "Call the tools of the Coder Agents chat", "the command stays hidden")
	})
}
