package chatd_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
)

// The bash call journals a control action with fork queries, so the store
// of TestCreateWorkspaceTool_BindFailureCreatesNoWorkspace passes them
// through.
func (s failChatBindStore) ForkUnwrap() database.Store { return s.Store }

func (failChatBindStore) ForkWrap(inner forkdb.Store) forkdb.Store { return inner }

// forkCLIToolBash is the bash input a model sends to call tool with the
// JSON input args as one literal `coder tool` command. The upstream tests
// that run through the production path send it where they sent the flat
// call. asyncAfterMS is left out when it is zero.
func forkCLIToolBash(t testing.TB, tool, args string, asyncAfterMS int) string {
	t.Helper()
	require.NotContains(t, args, "'", "the args go in single quotes")
	return forkCLIShellBash(t, "coder tool "+tool+" --json '"+args+"'", asyncAfterMS)
}

// forkCLIShellBash is the bash input a model sends to run command.
func forkCLIShellBash(t testing.TB, command string, asyncAfterMS int) string {
	t.Helper()
	input := map[string]any{"command": command, "description": "run " + strings.Fields(command)[0]}
	if asyncAfterMS > 0 {
		input["async_after_ms"] = asyncAfterMS
	}
	data, err := json.Marshal(input)
	require.NoError(t, err)
	return string(data)
}

// forkCLIToolOutput is the tool result in the bash result of a literal
// `coder tool` call. A call that runs as a whole bash call returns the
// tool's own result. Any other call returns the result an execute call
// gives, whose output is the tool's JSON.
func forkCLIToolOutput(t testing.TB, raw []byte) map[string]any {
	t.Helper()
	var result map[string]any
	require.NoError(t, json.Unmarshal(raw, &result), "bash result: %s", raw)
	output, ok := result["output"].(string)
	if _, exited := result["exit_code"]; !exited || !ok {
		return result
	}
	var inner map[string]any
	require.NoError(t, json.Unmarshal([]byte(output), &inner), "bash output: %s", output)
	return inner
}
