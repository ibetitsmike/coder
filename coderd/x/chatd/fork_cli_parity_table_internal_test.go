package chatd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/x/chatd/chaterror"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// recordingMCPServer registers an org MCP server whose echo tool needs a
// string q. Each call is recorded on the workspace connection, so the effects
// of a parity run show the input the server received.
func (b *forkCLIParityBase) recordingMCPServer(t *testing.T) uuid.UUID {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "org", Version: "1.0.0"}, nil)
	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"q": map[string]any{"type": "string"}},
		"required":   []string{"q"},
	}
	srv.AddTool(&mcp.Tool{Name: "echo", InputSchema: schema},
		func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			b.conn.record("echo " + string(req.Params.Arguments))
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echoed"}}}, nil
		})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(ts.Close)
	return dbgen.MCPServerConfig(t, b.db, database.MCPServerConfig{
		OrganizationID: b.org.ID,
		CreatedBy:      uuid.NullUUID{UUID: b.user.ID, Valid: true},
		Slug:           "org",
		Url:            ts.URL,
	}).ID
}

// TestForkCLIDispatchParityTable runs each row as a model call and as a script
// call, for a builtin and for an MCP tool, under the production classifier.
// want.Conn and want.Hooks are what each path must do on its own, so a handler
// or hook that runs twice, or not at all, fails the row on either path.
func TestForkCLIDispatchParityTable(t *testing.T) {
	t.Parallel()

	const (
		builtin = "read_file"
		org     = "org__echo"
		deny    = `{"permission":{"decision":"deny","reason":"not here"}}`

		readA    = `{"path":"/home/coder/a.txt"}`
		readB    = `{"path":"/home/coder/b.txt"}`
		echoA    = `{"q":"a"}`
		echoB    = `{"q":"b"}`
		readRanA = "read /home/coder/a.txt"
		readRanB = "read /home/coder/b.txt"
	)
	override := func(input string) string {
		return `{"permission":{"decision":"allow","input_override":` + input + `}}`
	}
	pre := []agenthooks.EventType{agenthooks.EventPreToolUse}
	preAndPost := []agenthooks.EventType{agenthooks.EventPreToolUse, agenthooks.EventPostToolUse}

	tests := []struct {
		name  string
		tool  string
		input string
		// preHook is the pre_tool_use response, or empty for no decision.
		preHook string
		// failPost fails the post_tool_use dispatch.
		failPost bool

		// conn is what the handler did on each path.
		conn []string
		// hooks are the hook events of each path in order.
		hooks []agenthooks.EventType
		// status and code are the script's outcome. The model's result is
		// an error result unless status is completed.
		status forkclitool.CallStatus
		code   forkclitool.ErrorCode
		// turnErr is part of the error that fails the turn on both paths.
		turnErr string
		// modelText is the result the model step keeps when the turn fails.
		// It is empty when the step is discarded.
		modelText string
	}{
		{name: "Builtin/Allow", tool: builtin, input: readA, conn: []string{readRanA}, hooks: preAndPost, status: forkclitool.CallCompleted},
		{name: "MCP/Allow", tool: org, input: echoA, conn: []string{"echo " + echoA}, hooks: preAndPost, status: forkclitool.CallCompleted},

		{name: "Builtin/Deny", tool: builtin, input: readA, preHook: deny, hooks: pre, status: forkclitool.CallDenied, code: forkclitool.ErrorDenied},
		{name: "MCP/Deny", tool: org, input: echoA, preHook: deny, hooks: pre, status: forkclitool.CallDenied, code: forkclitool.ErrorDenied},

		{name: "Builtin/InputOverride", tool: builtin, input: readA, preHook: override(readB), conn: []string{readRanB}, hooks: preAndPost, status: forkclitool.CallCompleted},
		{name: "MCP/InputOverride", tool: org, input: echoA, preHook: override(echoB), conn: []string{"echo " + echoB}, hooks: preAndPost, status: forkclitool.CallCompleted},

		{
			name: "Builtin/InvalidOverride", tool: builtin, input: readA, preHook: override(`{"path":7}`), hooks: pre,
			status: forkclitool.CallError, code: forkclitool.ErrorTurnFailed, turnErr: "hook input override for tool read_file",
		},
		// Neither path checks MCP input against its schema, so an override
		// of the wrong type is for the MCP server to refuse.
		{name: "MCP/InvalidOverride", tool: org, input: echoA, preHook: override(`{"q":7}`), conn: []string{`echo {"q":7}`}, hooks: preAndPost, status: forkclitool.CallCompleted},
		// A hook response that does not decode fails the turn for any tool.
		{
			name: "MCP/DuplicateKeyOverride", tool: org, input: echoA, preHook: override(`{"q":"b","q":"c"}`), hooks: pre,
			status: forkclitool.CallError, code: forkclitool.ErrorTurnFailed, turnErr: `duplicate key "q"`,
		},

		{name: "Builtin/DuplicateKeys", tool: builtin, input: `{"path":"/a","path":"/b"}`, status: forkclitool.CallError, code: forkclitool.ErrorInvalidInput},
		{name: "MCP/DuplicateKeys", tool: org, input: `{"q":"a","q":"b"}`, conn: []string{"echo " + echoB}, hooks: preAndPost, status: forkclitool.CallCompleted},

		{name: "Builtin/MissingRequiredField", tool: builtin, input: `{}`, status: forkclitool.CallError, code: forkclitool.ErrorInvalidInput},
		{name: "MCP/MissingRequiredField", tool: org, input: `{}`, conn: []string{"echo {}"}, hooks: preAndPost, status: forkclitool.CallCompleted},

		{
			name: "Builtin/PostHookFailure", tool: builtin, input: readA, failPost: true, conn: []string{readRanA}, hooks: preAndPost,
			status: forkclitool.CallError, code: forkclitool.ErrorTurnFailed, turnErr: "500", modelText: "contents",
		},
		{
			name: "MCP/PostHookFailure", tool: org, input: echoA, failPost: true, conn: []string{"echo " + echoA}, hooks: preAndPost,
			status: forkclitool.CallError, code: forkclitool.ErrorTurnFailed, turnErr: "500", modelText: "echoed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			b := newForkCLIParityBase(t)
			chat := b.rootChat(t, database.NullChatPlanMode{}, b.recordingMCPServer(t))
			p := newForkCLIParity(t, b.server, b.db, chat, b.conn, nil)
			p.cli.Classify = forkCLIClassifyTool
			hooks, consumer := newForkCLIEventHookTrigger(t, func(event forkCLIHookEvent) (int, string) {
				switch {
				case event.Type == agenthooks.EventPreToolUse && tt.preHook != "":
					return http.StatusOK, tt.preHook
				case event.Type == agenthooks.EventPostToolUse && tt.failPost:
					return http.StatusInternalServerError, ""
				default:
					return http.StatusOK, "{}"
				}
			})
			b.server.hooks, p.cli.Hooks, p.hooks = hooks, hooks, consumer

			model, modelEffects, cli, cliEffects := p.both(t, tt.tool, tt.input)

			require.Equal(t, tt.conn, modelEffects.Conn, "model path")
			require.Equal(t, tt.conn, cliEffects.Conn, "script path")
			requireForkCLIHookTypes(t, modelEffects, append([]agenthooks.EventType{}, tt.hooks...)...)
			requireForkCLIHookTypes(t, cliEffects, append([]agenthooks.EventType{}, tt.hooks...)...)
			switch {
			case tt.turnErr != "":
				require.Equal(t, modelEffects, cliEffects)
				require.ErrorContains(t, model.Err, tt.turnErr)
				require.ErrorContains(t, cli.Err, tt.turnErr)
				require.Equal(t, codersdk.ChatErrorKindHookDispatchFailed, chaterror.Classify(model.Err).Kind)
				require.Equal(t, codersdk.ChatErrorKindHookDispatchFailed, chaterror.Classify(cli.Err).Kind)
				// By design a script reads only that the call failed the
				// turn, while a model step keeps the result it got.
				requireForkCLIError(t, cli, tt.status, tt.code)
				require.Equal(t, forkCLITurnFailedMessage, cli.Result.Error.Message)
				if tt.modelText == "" {
					require.Nil(t, model.Result.Result)
					return
				}
				text, isErr := forkCLIParityModelText(t, model.Result)
				require.False(t, isErr, text)
				require.Contains(t, text, tt.modelText)
			case tt.status == forkclitool.CallCompleted:
				requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
			default:
				requireForkCLIParityRejected(t, model, modelEffects, cli, cliEffects, tt.status, tt.code)
			}
		})
	}
}
