package chatd

// This file is fork code: it stops or fails the generation loop after
// edit_memory applied its edit and before the step was committed, and runs
// the step again.

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// forkMemoryReplay is a chat in a project with the memory "deploy", whose
// body is "a\nc". The search text "a" is still there after the edit to
// "a b", so a second run of the edit would make it "a b b".
type forkMemoryReplay struct {
	db      database.Store
	project database.ChatProject
}

const forkMemoryReplayInput = `{"name":"deploy","edits":[{"search":"a","replace":"a b"}]}`

// seed is the seed of forkCLIParkOptions, and create its create.
func (r *forkMemoryReplay) seed(t *testing.T) func(database.Store, database.Organization, database.ChatModelConfig) {
	return func(db database.Store, org database.Organization, _ database.ChatModelConfig) {
		owner := dbgen.User(t, db, database.User{})
		r.db = db
		r.project = dbgen.ChatProject(t, db, database.ChatProject{OrganizationID: org.ID, OwnerID: owner.ID})
		require.NoError(t, db.UpdateChatProjectACLByID(chatdTestContext(t), database.UpdateChatProjectACLByIDParams{
			ID: r.project.ID, UserACL: database.ChatACL{}, GroupACL: database.ChatACL{org.ID.String(): {Permissions: []policy.Action{policy.ActionRead}}},
		}))
		dbgen.ChatProjectMemory(t, db, database.ChatProjectMemory{
			ProjectID: r.project.ID, OrganizationID: org.ID, CreatedBy: owner.ID, Name: "deploy", Description: "Deploy rules", Body: "a\nc",
		})
	}
}

func (r *forkMemoryReplay) create(opts *CreateOptions) {
	opts.ProjectID = uuid.NullUUID{UUID: r.project.ID, Valid: true}
}

func (r *forkMemoryReplay) body(ctx context.Context, t *testing.T) string {
	t.Helper()
	row, err := r.db.GetChatProjectMemoryByName(ctx, database.GetChatProjectMemoryByNameParams{ProjectID: r.project.ID, Name: "deploy"})
	require.NoError(t, err)
	return row.ChatProjectMemory.Body
}

// other edits another part of the memory, as another agent does.
func (r *forkMemoryReplay) other(ctx context.Context, t *testing.T) {
	t.Helper()
	replace := "d"
	_, _, err := chattool.EditProjectMemory(chattool.WithForkToolRun(ctx, chattool.ForkToolRun{First: true}), r.db, r.project.ID, r.project.OrganizationID, r.project.OwnerID,
		chattool.MemoryEdit{Name: "deploy", Edits: []chattool.MemoryTextEdit{{Search: "c", Replace: &replace}}})
	require.NoError(t, err)
}

// TestForkEditMemoryReplay fails the commit of a step once, after its
// edit_memory call applied, so the generation loop runs the call again.
func TestForkEditMemoryReplay(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// otherBefore and otherAfter say when another agent edits: right
		// before the call is made, or between its two runs.
		otherBefore, otherAfter bool
		// crash fails the first commit of the results.
		crash    bool
		want     string
		wantsErr bool
	}{
		{name: "OwnEdit", crash: true, want: "a b\nc"},
		{name: "ChangedByOther", crash: true, otherAfter: true, want: "a b\nd", wantsErr: true},
		{name: "OtherBeforeAndCrash", otherBefore: true, crash: true, want: "a b\nd"},
		{name: "FirstRunAfterOther", otherBefore: true, want: "a b\nd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				r       forkMemoryReplay
				crashed atomic.Bool
			)
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				noSource:    true,
				experiments: codersdk.Experiments{codersdk.ExperimentForkChildMemory},
				seed:        r.seed(t),
				create:      r.create,
				steps:       [][]chattest.AnthropicChunk{chattest.AnthropicToolCallChunks(chattool.EditMemoryToolName, forkMemoryReplayInput)},
				onStream: func(int) {
					if tc.otherBefore {
						r.other(chatdTestContext(t), t)
					}
				},
				wrap: func(db database.Store) database.Store {
					return forkCLIControlFailStore{Store: db, messages: func() error {
						ctx := chatdTestContext(t)
						if !tc.crash || r.db == nil || r.project.ID == uuid.Nil || !slices.Contains([]string{"a b\nc", "a b\nd"}, r.body(ctx, t)) || !crashed.CompareAndSwap(false, true) {
							return nil
						}
						if tc.otherAfter {
							r.other(ctx, t)
						}
						return xerrors.New("connection reset by peer")
					}}
				},
			})
			f.wait(t, database.ChatStatusWaiting)
			require.Equal(t, tc.crash, crashed.Load())
			require.Equal(t, tc.want, r.body(f.ctx, t))
			results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
			require.Len(t, results, 1)
			require.Equal(t, tc.wantsErr, results[0].IsError, string(results[0].Result))
			if tc.wantsErr {
				require.Contains(t, string(results[0].Result), "outcome unknown")
			} else {
				require.JSONEq(t, `{"edited":"deploy"}`, string(results[0].Result))
			}
		})
	}
}

// TestForkEditMemoryReplayBash stops the server while `coder tool
// edit_memory` runs and its edit is applied. The next server runs the lost
// call again under the same tool call ID. A call that is alone in its step
// and one beside another call take different paths to the tool.
func TestForkEditMemoryReplayBash(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                string
		otherAfter, sibling bool
	}{
		{name: "OwnEdit"},
		{name: "ChangedByOther", otherAfter: true},
		{name: "SiblingOwnEdit", sibling: true},
		{name: "SiblingChangedByOther", sibling: true, otherAfter: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			step := forkCLIBashStep(t, "coder tool edit_memory --json '"+forkMemoryReplayInput+"'")
			if tc.sibling {
				step = forkCLITwoCallStep(step, forkCLIBashStep(t, "coder tool read_memory --name deploy"))
			}
			var r forkMemoryReplay
			applied := make(chan fantasy.ToolResponse, 1)
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				control:     forkCLIControlScope(),
				experiments: codersdk.Experiments{codersdk.ExperimentForkChildMemory},
				seed:        r.seed(t),
				create:      r.create,
				steps:       [][]chattest.AnthropicChunk{step},
				wrapControl: func(tool fantasy.AgentTool) fantasy.AgentTool {
					if tool.Info().Name != chattool.EditMemoryToolName {
						return tool
					}
					return forkCLIStubTool{AgentTool: tool, run: func(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
						resp, err := tool.Run(ctx, call)
						select {
						case applied <- resp:
							<-ctx.Done()
							return fantasy.ToolResponse{}, ctx.Err()
						default:
							return resp, err
						}
					}}
				},
			})
			testutil.Eventually(f.ctx, t, func(context.Context) bool { return len(applied) == 1 }, testutil.IntervalFast)
			require.Equal(t, "a b\nc", r.body(f.ctx, t))
			f.stop(t)
			if !tc.sibling {
				requireForkCLIReleased(t, f.stopped(t))
			}
			want := "a b\nc"
			if tc.otherAfter {
				r.other(f.ctx, t)
				want = "a b\nd"
			}

			f.server = f.serve()
			f.wait(t, database.ChatStatusWaiting)
			require.Equal(t, want, r.body(f.ctx, t))
			results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
			require.Len(t, results, map[bool]int{false: 1, true: 2}[tc.sibling])
			if tc.otherAfter {
				require.Contains(t, string(results[0].Result), "outcome unknown")
			} else {
				require.JSONEq(t, `{"edited":"deploy"}`, string(results[0].Result))
			}
		})
	}
}
