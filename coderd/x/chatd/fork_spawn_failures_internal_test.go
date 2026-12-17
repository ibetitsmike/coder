package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"net/http"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
)

// spawnFailureTools returns the builtin spawn_agent tool with its isolation
// fields and a second builtin tool.
func spawnFailureTools() []fantasy.AgentTool {
	spawn := fantasy.NewAgentTool(spawnAgentToolName, "", func(context.Context, spawnAgentArgs, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		return fantasy.ToolResponse{}, nil
	})
	type otherArgs struct {
		Path string `json:"path"`
	}
	other := fantasy.NewAgentTool("other", "", func(context.Context, otherArgs, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		return fantasy.ToolResponse{}, nil
	})
	return []fantasy.AgentTool{forkSpawnAgentTool{AgentTool: spawn, server: &Server{}}, other}
}

// transcriptResult is the result the transcript stores for a tool result,
// which is also what the model sees on the next step.
func transcriptResult(t *testing.T, result fantasy.ToolResultContent) string {
	t.Helper()
	part := chatprompt.PartFromContent(result)
	require.True(t, part.IsError)
	return string(part.Result)
}

func resultError(t *testing.T, result fantasy.ToolResultContent) string {
	t.Helper()
	failed, ok := result.Result.(fantasy.ToolResultOutputContentError)
	require.True(t, ok, "result is not an error: %#v", result.Result)
	return failed.Error.Error()
}

// responseTranscript converts a tool response as chatloop does and returns
// the transcript result.
func responseTranscript(t *testing.T, resp fantasy.ToolResponse) string {
	t.Helper()
	require.True(t, resp.IsError, resp.Content)
	return transcriptResult(t, fantasy.ToolResultContent{
		ToolName: spawnAgentToolName,
		Result:   fantasy.ToolResultOutputContentError{Error: xerrors.New(resp.Content)},
	})
}

func TestForkSpawnFailuresInput(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "Truncated",
			input: `{"type":"general","prompt":"x"`,
			want:  `{"code":"malformed_input","error":"the input ended after 30 bytes, before the JSON value was complete","next_step":"Call spawn_agent again with one JSON object that matches its schema.","retryable":false}`,
		},
		{
			name:  "Empty",
			input: ``,
			want:  `{"code":"malformed_input","error":"the call had no input","next_step":"Call spawn_agent again with one JSON object that matches its schema.","retryable":false}`,
		},
		{
			name:  "InvalidJSON",
			input: `{"type":}`,
			want:  `{"code":"malformed_input","error":"the 9 bytes received are not valid JSON (byte offset 9)","next_step":"Call spawn_agent again with one JSON object that matches its schema.","retryable":false}`,
		},
		{
			name:  "Concatenated",
			input: `{"type":"general","prompt":"x"} {}`,
			want:  `{"code":"malformed_input","error":"the 34 bytes received hold 2 concatenated JSON values, not one object","next_step":"Call spawn_agent again with one JSON object that matches its schema.","retryable":false}`,
		},
		{
			name:  "MissingPrompt",
			input: `{"type":"general"}`,
			want:  `{"code":"invalid_argument","error":"prompt is required","field":"prompt","next_step":"Call spawn_agent again with prompt set.","retryable":false,"schema":{"type":"string"}}`,
		},
		{
			name:  "WrongType",
			input: `{"type":"general","prompt":1}`,
			want:  `{"code":"invalid_argument","error":"prompt must be a JSON string","field":"prompt","next_step":"Fix prompt to match its schema and call spawn_agent again.","retryable":false,"schema":{"type":"string"}}`,
		},
		{
			name:  "IsolationEnum",
			input: `{"type":"general","prompt":"x","isolation":"sandbox"}`,
			want:  `{"code":"invalid_argument","error":"isolation is not one of the expected values","expected":["shared","worktree","workspace"],"field":"isolation","next_step":"Set isolation to one of the expected values and call spawn_agent again.","retryable":false,"schema":{"enum":["shared","worktree","workspace"],"type":"string"}}`,
		},
		{
			name:  "NotAnObject",
			input: `["general"]`,
			want:  `{"code":"malformed_input","error":"the input is a JSON array, not an object","next_step":"Call spawn_agent again with one JSON object that matches its schema.","retryable":false,"schema":{"required":["type","prompt"],"type":"object"}}`,
		},
		{
			name:  "DuplicateKey",
			input: `{"type":"general","prompt":"x","prompt":"y"}`,
			want:  `{"code":"malformed_input","error":"the input repeats a property, or spells one with different case than the schema","field":"prompt","next_step":"Send each property once, spelled as in the spawn_agent schema, and call spawn_agent again.","retryable":false}`,
		},
		{
			name:  "CaseVariant",
			input: `{"type":"general","Prompt":"x"}`,
			want:  `{"code":"malformed_input","error":"the input repeats a property, or spells one with different case than the schema","field":"prompt","next_step":"Send each property once, spelled as in the spawn_agent schema, and call spawn_agent again.","retryable":false}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			prepared := turnEnvironment{
				Tools:             spawnFailureTools(),
				BuiltinToolNames:  map[string]bool{spawnAgentToolName: true, "other": true},
				ForkSpawnFailures: true,
			}
			call := fantasy.ToolCallContent{ToolCallID: "call-1", ToolName: spawnAgentToolName, Input: tt.input}
			allowed, _, rejected := partitionInvalidToolCalls(prepared, []fantasy.ToolCallContent{call})
			require.Empty(t, allowed)
			require.Len(t, rejected, 1)
			require.Equal(t, "call-1", rejected[0].ToolCallID)
			require.JSONEq(t, tt.want, resultError(t, rejected[0]))
			require.JSONEq(t, tt.want, transcriptResult(t, rejected[0]))
		})
	}
}

// badSchemaSpawnTool is a spawn_agent tool whose schema does not compile.
type badSchemaSpawnTool struct {
	fantasy.AgentTool
}

func (t badSchemaSpawnTool) Info() fantasy.ToolInfo {
	info := t.AgentTool.Info()
	info.Parameters = maps.Clone(info.Parameters)
	info.Parameters["prompt"] = map[string]any{"type": "string", "pattern": "(" + spawnInputMarker}
	return info
}

// spawnInputMarker stands for input bytes the model sent. A validator or
// decoder message can quote them, so no spawn failure may contain it.
const spawnInputMarker = "MARKER_9f3c"

func TestForkSpawnFailuresInputHidesInput(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name  string
		input string
		code  string
		bad   bool
	}{
		{name: "Enum", input: `{"type":"general","prompt":"x","isolation":"MARKER_9f3c"}`, code: spawnFailureInvalidArgument},
		{name: "DuplicateValue", input: `{"type":"general","prompt":"x","prompt":"MARKER_9f3c"}`, code: spawnFailureMalformedInput},
		{name: "DuplicateUnknownKey", input: `{"type":"general","prompt":"x","MARKER_9f3c":1,"MARKER_9f3c":2}`, code: spawnFailureMalformedInput},
		{name: "CaseVariant", input: `{"type":"general","PROMPT":"MARKER_9f3c"}`, code: spawnFailureMalformedInput},
		{name: "WrongType", input: `{"type":"general","prompt":{"MARKER_9f3c":1}}`, code: spawnFailureInvalidArgument},
		{name: "Truncated", input: `{"type":"general","prompt":"MARKER_9f3c`, code: spawnFailureMalformedInput},
		{name: "InvalidJSON", input: `{"type":"general","prompt":MARKER_9f3c}`, code: spawnFailureMalformedInput},
		{name: "Fallback", input: `{"type":"general","prompt":"x"}`, code: spawnFailureInvalidArgument, bad: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tools := spawnFailureTools()
			if tt.bad {
				tools[0] = badSchemaSpawnTool{AgentTool: tools[0]}
			}
			prepared := turnEnvironment{
				Tools:             tools,
				BuiltinToolNames:  map[string]bool{spawnAgentToolName: true, "other": true},
				ForkSpawnFailures: true,
			}
			if tt.bad {
				// The generic check rejects the call with the compile error,
				// which quotes the schema.
				require.ErrorContains(t, validateBuiltinToolInput(prepared, spawnAgentToolName, []byte(tt.input)), spawnInputMarker)
			}
			_, _, rejected := partitionInvalidToolCalls(prepared, []fantasy.ToolCallContent{
				{ToolCallID: "call-1", ToolName: spawnAgentToolName, Input: tt.input},
			})
			require.Len(t, rejected, 1)
			for _, got := range []string{resultError(t, rejected[0]), transcriptResult(t, rejected[0])} {
				require.NotContains(t, got, spawnInputMarker)
				require.NotContains(t, got, "invalid character")
				var failure map[string]any
				require.NoError(t, json.Unmarshal([]byte(got), &failure))
				require.Equal(t, tt.code, failure["code"])
				if tt.bad {
					require.Equal(t, "the input does not match the spawn_agent schema", failure["error"])
					require.Equal(t, map[string]any{"type": "object", "required": []any{"type", "prompt"}}, failure["schema"])
				}
			}
		})
	}

	t.Run("InvalidParameters", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		spawn := fantasy.NewAgentTool(spawnAgentToolName, "", func(context.Context, spawnAgentArgs, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.ToolResponse{}, nil
		})
		on := &Server{experiments: codersdk.Experiments{codersdk.ExperimentForkSpawnFailures}, logger: slogtest.Make(t, nil)}
		off := &Server{logger: slogtest.Make(t, nil)}
		call := fantasy.ToolCall{ID: "call-1", Name: spawnAgentToolName, Input: `{"prompt":MARKER_9f3c}`}
		for name, run := range map[string]func(*Server) (fantasy.ToolResponse, error){
			"Isolation": func(s *Server) (fantasy.ToolResponse, error) {
				return forkSpawnAgentTool{AgentTool: spawn, server: s}.Run(ctx, call)
			},
			"Model": func(s *Server) (fantasy.ToolResponse, error) {
				return forkSpawnModelTool{AgentTool: spawn, server: s}.Run(ctx, call)
			},
		} {
			resp, err := run(on)
			require.NoError(t, err, name)
			require.JSONEq(t, `{"code":"invalid_argument","error":"the input does not decode into the spawn_agent arguments",`+
				`"next_step":"Fix the arguments to match the spawn_agent schema and call spawn_agent again.","retryable":false}`,
				responseTranscript(t, resp), name)

			resp, err = run(off)
			require.NoError(t, err, name)
			require.True(t, resp.IsError, name)
			require.Contains(t, resp.Content, "invalid parameters: invalid character", name)
		}
	})
}

func TestForkSpawnFailuresInputScope(t *testing.T) {
	t.Parallel()

	const badSpawn = `{"type":"general"}`
	const legacySpawn = `This tool call was not executed because its input is invalid: validating root: required: missing properties: ["prompt"]. ` +
		`Retry with a JSON object matching the tool schema, including all required properties and their declared types.`
	malformed := resultError(t, malformedToolResult(fantasy.ToolCallContent{Input: `{`}))
	const legacyOther = `This tool call was not executed because its input is invalid: validating root: required: missing properties: ["path"]. ` +
		`Retry with a JSON object matching the tool schema, including all required properties and their declared types.`

	t.Run("MixedCalls", func(t *testing.T) {
		t.Parallel()
		prepared := turnEnvironment{
			Tools:             spawnFailureTools(),
			BuiltinToolNames:  map[string]bool{spawnAgentToolName: true, "other": true},
			ForkSpawnFailures: true,
		}
		goodSpawn := fantasy.ToolCallContent{ToolCallID: "good", ToolName: spawnAgentToolName, Input: `{"type":"general","prompt":"x"}`}
		allowed, indexes, rejected := partitionInvalidToolCalls(prepared, []fantasy.ToolCallContent{
			{ToolCallID: "bad-spawn", ToolName: spawnAgentToolName, Input: badSpawn},
			goodSpawn,
			{ToolCallID: "bad-other", ToolName: "other", Input: `{}`},
			{ToolCallID: "malformed-other", ToolName: "other", Input: `{`},
		})
		require.Equal(t, []fantasy.ToolCallContent{goodSpawn}, allowed)
		require.Equal(t, []int{1}, indexes)
		require.Len(t, rejected, 3)

		require.Equal(t, "bad-spawn", rejected[0].ToolCallID)
		var failure map[string]any
		require.NoError(t, json.Unmarshal([]byte(transcriptResult(t, rejected[0])), &failure))
		require.Equal(t, spawnFailureInvalidArgument, failure["code"])

		require.Equal(t, "bad-other", rejected[1].ToolCallID)
		require.Equal(t, legacyOther, resultError(t, rejected[1]))
		require.Equal(t, "malformed-other", rejected[2].ToolCallID)
		require.Equal(t, malformed, resultError(t, rejected[2]))
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()
		prepared := turnEnvironment{
			Tools:            spawnFailureTools(),
			BuiltinToolNames: map[string]bool{spawnAgentToolName: true, "other": true},
		}
		_, _, rejected := partitionInvalidToolCalls(prepared, []fantasy.ToolCallContent{
			{ToolName: spawnAgentToolName, Input: badSpawn},
			{ToolName: spawnAgentToolName, Input: `{`},
		})
		require.Len(t, rejected, 2)
		require.Equal(t, legacySpawn, resultError(t, rejected[0]))
		require.Equal(t, malformed, resultError(t, rejected[1]))
	})

	t.Run("NotBuiltin", func(t *testing.T) {
		t.Parallel()
		// An MCP or dynamic tool named spawn_agent keeps the generic
		// handling: no schema check and the generic malformed result.
		prepared := turnEnvironment{
			Tools:             spawnFailureTools(),
			BuiltinToolNames:  map[string]bool{"other": true},
			ForkSpawnFailures: true,
		}
		call := fantasy.ToolCallContent{ToolName: spawnAgentToolName, Input: badSpawn}
		allowed, _, rejected := partitionInvalidToolCalls(prepared, []fantasy.ToolCallContent{
			call,
			{ToolName: spawnAgentToolName, Input: `{`},
		})
		require.Equal(t, []fantasy.ToolCallContent{call}, allowed)
		require.Len(t, rejected, 1)
		require.Equal(t, malformed, resultError(t, rejected[0]))
	})
}

func TestForkSpawnFailuresClassify(t *testing.T) {
	t.Parallel()

	server := &Server{logger: slogtest.Make(t, &slogtest.Options{IgnoreErrors: true})}
	ctx := context.Background()
	classify := func(err error) map[string]any {
		t.Helper()
		var result map[string]any
		require.NoError(t, json.Unmarshal([]byte(server.classifySpawnFailure(ctx, err).json()), &result))
		return result
	}

	t.Run("Depth", func(t *testing.T) {
		t.Parallel()
		err := spawnDepthExceeded("cannot create a child agent: this chat is at subagent depth 1 and the maximum subagent depth is 1", 1)
		require.EqualError(t, err, "cannot create a child agent: this chat is at subagent depth 1 and the maximum subagent depth is 1")
		require.Equal(t, map[string]any{
			"code":      spawnFailureDepthExceeded,
			"error":     err.Error(),
			"limit":     float64(1),
			"retryable": false,
			"next_step": "Do the work in this chat; it is at the maximum subagent depth.",
		}, classify(err))
	})

	t.Run("Capacity", func(t *testing.T) {
		t.Parallel()
		err := spawnCapacityExceeded("cannot create a child agent: this chat family has 3 live subagents and the maximum is 3", 3)
		got := classify(xerrors.Errorf("wrapped: %w", err))
		require.Equal(t, spawnFailureCapacityExceeded, got["code"])
		require.Equal(t, float64(3), got["limit"])
		require.Equal(t, true, got["retryable"])
	})

	t.Run("InvalidArgumentExpected", func(t *testing.T) {
		t.Parallel()
		err := spawnInvalidArgument("type", []string{"general", "explore"}, "type must be one of: general, explore")
		require.Equal(t, map[string]any{
			"code":      spawnFailureInvalidArgument,
			"error":     "type must be one of: general, explore",
			"field":     "type",
			"expected":  []any{"general", "explore"},
			"retryable": false,
			"next_step": "Set type to one of the expected values and call spawn_agent again.",
		}, classify(err))
	})

	t.Run("ModelUnavailableHidesCause", func(t *testing.T) {
		t.Parallel()
		cause := xerrors.New("model_config_id not found: pq: secret detail")
		err := spawnModelUnavailable("model_config_id", "model_config_id not found or is disabled", cause)
		require.EqualError(t, err, cause.Error())
		got := classify(err)
		require.Equal(t, spawnFailureModelUnavailable, got["code"])
		require.Equal(t, "model_config_id not found or is disabled", got["error"])
		require.Equal(t, "model_config_id", got["field"])
		require.NotContains(t, server.classifySpawnFailure(ctx, err).json(), "secret")
	})

	t.Run("PolicyAndType", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, spawnFailurePolicyDenied, classify(spawnPolicyDenied("explore chats cannot create child subagents"))["code"])
		require.Equal(t, spawnFailureTypeUnavailable, classify(spawnTypeUnavailable("computer use is not configured"))["code"])
	})

	t.Run("HookDenied", func(t *testing.T) {
		t.Parallel()
		got := classify(xerrors.Errorf("spawn: %w", &chathooks.UserPromptDeniedError{UserMessage: "no secrets in prompts"}))
		require.Equal(t, spawnFailureHookDenied, got["code"])
		require.Equal(t, "no secrets in prompts", got["error"])
		require.Equal(t, "prompt", got["field"])

		got = classify(&chathooks.UserPromptDeniedError{})
		require.Equal(t, "a lifecycle hook denied the child's prompt", got["error"])
	})

	t.Run("HookFailedHidesCause", func(t *testing.T) {
		t.Parallel()
		err := spawnHookFailed(xerrors.New("hook output: token=abc"))
		require.EqualError(t, err, "hook output: token=abc")
		got := classify(err)
		require.Equal(t, spawnFailureHookFailed, got["code"])
		require.NotContains(t, server.classifySpawnFailure(ctx, err).json(), "token")
	})

	t.Run("ParentArchived", func(t *testing.T) {
		t.Parallel()
		got := classify(xerrors.Errorf("create child: %w", chatstate.ErrChatFamilyArchived))
		require.Equal(t, spawnFailureParentArchived, got["code"])
		require.Equal(t, false, got["retryable"])
	})

	t.Run("InternalMasked", func(t *testing.T) {
		t.Parallel()
		err := xerrors.New("insert chat: pq: connection to 10.0.0.5 refused")
		require.Equal(t, map[string]any{
			"code":      spawnFailureInternal,
			"error":     "spawn_agent failed because of an internal error",
			"retryable": true,
			"next_step": "Call spawn_agent again; if it fails again, do the work in this chat.",
		}, classify(err))
	})

	t.Run("Workspace", func(t *testing.T) {
		t.Parallel()
		// A typed, hook or archive failure keeps its class.
		depth := spawnDepthExceeded("too deep", 1)
		require.Same(t, depth, spawnWorkspaceUnavailable(depth))
		denied := &chathooks.UserPromptDeniedError{UserMessage: "no"}
		require.Same(t, denied, spawnWorkspaceUnavailable(denied))
		require.ErrorIs(t, spawnWorkspaceUnavailable(chatstate.ErrChatFamilyArchived), chatstate.ErrChatFamilyArchived)
		require.Equal(t, spawnFailureParentArchived, classify(spawnWorkspaceUnavailable(chatstate.ErrChatFamilyArchived))["code"])
		require.NoError(t, spawnWorkspaceUnavailable(nil))

		// Anything else is masked and keeps its text for the legacy path.
		cause := xerrors.New("provisioner: terraform output with credentials")
		err := spawnWorkspaceUnavailable(cause)
		require.EqualError(t, err, cause.Error())
		require.ErrorIs(t, err, cause)
		got := classify(err)
		require.Equal(t, spawnFailureWorkspaceUnavailable, got["code"])
		require.Equal(t, true, got["retryable"])
		require.NotContains(t, server.classifySpawnFailure(ctx, err).json(), "credentials")
	})

	t.Run("WorkspaceRefused", func(t *testing.T) {
		t.Parallel()
		budget := 10
		cause := xerrors.New("build failed: insufficient quota: 12 of 10 credits")
		quota := spawnQuotaExceeded(&budget, cause)
		require.EqualError(t, quota, cause.Error())
		require.ErrorIs(t, quota, cause)
		require.Equal(t, map[string]any{
			"code":      spawnFailureQuotaExceeded,
			"error":     "the chat owner's workspace quota is used up, so the child's workspace could not be built",
			"field":     "isolation",
			"limit":     float64(10),
			"retryable": false,
			"next_step": "Spawn with isolation shared or worktree, or ask the user to free workspace quota.",
		}, classify(quota))
		require.NotContains(t, classify(spawnQuotaExceeded(nil, cause)), "limit")

		refused := spawnWorkspaceCreateRefused(spawnFailurePolicyDenied, "not permitted", "Do it here.", xerrors.New("forbidden: secret detail"))
		require.EqualError(t, refused, "forbidden: secret detail")
		require.Equal(t, map[string]any{
			"code":      spawnFailurePolicyDenied,
			"error":     "not permitted",
			"field":     "isolation",
			"retryable": false,
			"next_step": "Do it here.",
		}, classify(refused))
	})

	t.Run("WorktreeCreate", func(t *testing.T) {
		t.Parallel()
		// A 5xx from the workspace agent is a setup failure a later call
		// can get past; a 4xx refuses the request.
		setup := worktreeCreateError(codersdk.NewError(http.StatusInternalServerError, codersdk.Response{
			Message: "Failed to create the worktree.", Detail: "fatal: git output",
		}))
		require.EqualError(t, setup, "create worktree: Failed to create the worktree: fatal: git output")
		require.Equal(t, map[string]any{
			"code":      spawnFailureWorkspaceUnavailable,
			"error":     "create worktree: Failed to create the worktree",
			"field":     "isolation",
			"retryable": true,
			"next_step": "Call spawn_agent again later, or spawn with isolation shared.",
		}, classify(setup))

		refused := worktreeCreateError(codersdk.NewError(http.StatusConflict, codersdk.Response{
			Message: `branch "agent/x" already exists.`,
		}))
		got := classify(refused)
		require.Equal(t, spawnFailureWorkspaceUnavailable, got["code"])
		require.Equal(t, false, got["retryable"])
		require.Equal(t, "Spawn with isolation shared, or do the work in this chat.", got["next_step"])

		unsupported := classify(worktreeCreateError(codersdk.NewError(http.StatusNotFound, codersdk.Response{})))
		require.Equal(t, false, unsupported["retryable"])
	})

	t.Run("Replay", func(t *testing.T) {
		t.Parallel()
		got := classify(spawnReplayConflict("another run took over", false, "Stop."))
		require.Equal(t, spawnFailureReplayConflict, got["code"])
		require.Equal(t, false, got["retryable"])
		require.Equal(t, "Stop.", got["next_step"])
	})
}

func TestForkSpawnFailuresErrorResponse(t *testing.T) {
	t.Parallel()

	err := spawnDepthExceeded("too deep", 2)
	on := &Server{experiments: codersdk.Experiments{codersdk.ExperimentForkSpawnFailures}, logger: slogtest.Make(t, nil)}
	off := &Server{logger: slogtest.Make(t, nil)}
	ctx := context.Background()

	resp := on.forkSpawnErrorResponse(ctx, err)
	require.JSONEq(t, `{"code":"depth_exceeded","error":"too deep","limit":2,"next_step":"Do the work in this chat; it is at the maximum subagent depth.","retryable":false}`,
		responseTranscript(t, resp))

	// The Task tool and the experiment off keep the text.
	require.Equal(t, fantasy.NewTextErrorResponse("too deep"), on.forkSpawnErrorResponse(withForkLegacySpawnFailures(ctx), err))
	require.Equal(t, fantasy.NewTextErrorResponse("too deep"), off.forkSpawnErrorResponse(ctx, err))
}

func TestForkSpawnFailuresAtSpawnTool(t *testing.T) {
	t.Parallel()

	withFailures := codersdk.Experiments{codersdk.ExperimentForkNestedSubagents, codersdk.ExperimentForkSpawnFailures}

	t.Run("Depth", func(t *testing.T) {
		t.Parallel()
		f := newNestedSubagentsFixture(t, withFailures, Limits{Fork: ForkLimits{MaxSubagentDepth: 1}})
		ctx := chatdTestContext(t)
		child, err := f.spawn(t, f.root, childSubagentChatOptions{})
		require.NoError(t, err)

		resp := runSpawnAgentTool(ctx, t, f.server, child, spawnAgentArgs{Type: subagentTypeGeneral, Prompt: "delegate work"})
		require.JSONEq(t, `{"code":"depth_exceeded","error":"cannot create a child agent: this chat is at subagent depth 1 and the maximum subagent depth is 1",`+
			`"limit":1,"next_step":"Do the work in this chat; it is at the maximum subagent depth.","retryable":false}`, responseTranscript(t, resp))
		f.requireNoChildren(t, child)
	})

	t.Run("Capacity", func(t *testing.T) {
		t.Parallel()
		f := newNestedSubagentsFixture(t, withFailures, Limits{})
		ctx := chatdTestContext(t)
		_, err := f.fdb.UpsertChatOrganizationSubagentLimits(ctx, forkdb.UpsertChatOrganizationSubagentLimitsParams{
			OrganizationID:   f.root.OrganizationID,
			MaxLivePerFamily: sql.NullInt32{Int32: 1, Valid: true},
		})
		require.NoError(t, err)

		// The first spawn succeeds as before.
		first := requireSpawnAgentResponse(t, runSpawnAgentTool(ctx, t, f.server, f.root, spawnAgentArgs{Type: subagentTypeGeneral, Prompt: "first"}))
		require.Equal(t, subagentTypeGeneral, first.SubagentType)

		resp := runSpawnAgentTool(ctx, t, f.server, f.root, spawnAgentArgs{Type: subagentTypeGeneral, Prompt: "second"})
		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(responseTranscript(t, resp)), &got))
		require.Equal(t, spawnFailureCapacityExceeded, got["code"])
		require.Equal(t, float64(1), got["limit"])
		require.Equal(t, true, got["retryable"])
		require.NotContains(t, got, "chat_id")
	})

	t.Run("InvalidArguments", func(t *testing.T) {
		t.Parallel()
		f := newNestedSubagentsFixture(t, withFailures, Limits{})
		ctx := chatdTestContext(t)

		resp := runSpawnAgentTool(ctx, t, f.server, f.root, spawnAgentArgs{Type: "nope", Prompt: "x"})
		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(responseTranscript(t, resp)), &got))
		require.Equal(t, spawnFailureInvalidArgument, got["code"])
		require.Equal(t, "type", got["field"])
		require.Contains(t, got["expected"], subagentTypeGeneral)

		resp = runSpawnAgentTool(ctx, t, f.server, f.root, spawnAgentArgs{Type: subagentTypeGeneral, Prompt: "x", ModelConfigID: "not-a-uuid"})
		got = nil
		require.NoError(t, json.Unmarshal([]byte(responseTranscript(t, resp)), &got))
		require.Equal(t, spawnFailureInvalidArgument, got["code"])
		require.Equal(t, "model_config_id", got["field"])

		resp = runSpawnAgentTool(ctx, t, f.server, f.root, spawnAgentArgs{Type: subagentTypeGeneral, Prompt: "x", ModelConfigID: uuid.NewString()})
		got = nil
		require.NoError(t, json.Unmarshal([]byte(responseTranscript(t, resp)), &got))
		require.Equal(t, spawnFailureModelUnavailable, got["code"])
		require.Equal(t, "model_config_id", got["field"])
		f.requireNoChildren(t, f.root)
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()
		f := newNestedSubagentsFixture(t, codersdk.Experiments{codersdk.ExperimentForkNestedSubagents}, Limits{Fork: ForkLimits{MaxSubagentDepth: 1}})
		ctx := chatdTestContext(t)
		child, err := f.spawn(t, f.root, childSubagentChatOptions{})
		require.NoError(t, err)

		resp := runSpawnAgentTool(ctx, t, f.server, child, spawnAgentArgs{Type: subagentTypeGeneral, Prompt: "delegate work"})
		require.Equal(t, fantasy.NewTextErrorResponse("cannot create a child agent: this chat is at subagent depth 1 and the maximum subagent depth is 1"), resp)
		require.JSONEq(t, `{"error":"cannot create a child agent: this chat is at subagent depth 1 and the maximum subagent depth is 1"}`, responseTranscript(t, resp))
	})
}

// The Task tool reads spawn failures as text, so it keeps them with the
// experiment on.
func TestForkSpawnFailuresTaskToolKeepsText(t *testing.T) {
	t.Parallel()

	f := newTaskFixture(t, codersdk.Experiments{codersdk.ExperimentForkTaskTool, codersdk.ExperimentForkSpawnFailures})
	resp := f.runTask(t, f.root, map[string]any{
		"prompt":        "do the work",
		"subagent_type": "does-not-exist",
	})
	require.True(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "type must be one of:")
	require.False(t, json.Valid([]byte(resp.Content)), resp.Content)
}
