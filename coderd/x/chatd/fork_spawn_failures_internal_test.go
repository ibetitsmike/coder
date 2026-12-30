package chatd

// This file tests the fork-spawn-failures experiment on the real spawn_agent
// tool of a turn, and the two limits through `coder tool spawn_agent`.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// spawnFailureWant is the JSON of a failed spawn. text is part of its error.
type spawnFailureWant struct {
	code      string
	retryable bool
	field     string
	limit     float64
	text      string
}

func (w spawnFailureWant) require(t *testing.T, content string) {
	t.Helper()
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(content), &got), content)
	require.Contains(t, got["error"], w.text)
	require.NotEmpty(t, got["next_step"])
	want := map[string]any{"code": w.code, "retryable": w.retryable, "error": got["error"], "next_step": got["next_step"]}
	if w.field != "" {
		want["field"] = w.field
	}
	if w.limit != 0 {
		want["limit"] = w.limit
	}
	require.Equal(t, want, got)
}

func TestForkSpawnFailures(t *testing.T) {
	t.Parallel()

	const raw = "raw-internal-detail"
	type args = map[string]any
	type rootFunc = func(*testing.T, *isolationFixture) database.Chat
	experiments := codersdk.Experiments{
		codersdk.ExperimentForkSpawnFailures,
		codersdk.ExperimentForkAgentDefinitions,
		codersdk.ExperimentForkSubagentIsolation,
	}
	noWorkspace := spawnFailureWant{"workspace_unavailable", true, "isolation", 0, "could not be prepared"}
	plain := func(t *testing.T, f *isolationFixture) database.Chat { return f.rootChat(t, nil) }
	worktree := func(createErr error) rootFunc {
		return func(t *testing.T, f *isolationFixture) database.Chat {
			return f.rootChat(t, &fakeWorktreeConn{createErr: createErr})
		}
	}
	workspace := func(workspaces *fakeWorkspaces) rootFunc {
		return func(t *testing.T, f *isolationFixture) database.Chat {
			workspaces.t, workspaces.db = t, f.db
			root, _ := f.workspaceRoot(t, workspaces)
			return root
		}
	}
	hook := func(status int, response string) rootFunc {
		return func(t *testing.T, f *isolationFixture) database.Chat {
			root := f.rootChat(t, nil)
			f.server.hooks, _ = newForkCLIEventHookTrigger(t, func(forkCLIHookEvent) (int, string) { return status, response })
			return root
		}
	}
	agentError := func(status int) error {
		return codersdk.NewError(status, codersdk.Response{Message: raw, Detail: raw})
	}

	for _, tc := range []struct {
		name string
		root rootFunc
		args args
		want spawnFailureWant
	}{
		{"UnknownType", plain, args{"type": "nope"}, spawnFailureWant{"invalid_argument", false, "type", 0, "type must be one of: general, explore"}},
		{"UnavailableType", plain, args{"type": "computer_use"}, spawnFailureWant{"invalid_argument", false, "type", 0, "experiment is not enabled"}},
		{"MalformedModelConfigID", plain, args{"model_config_id": "nope"}, spawnFailureWant{"invalid_argument", false, "model_config_id", 0, "must be a valid UUID"}},
		{"UnknownModelConfigID", plain, args{"model_config_id": uuid.NewString()}, spawnFailureWant{"model_unavailable", false, "model_config_id", 0, "not found or is disabled"}},
		{"UnknownModel", plain, args{"model": "nope"}, spawnFailureWant{"model_unavailable", false, "model", 0, `unknown model "nope"`}},
		{"ModelConflict", plain, args{"model": "a", "model_config_id": "b"}, spawnFailureWant{"invalid_argument", false, "model", 0, "set only one"}},
		{"ReasoningEffort", plain, args{"reasoning_effort": "turbo"}, spawnFailureWant{"invalid_argument", false, "reasoning_effort", 0, "must be one of none"}},
		{"UnknownIsolation", plain, args{"isolation": "vm"}, spawnFailureWant{"invalid_argument", false, "isolation", 0, "isolation must be one of"}},
		{"NoWorkspace", plain, args{"isolation": "worktree"}, spawnFailureWant{"invalid_argument", false, "isolation", 0, "this chat has none"}},
		{"WorktreeRefused", worktree(agentError(http.StatusBadRequest)), args{"isolation": "worktree"}, spawnFailureWant{"invalid_argument", false, "", 0, "repo_path must be"}},
		{"WorktreeFails", worktree(agentError(http.StatusInternalServerError)), args{"isolation": "worktree"}, noWorkspace},
		{"AgentUnreachable", worktree(xerrors.New(raw)), args{"isolation": "worktree"}, noWorkspace},
		{"WorkspaceFails", workspace(&fakeWorkspaces{createErr: xerrors.New(raw)}), args{"isolation": "workspace"}, noWorkspace},
		{"WorkspaceQuota", workspace(&fakeWorkspaces{buildFails: true, jobErrorCode: "INSUFFICIENT_QUOTA"}), args{"isolation": "workspace"}, spawnFailureWant{"quota_exceeded", false, "isolation", 0, "quota is used up"}},
		{"HookDenies", hook(http.StatusOK, `{"permission":{"decision":"deny"},"user_message":"no database work"}`), args{}, spawnFailureWant{"hook_denied", false, "prompt", 0, "no database work"}},
		{"ArchivedParent", func(t *testing.T, f *isolationFixture) database.Chat {
			root := f.rootChat(t, nil)
			_, err := f.db.ArchiveChatByID(chatdTestContext(t), root.ID)
			require.NoError(t, err)
			return root
		}, args{}, spawnFailureWant{"parent_archived", false, "", 0, "the parent chat is archived"}},
		{"DelegatedParent", func(t *testing.T, f *isolationFixture) database.Chat {
			childID := requireSpawnAgentChildChatID(t, f.spawn(t, f.rootChat(t, nil), args{}))
			child, err := f.db.GetChatByID(chatdTestContext(t), childID)
			require.NoError(t, err)
			return child
		}, args{}, spawnFailureWant{"policy_denied", false, "", 0, "delegated chats cannot create child subagents"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newIsolationFixture(t, experiments)
			resp := f.spawn(t, tc.root(t, f), tc.args)
			require.True(t, resp.IsError, resp.Content)
			require.NotContains(t, resp.Content, raw)
			tc.want.require(t, resp.Content)
		})
	}

	t.Run("MissingCredentials", func(t *testing.T) {
		t.Parallel()
		f := newIsolationFixture(t, experiments)
		insertInternalChatProvider(t, f.db, f.user.ID, "openai-compat", "", false, true, false)
		model := insertInternalChatModelConfigForProvider(t, f.db, f.org.ID, "openai-compat", "gpt-4o-mini", true)
		resp := f.spawn(t, f.rootChat(t, nil), args{"model_config_id": model.ID.String()})
		require.NotContains(t, resp.Content, "openai")
		spawnFailureWant{"model_unavailable", false, "model_config_id", 0, "credentials are unavailable"}.require(t, resp.Content)
	})

	t.Run("HookDispatchFailsClosed", func(t *testing.T) {
		t.Parallel()
		f := newIsolationFixture(t, experiments)
		root := hook(http.StatusInternalServerError, "")(t, f)
		_, err := f.spawnTool(t, root).Run(chatdTestContext(t), fantasy.ToolCall{Input: `{"type":"general","prompt":"do the work"}`})
		require.ErrorContains(t, err, "lifecycle hook returned HTTP status 500")
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()
		f := newIsolationFixture(t, experiments[1:])
		resp := f.spawn(t, worktree(agentError(http.StatusBadRequest))(t, f), args{"isolation": "worktree"})
		require.Equal(t, fantasy.NewTextErrorResponse("create child chat: create worktree: "+raw+": "+raw), resp)
	})

	t.Run("TaskKeepsText", func(t *testing.T) {
		t.Parallel()
		f := newTaskFixture(t, codersdk.Experiments{codersdk.ExperimentForkSpawnFailures, codersdk.ExperimentForkTaskTool})
		resp := f.runTask(t, f.root, args{"prompt": "do the work", "subagent_type": "nope"})
		require.Equal(t, fantasy.NewTextErrorResponse("type must be one of: general, explore"), resp)
	})
}

// TestForkSpawnFailuresNested runs into the two limits through bash calls,
// then into a database error.
func TestForkSpawnFailuresNested(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		limits    ForkLimits
		fromChild bool
		want      spawnFailureWant
	}{
		{"LiveChildLimit", ForkLimits{MaxLiveSubagentsPerFamily: 1}, false, spawnFailureWant{"capacity_exceeded", true, "", 1, "has 1 live subagents and the maximum is 1"}},
		{"DepthLimit", ForkLimits{MaxSubagentDepth: 1}, true, spawnFailureWant{"depth_exceeded", false, "", 1, "the maximum subagent depth is 1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := chatdTestContext(t)
			f := newNestedSubagentsFixture(t, codersdk.Experiments{codersdk.ExperimentForkSpawnFailures, codersdk.ExperimentForkNestedSubagents}, Limits{Fork: tc.limits})
			child, err := f.spawn(t, f.root, childSubagentChatOptions{})
			require.NoError(t, err)
			if tc.fromChild {
				f.root = child
			}
			tools, err := f.server.subagentTools(ctx, func() database.Chat { return f.root }, f.root.LastModelConfigID)
			require.NoError(t, err)
			out := newForkCLIOrchestrationOn(ctx, t, f, tools).call(ctx, t, "call_spawn", forkCLISpawnCommand)
			requireForkCLIFailed(t, out, forkclitool.ErrorToolFailed, "")
			tc.want.require(t, out.Result.Error.Message)
		})
	}

	t.Run("LongHookDenial", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newNestedSubagentsFixture(t, codersdk.Experiments{codersdk.ExperimentForkSpawnFailures}, Limits{})
		denial := strings.Repeat(`no "database" <work> \ für 日本 🚫 `, 60)
		body, err := json.Marshal(map[string]any{"permission": map[string]any{"decision": "deny"}, "user_message": denial})
		require.NoError(t, err)
		f.server.hooks, _ = newForkCLIEventHookTrigger(t, func(forkCLIHookEvent) (int, string) { return http.StatusOK, string(body) })
		tools, err := f.server.subagentTools(ctx, func() database.Chat { return f.root }, f.root.LastModelConfigID)
		require.NoError(t, err)
		o := newForkCLIOrchestrationOn(ctx, t, f, tools)
		out := o.call(ctx, t, "call_spawn", forkCLISpawnCommand)
		requireForkCLIFailed(t, out, forkclitool.ErrorToolFailed, "")

		_, calls, _, err := o.jf.journal.Snapshot(ctx, f.root.ID, forkclijournal.Page{}, 1)
		require.NoError(t, err)
		require.Len(t, calls, 1)
		stored := calls[0].Result.Error.Message
		require.Equal(t, out.Result.Error.Message, stored, "the journal cuts nothing more")
		spawnFailureWant{"hook_denied", false, "prompt", 0, denial[:200]}.require(t, stored)
		var got struct{ Error string }
		require.NoError(t, json.Unmarshal([]byte(stored), &got))
		kept, ok := strings.CutSuffix(got.Error, "…")
		require.True(t, ok, got.Error)
		require.True(t, strings.HasPrefix("user prompt denied by lifecycle hook: "+denial, kept), "the cut is at a rune")
		require.Greater(t, len(stored), forkclijournal.MaxErrorMessage-10, "no more is cut than needed")
	})

	t.Run("DatabaseError", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newNestedSubagentsFixture(t, codersdk.Experiments{codersdk.ExperimentForkSpawnFailures, codersdk.ExperimentForkNestedSubagents}, Limits{})
		_, err := f.sqlDB.ExecContext(ctx, "ALTER TABLE chatd.chat_subagents RENAME TO gone")
		require.NoError(t, err)
		resp := runSpawnAgentTool(ctx, t, f.server, f.root, spawnAgentArgs{Type: subagentTypeGeneral, Prompt: "do the work"})
		require.NotContains(t, resp.Content, "chat_subagents")
		spawnFailureWant{"internal_error", true, "", 0, "an internal error"}.require(t, resp.Content)

		// database.InTx puts the error of a failed rollback around the typed one.
		typed := forkSpawnFailure(spawnPolicyDenied, "", nil, xerrors.New("not here"))
		resp = f.server.forkSpawnErrorResponse(ctx, xerrors.Errorf("defer (pq: raw): %w", typed))
		require.NotContains(t, resp.Content, "pq: raw")
	})
}
