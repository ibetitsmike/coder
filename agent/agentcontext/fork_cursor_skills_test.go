package agentcontext_test

// This file is fork code: it tests that .cursor/skills discovery follows the
// fork-cursor-skills push-response capability (issue #501, pstack adapter
// row 29).

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/agent/agentcontext"
	"github.com/coder/coder/v2/testutil"
)

func cursorSkill(resources []agentcontext.Resource) *agentcontext.Resource {
	for i := range resources {
		if strings.HasSuffix(resources[i].Source, filepath.Join(".cursor", "skills", "ts-fix")) {
			return &resources[i]
		}
	}
	return nil
}

func skillByName(resources []agentcontext.Resource, name string) *agentcontext.Resource {
	for i := range resources {
		if resources[i].Kind == agentcontext.KindSkill && resources[i].Name == name {
			return &resources[i]
		}
	}
	return nil
}

// Discovery includes .cursor/skills only while the resolver carries the
// fork-cursor-skills capability. Without it, or with it off, the container is
// invisible, exactly like upstream.
func TestResolver_CursorSkillsFollowCapability(t *testing.T) {
	t.Parallel()
	for _, advertised := range []bool{true, false} {
		t.Run(strconv.FormatBool(advertised), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			mustWriteSkill(t, filepath.Join(dir, ".cursor", "skills"), "ts-fix", "ts skill")

			advertised := advertised
			r := &agentcontext.Resolver{
				CursorSkillsAdvertised: func() bool { return advertised },
			}
			snap := r.Resolve([]agentcontext.ScanRoot{{Path: dir}})

			got := cursorSkill(snap.Resources)
			if advertised {
				require.NotNil(t, got, "an advertising resolver discovers the .cursor/skills skill")
				require.Equal(t, agentcontext.KindSkill, got.Kind)
				require.Equal(t, agentcontext.StatusOK, got.Status)
				require.Equal(t, "ts skill", got.Description)
			} else {
				require.Nil(t, got, "a resolver without the capability never discovers .cursor/skills")
			}

			// A resolver never wired to a push negotiation keeps discovery to
			// the upstream containers.
			plain := (&agentcontext.Resolver{}).Resolve([]agentcontext.ScanRoot{{Path: dir}})
			require.Nil(t, cursorSkill(plain.Resources))
		})
	}
}

// A same-named skill in an upstream container keeps winning over its
// .cursor/skills twin: .cursor/skills joins at the lowest precedence and
// deduplication keeps the first valid occurrence.
func TestResolver_CursorSkillsLosePrecedence(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteSkill(t, filepath.Join(dir, "skills"), "ts-fix", "upstream wins")
	mustWriteSkill(t, filepath.Join(dir, ".cursor", "skills"), "ts-fix", "cursor twin")

	r := &agentcontext.Resolver{CursorSkillsAdvertised: func() bool { return true }}
	snap := r.Resolve([]agentcontext.ScanRoot{{Path: dir}})

	got := skillByName(snap.Resources, "ts-fix")
	require.NotNil(t, got, "deduplication keeps one valid ts-fix")
	require.Equal(t, "upstream wins", got.Description)
	require.Equal(t, filepath.Join(dir, "skills", "ts-fix"), got.Source)
	require.Nil(t, cursorSkill(snap.Resources), "the .cursor/skills twin is dropped, not just outranked")
	require.Len(t, snap.Resources, 1)
}

// The push path advertises the capability in the response: the Manager
// discovers .cursor/skills only while the fake pusher sets ForkCursorSkills.
func TestRunPush_CursorSkillsFollowCapability(t *testing.T) {
	t.Parallel()
	for _, advertised := range []bool{true, false} {
		t.Run(strconv.FormatBool(advertised), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			mustWriteSkill(t, filepath.Join(dir, ".cursor", "skills"), "ts-fix", "ts skill")
			m := newTestManager(t, agentcontext.ManagerOptions{
				WorkingDir: func() string { return dir },
			})

			p := newFakePusher()
			p.mu.Lock()
			p.resp = &agentcontext.PushResponse{Accepted: true, ForkCursorSkills: advertised}
			p.mu.Unlock()
			ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitShort))
			defer cancel()
			pushDone := make(chan error, 1)
			go func() {
				pushDone <- m.RunPush(ctx, p, agentcontext.PushOptions{
					Logger: testutil.Logger(t).Named("push"),
				})
			}()

			settled := waitSettled(t, p, 1)
			for _, req := range p.snapshot() {
				if req.CapabilityGeneration != 0 {
					require.Nil(t, cursorSkill(req.Resources), "a probe never carries cursor skills")
				}
			}
			got := cursorSkill(settled[len(settled)-1].Resources)
			if advertised {
				require.NotNil(t, got, "an advertising server receives the cursor skill")
			} else {
				require.Nil(t, got, "a server without the capability never receives the cursor skill")
			}

			cancel()
			require.ErrorIs(t, <-pushDone, context.Canceled)
		})
	}
}

// The user-level ~/.cursor/skills root joins the built-in scan roots only
// while the capability is advertised, so a personal Cursor skill is
// discovered without copying it into ~/.coder/skills. Its precedence
// matches ~/.coder/skills: it outranks the working directory, while a
// user-added source outranks it.
func TestManager_CursorSkillsBuiltinRootFollowsCapability(t *testing.T) {
	for _, advertised := range []bool{true, false} {
		advertised := advertised
		t.Run(strconv.FormatBool(advertised), func(t *testing.T) {
			// Point the user-level Cursor tree at a private directory:
			// the package's TestMain shares HOME across parallel tests,
			// so the test must not write into it. The subtests stay
			// sequential because they swap a process-wide hook.
			cursorDir := t.TempDir()
			restore := agentcontext.SetForkCursorConfigDirOverride(cursorDir)
			t.Cleanup(restore)
			mustWriteSkill(t, filepath.Join(cursorDir, "skills"), "user-skill", "user level")
			m := newTestManager(t, agentcontext.ManagerOptions{
				WorkingDir: func() string { return t.TempDir() },
			})

			// The Manager wires its root list and resolver gate to the
			// atomic that a push response sets, so drive the capability
			// through RunPush instead of injecting a resolver callback.
			p := newFakePusher()
			p.mu.Lock()
			p.resp = &agentcontext.PushResponse{Accepted: true, ForkCursorSkills: advertised}
			p.mu.Unlock()
			ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitShort))
			defer cancel()
			pushDone := make(chan error, 1)
			go func() {
				pushDone <- m.RunPush(ctx, p, agentcontext.PushOptions{
					Logger: testutil.Logger(t).Named("push"),
				})
			}()
			settled := waitSettled(t, p, 1)

			resources := m.Snapshot().Resources
			if len(settled) > 0 {
				resources = settled[len(settled)-1].Resources
			}
			var found *agentcontext.Resource
			for i := range resources {
				if strings.HasSuffix(resources[i].Source, filepath.Join(cursorDir, "skills", "user-skill")) {
					found = &resources[i]
				}
			}
			if advertised {
				require.NotNil(t, found, "an advertising server discovers the user-level Cursor skill")
			} else {
				require.Nil(t, found, "a server without the capability never discovers ~/.cursor/skills")
			}

			cancel()
			require.ErrorIs(t, <-pushDone, context.Canceled)
		})
	}
}

// The user-level Cursor root keeps the built-in precedence: a skill in a
// user-added source outranks the Cursor twin, and the Cursor twin outranks
// the working directory's twin, exactly like ~/.coder/skills. The test
// drives a Manager through its push negotiation so the assertion exercises
// the root order scanRootsLocked actually produces, not a hand-built list.
func TestManager_CursorSkillsBuiltinRootPrecedence(t *testing.T) {
	// Point the user-level Cursor tree at a private directory: the
	// package's TestMain shares HOME across parallel tests, so the test
	// must not write into it. The subtests stay sequential because they
	// swap a process-wide hook. The temp dirs are resolved because the
	// Manager canonicalizes its roots.
	cursorDir := testutil.TempDirResolved(t)
	restore := agentcontext.SetForkCursorConfigDirOverride(cursorDir)
	t.Cleanup(restore)
	sourceDir := testutil.TempDirResolved(t)
	workDir := testutil.TempDirResolved(t)
	mustWriteSkill(t, filepath.Join(sourceDir, ".cursor", "skills"), "ts-fix", "user source")
	mustWriteSkill(t, filepath.Join(cursorDir, "skills"), "ts-fix", "user level")
	mustWriteSkill(t, filepath.Join(workDir, "skills"), "ts-fix", "working directory")

	for _, tc := range []struct {
		name       string
		withSource bool
		want       string
	}{
		{name: "user source outranks the Cursor root", withSource: true, want: "user source"},
		{name: "Cursor root outranks the working directory", withSource: false, want: "user level"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			opts := agentcontext.ManagerOptions{
				WorkingDir: func() string { return workDir },
			}
			if tc.withSource {
				opts.InitialSources = []agentcontext.Source{{Path: sourceDir}}
			}
			m := newTestManager(t, opts)

			// The Manager wires its root list and resolver gate to the
			// atomic that a push response sets, so drive the capability
			// through RunPush instead of injecting a resolver callback.
			p := newFakePusher()
			p.mu.Lock()
			p.resp = &agentcontext.PushResponse{Accepted: true, ForkCursorSkills: true}
			p.mu.Unlock()
			ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitShort))
			defer cancel()
			pushDone := make(chan error, 1)
			go func() {
				pushDone <- m.RunPush(ctx, p, agentcontext.PushOptions{
					Logger: testutil.Logger(t).Named("push"),
				})
			}()
			settled := waitSettled(t, p, 1)

			got := skillByName(settled[len(settled)-1].Resources, "ts-fix")
			require.NotNil(t, got, "one valid ts-fix survives deduplication")
			require.Equal(t, tc.want, got.Description,
				"the winner follows the Manager's root order")

			cancel()
			require.ErrorIs(t, <-pushDone, context.Canceled)
		})
	}
}

// A resolver with no capability callback, and one with it off, discovers
// nothing under .cursor/skills.
func TestResolver_CursorSkillsNeverWithoutCapability(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteSkill(t, filepath.Join(dir, ".cursor", "skills"), "ts-fix", "ts skill")

	require.Nil(t, cursorSkill((&agentcontext.Resolver{}).Resolve([]agentcontext.ScanRoot{{Path: dir}}).Resources),
		"a resolver with no wired callback keeps discovery to the upstream containers")
	off := (&agentcontext.Resolver{CursorSkillsAdvertised: func() bool { return false }}).
		Resolve([]agentcontext.ScanRoot{{Path: dir}})
	require.Nil(t, cursorSkill(off.Resources),
		"a resolver with the capability off keeps discovery to the upstream containers")
}

// Creating .cursor/skills after the connection advertised the capability
// fires a re-resolve that includes the new skill, through the parent watch.
func TestRunPush_CursorSkillsContainerCreatedLater(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, ".cursor"), 0o755))
	m := newTestManager(t, agentcontext.ManagerOptions{
		WorkingDir: func() string { return dir },
	})

	p := newFakePusher()
	p.mu.Lock()
	p.resp = &agentcontext.PushResponse{Accepted: true, ForkCursorSkills: true}
	p.mu.Unlock()
	ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitLong))
	defer cancel()
	pushDone := make(chan error, 1)
	go func() {
		pushDone <- m.RunPush(ctx, p, agentcontext.PushOptions{
			Logger: testutil.Logger(t).Named("push"),
		})
	}()
	settled := waitSettled(t, p, 1)
	require.Nil(t, cursorSkill(settled[len(settled)-1].Resources))

	// Run the loop as production does so the created container fires the
	// watcher and the re-resolve lands. Wait for the watcher to be
	// installed before mutating, or the create races watch setup.
	runDone := make(chan error, 1)
	go func() { runDone <- m.Run(ctx) }()
	require.Eventually(t, func() bool { return agentcontext.ManagerWatching(m) },
		testutil.WaitShort, testutil.IntervalFast)

	mustWriteSkill(t, filepath.Join(dir, ".cursor", "skills"), "ts-fix", "ts skill")
	require.Eventually(t, func() bool {
		for _, req := range p.snapshot() {
			if req.CapabilityGeneration == 0 && cursorSkill(req.Resources) != nil {
				return true
			}
		}
		return false
	}, testutil.WaitLong, testutil.IntervalFast, "expected the created container to fire a re-resolve")

	cancel()
	require.ErrorIs(t, <-pushDone, context.Canceled)
}
