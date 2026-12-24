package chatd

import (
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

func forkCLITestDigest(t *testing.T, d *forkCLIDispatcher) string {
	t.Helper()
	snap, err := d.snapshot()
	require.NoError(t, err)
	require.NotEmpty(t, snap.digest)
	return snap.digest
}

// TestForkCLIGrantChecks shows that only a complete, unexpired grant for
// the dispatcher's own bash call and current catalog reaches a tool.
func TestForkCLIGrantChecks(t *testing.T) {
	t.Parallel()

	tests := map[string]func(*forkclitool.Grant){
		"MissingActor":        func(g *forkclitool.Grant) { g.ActorID = uuid.Nil },
		"MissingOrganization": func(g *forkclitool.Grant) { g.OrganizationID = uuid.Nil },
		"MissingChat":         func(g *forkclitool.Grant) { g.ChatID = uuid.Nil },
		"MissingAgent":        func(g *forkclitool.Grant) { g.AgentID = uuid.Nil },
		"MissingWorkspace":    func(g *forkclitool.Grant) { g.WorkspaceID = uuid.Nil },
		"MissingProcess":      func(g *forkclitool.Grant) { g.ProcessID = "" },
		"MissingParentCall":   func(g *forkclitool.Grant) { g.ParentCallID = "" },
		"MissingDigest":       func(g *forkclitool.Grant) { g.PolicyDigest = "" },
		"MissingExpiry":       func(g *forkclitool.Grant) { g.ExpiresAt = time.Time{} },
		"OtherActor":          func(g *forkclitool.Grant) { g.ActorID = uuid.New() },
		"OtherOrganization":   func(g *forkclitool.Grant) { g.OrganizationID = uuid.New() },
		"OtherChat":           func(g *forkclitool.Grant) { g.ChatID = uuid.New() },
		"OtherAgent":          func(g *forkclitool.Grant) { g.AgentID = uuid.New() },
		"OtherWorkspace":      func(g *forkclitool.Grant) { g.WorkspaceID = uuid.New() },
		"OtherProcess":        func(g *forkclitool.Grant) { g.ProcessID = "proc-other" },
		"OtherParentCall":     func(g *forkclitool.Grant) { g.ParentCallID = "call_bash_other" },
		// A digest the caller asserts is compared with the server's own
		// catalog, so a forged one does not hold.
		"ForgedDigest": func(g *forkclitool.Grant) { g.PolicyDigest = "sha256:" + uuid.NewString() },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tool := newForkCLITestTool("todo_read")
			d := newForkCLITestDispatcher(t, nil, tool)
			grant := forkCLITestGrant(t, d)
			mutate(&grant)

			outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), grant, forkCLITestCall("todo_read", `{}`))

			requireForkCLIError(t, outcome, forkclitool.CallError, forkclitool.ErrorGrantExpired)
			require.Empty(t, tool.calls())
		})
	}

	// A dispatcher that was never told its bash call honors no grant, not
	// even one that matches its empty scope.
	t.Run("UnscopedDispatcher", func(t *testing.T) {
		t.Parallel()
		tool := newForkCLITestTool("todo_read")
		d := newForkCLITestDispatcher(t, nil, tool)
		d.Scope = forkCLIGrantScope{}
		grant := forkCLITestGrant(t, d)

		outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), grant, forkCLITestCall("todo_read", `{}`))

		requireForkCLIError(t, outcome, forkclitool.CallError, forkclitool.ErrorGrantExpired)
		require.Empty(t, tool.calls())
	})

	t.Run("Expired", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		clock := quartz.NewMock(t)
		tool := newForkCLITestTool("todo_read")
		d := newForkCLITestDispatcher(t, nil, tool)
		d.Clock = clock
		grant := forkCLITestGrant(t, d)
		grant.ExpiresAt = clock.Now().Add(time.Minute)

		require.Equal(t, forkclitool.CallCompleted, d.Dispatch(ctx, grant, forkCLITestCall("todo_read", `{}`)).Result.Status)
		clock.Advance(time.Minute).MustWait(ctx)
		requireForkCLIError(t, d.Dispatch(ctx, grant, forkCLITestCall("todo_read", `{}`)), forkclitool.CallError, forkclitool.ErrorGrantExpired)
		require.Len(t, tool.calls(), 1)
	})
}

// TestForkCLIGrantDigest shows that the digest is a function of the listed
// catalog and policy alone: stable across tool order, and changed by any
// listed change, so a grant issued before it no longer holds.
func TestForkCLIGrantDigest(t *testing.T) {
	t.Parallel()
	serverID := uuid.New()
	newTools := func() []fantasy.AgentTool {
		read := newForkCLITestTool("read_file")
		read.params = map[string]any{"path": map[string]any{"type": "string"}}
		read.required = []string{"path"}
		return []fantasy.AgentTool{
			read,
			newForkCLITestTool("todo_read"),
			forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("search"), serverID: serverID, original: "find"},
			forkCLITestWorkspaceMCPTool{forkCLIFakeTool: newForkCLITestTool("ws_search"), server: "ws"},
		}
	}

	t.Run("StableAcrossOrder", func(t *testing.T) {
		t.Parallel()
		tools := newTools()
		d := newForkCLITestDispatcher(t, nil, tools...)
		reversed := make([]fantasy.AgentTool, 0, len(tools))
		for i := len(tools) - 1; i >= 0; i-- {
			reversed = append(reversed, tools[i])
		}
		other := newForkCLITestDispatcher(t, nil, reversed...)

		require.Equal(t, forkCLITestDigest(t, d), forkCLITestDigest(t, d))
		require.Equal(t, forkCLITestDigest(t, d), forkCLITestDigest(t, other))
		// The digest does not depend on which bash call holds the grant.
		require.NotEqual(t, d.Scope, other.Scope)
	})

	changes := map[string]func(*forkCLIDispatcher){
		"Schema": func(d *forkCLIDispatcher) {
			read := d.Env.Tools[0].(forkCLIFakeTool)
			read.params = map[string]any{"path": map[string]any{"type": "integer"}}
			d.Env.Tools[0] = read
		},
		"Required": func(d *forkCLIDispatcher) {
			read := d.Env.Tools[0].(forkCLIFakeTool)
			read.required = nil
			d.Env.Tools[0] = read
		},
		"Description": func(d *forkCLIDispatcher) {
			todo := d.Env.Tools[1].(forkCLIFakeTool)
			todo.description = "changed"
			d.Env.Tools[1] = todo
		},
		"Authority": func(d *forkCLIDispatcher) {
			d.Classify = func(identity forkCLIToolIdentity) forkCLIAuthority {
				if identity.Name == "todo_read" {
					return forkCLIAuthorityUnknown
				}
				return forkCLIAuthorityScript
			}
		},
		"Exclusive": func(d *forkCLIDispatcher) {
			d.Env.ExclusiveToolNames = map[string]bool{"todo_read": true}
		},
		"MCPServer": func(d *forkCLIDispatcher) {
			search := d.Env.Tools[2].(forkCLITestMCPTool)
			search.serverID = uuid.New()
			d.Env.Tools[2] = search
		},
		"MCPOriginalName": func(d *forkCLIDispatcher) {
			search := d.Env.Tools[2].(forkCLITestMCPTool)
			search.original = "lookup"
			d.Env.Tools[2] = search
		},
		"MCPSource": func(d *forkCLIDispatcher) {
			d.MCPSources = map[uuid.UUID]forkCLISource{serverID: forkCLISourceMCPInline}
		},
		"WorkspaceServer": func(d *forkCLIDispatcher) {
			ws := d.Env.Tools[3].(forkCLITestWorkspaceMCPTool)
			ws.server = "other"
			d.Env.Tools[3] = ws
		},
		"UnrelatedToolAdded": func(d *forkCLIDispatcher) {
			d.Env.Tools = append(d.Env.Tools, newForkCLITestTool("todo_write"))
			d.Env.BuiltinToolNames["todo_write"] = true
		},
		"UnrelatedToolRemoved": func(d *forkCLIDispatcher) {
			d.Env.Tools = d.Env.Tools[1:]
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			tools := newTools()
			todo := tools[1].(forkCLIFakeTool)
			d := newForkCLITestDispatcher(t, nil, tools...)
			grant := forkCLITestGrant(t, d)

			change(d)

			require.NotEqual(t, grant.PolicyDigest, forkCLITestDigest(t, d))
			requireForkCLIError(t, d.Dispatch(ctx, grant, forkCLITestCall("todo_read", `{}`)), forkclitool.CallError, forkclitool.ErrorGrantExpired)
			require.Empty(t, todo.calls())
		})
	}

	// A tool no script can see, such as a provider tool, is outside the
	// digest.
	t.Run("UnlistedChange", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		tools := newTools()
		todo := tools[1].(forkCLIFakeTool)
		d := newForkCLITestDispatcher(t, nil, tools...)
		grant := forkCLITestGrant(t, d)

		d.Env.ProviderTools = []chatloop.ProviderTool{forkCLIWebSearch(), forkCLIComputer()}

		require.Equal(t, grant.PolicyDigest, forkCLITestDigest(t, d))
		require.Equal(t, forkclitool.CallCompleted, d.Dispatch(ctx, grant, forkCLITestCall("todo_read", `{}`)).Result.Status)
		require.Len(t, todo.calls(), 1)
	})
}

// TestForkCLIGrantBeforeJournal shows that a call refused for its grant or
// its binding never reaches the journal, so it can neither record a row nor
// read a stored result.
func TestForkCLIGrantBeforeJournal(t *testing.T) {
	t.Parallel()

	t.Run("StaleDigest", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		tool := newForkCLITestTool("todo_read")
		d := newForkCLITestDispatcher(t, nil, tool)
		c := f.coordinator(t, d, f.scope(t))
		inv := forkCLITestCall("todo_read", `{}`)

		d.Env.ExclusiveToolNames = map[string]bool{"todo_read": true}

		requireForkCLIError(t, c.Call(ctx, inv), forkclitool.CallError, forkclitool.ErrorGrantExpired)
		_, ok := f.row(ctx, t, inv.RequestID)
		require.False(t, ok)
		require.Empty(t, tool.calls())
	})

	t.Run("OtherBashCall", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		tool := newForkCLITestTool("todo_read")
		d := newForkCLITestDispatcher(t, nil, tool)
		scope := f.bound(t)
		grant := f.grant(t, d, scope)
		inv := forkCLITestCall("todo_read", `{}`)
		d.Scope.ProcessID = "proc-other"

		requireForkCLIError(t, d.dispatch(ctx, grant, inv, nil, scope), forkclitool.CallError, forkclitool.ErrorGrantExpired)
		_, ok := f.row(ctx, t, inv.RequestID)
		require.False(t, ok)
		require.Empty(t, tool.calls())
	})

	t.Run("AmbiguousBinding", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		first, second := newForkCLITestTool("todo_read"), newForkCLITestTool("todo_read")
		d := newForkCLITestDispatcher(t, nil, first, second)
		c := f.coordinator(t, d, f.scope(t))
		inv := forkCLITestCall("todo_read", `{}`)

		requireForkCLIError(t, c.Call(ctx, inv), forkclitool.CallError, forkclitool.ErrorUnavailable)
		_, ok := f.row(ctx, t, inv.RequestID)
		require.False(t, ok)
		require.Empty(t, first.calls())
		require.Empty(t, second.calls())
	})

	// A schema that stops encoding refuses its tool, which changes the
	// digest, so the earlier grant no longer holds.
	t.Run("UnreadableSchema", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		tool := newForkCLITestTool("todo_read")
		d := newForkCLITestDispatcher(t, nil, tool)
		c := f.coordinator(t, d, f.scope(t))
		inv := forkCLITestCall("todo_read", `{}`)

		broken := newForkCLITestTool("todo_read")
		broken.params = map[string]any{"x": make(chan int)}
		d.Env.Tools = []fantasy.AgentTool{broken}

		_, err := d.mintGrant(d.now().Add(time.Hour))
		require.NoError(t, err)
		requireForkCLIError(t, c.Call(ctx, inv), forkclitool.CallError, forkclitool.ErrorGrantExpired)
		_, ok := f.row(ctx, t, inv.RequestID)
		require.False(t, ok)
		require.Empty(t, tool.calls())
		require.Empty(t, broken.calls())
	})
}

// TestForkCLIJournalGrantScope shows that a journal scope serves only the
// bash call its grant names.
func TestForkCLIJournalGrantScope(t *testing.T) {
	t.Parallel()

	tests := map[string]func(*forkCLIJournalScope){
		"Organization": func(s *forkCLIJournalScope) { s.Key.OrganizationID = uuid.New() },
		"Chat":         func(s *forkCLIJournalScope) { s.Key.ChatID = uuid.New() },
		"ParentCall":   func(s *forkCLIJournalScope) { s.Key.ProviderCallID = "call_bash_other" },
		"Actor":        func(s *forkCLIJournalScope) { s.ActorID = uuid.New() },
		"Agent":        func(s *forkCLIJournalScope) { s.AgentID = uuid.New() },
		"Process":      func(s *forkCLIJournalScope) { s.ProcessID = "proc-other" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newForkCLIJournalFixture(t)
			d := newForkCLITestDispatcher(t, nil, newForkCLITestTool("todo_read"))
			scope := f.scope(t)
			grant := f.grant(t, d, scope)
			mutate(scope)

			_, err := newForkCLIJournaledCoordinator(testutil.Context(t, testutil.WaitShort), d, grant, 4, scope)
			require.Error(t, err)
		})
	}
}
