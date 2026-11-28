package sandbox_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/provisioner/sandbox"
	"github.com/coder/coder/v2/provisioner/sandbox/sandboxtest"
	"github.com/coder/coder/v2/provisionersdk/proto"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

const coderURL = "https://coder.example.com"

// harness is one workspace with a fake runtime and a fake operation log.
type harness struct {
	ws      uuid.UUID
	rt      *sandboxtest.FakeRuntime
	runtime sandbox.Runtime
	ops     *sandboxtest.FakeOperations
	archive []byte
	url     string
}

func newHarness(t *testing.T) *harness {
	rt := sandboxtest.NewFakeRuntime()
	return &harness{ws: uuid.New(), rt: rt, runtime: rt, ops: sandboxtest.NewFakeOperations(), archive: specArchive(t, "sandbox.yaml"), url: coderURL}
}

// build runs plan and apply of one transition for build, as the runner does,
// and a state graph after a successful start.
func (h *harness) build(t *testing.T, build uuid.UUID, transition proto.WorkspaceTransition, state []byte) (*proto.ApplyComplete, *proto.GraphComplete) {
	t.Helper()

	s := serve(t, h.runtime, h.ops, h.archive)
	require.Empty(t, plan(t, s, state).GetError())
	apply := call(t, s, h.apply(build, transition)).GetApply()
	if apply.GetError() != "" || transition != proto.WorkspaceTransition_START {
		return apply, nil
	}
	return apply, graph(t, s, proto.GraphSource_SOURCE_STATE, transition)
}

func (h *harness) apply(build uuid.UUID, transition proto.WorkspaceTransition) *proto.Request {
	return &proto.Request{Type: &proto.Request_Apply{Apply: &proto.ApplyRequest{
		Metadata: &proto.Metadata{
			CoderUrl:            h.url,
			WorkspaceId:         h.ws.String(),
			WorkspaceBuildId:    build.String(),
			WorkspaceTransition: transition,
		},
	}}}
}

func token(t *testing.T, g *proto.GraphComplete) string {
	t.Helper()
	require.Empty(t, g.GetError())
	require.Len(t, g.GetResources(), 1)
	return g.GetResources()[0].GetAgents()[0].GetToken()
}

// startHook runs fn before every Start, so a test can act while a build runs.
type startHook struct {
	*sandboxtest.FakeRuntime
	fn func()
}

func (r startHook) Start(ctx context.Context, id string) error {
	r.fn()
	return r.FakeRuntime.Start(ctx, id)
}

// blockedStart blocks every Start until its context ends.
type blockedStart struct{ *sandboxtest.FakeRuntime }

func (blockedStart) Start(ctx context.Context, _ string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(testutil.WaitShort):
		return xerrors.New("the start was not canceled")
	}
}

// leaseStart closes started on a Start, blocks it until its context ends
// and sends what ended it on stopped.
type leaseStart struct {
	*sandboxtest.FakeRuntime
	started chan struct{}
	stopped chan error
}

func (r leaseStart) Start(ctx context.Context, _ string) error {
	close(r.started)
	err := xerrors.New("the start was not canceled")
	select {
	case <-ctx.Done():
		err = ctx.Err()
	case <-time.After(testutil.WaitShort):
	}
	r.stopped <- err
	return err
}

// startUnderLease applies a start of build on clock and returns once the
// renewals are set up and the start blocks.
func (h *harness) startUnderLease(ctx context.Context, t *testing.T, clock *quartz.Mock, build uuid.UUID) (proto.DRPCProvisioner_SessionClient, leaseStart) {
	t.Helper()
	renewals := clock.Trap().NewTicker("sandbox", "lease")
	defer renewals.Close()
	rt := leaseStart{FakeRuntime: h.rt, started: make(chan struct{}), stopped: make(chan error, 1)}
	s := serveOnClock(t, rt, h.ops, clock, h.archive)
	require.Empty(t, plan(t, s, nil).GetError())
	require.NoError(t, s.Send(h.apply(build, proto.WorkspaceTransition_START)))
	renewals.MustWait(ctx).MustRelease(ctx)
	testutil.TryReceive(ctx, t, rt.started)
	require.True(t, h.ops.Leased(build))
	return s, rt
}

func TestEngineApply(t *testing.T) {
	t.Parallel()

	t.Run("StartCreatesThenStartsWithAgentEnv", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		b := h.ops.NewBuild(h.ws)
		apply, g := h.build(t, b, proto.WorkspaceTransition_START, nil)
		require.Empty(t, apply.GetError())
		require.Equal(t, []string{"Create", "Start"}, h.rt.Calls())
		creates := h.rt.Creates()
		require.Len(t, creates, 1)
		require.Equal(t, sandbox.ContainerName(h.ws), creates[0].ID)
		require.Equal(t, "docker.io/library/alpine:3.20", creates[0].Image)
		require.Equal(t, []string{"/bin/sh", "-c", "sleep infinity"}, creates[0].Entrypoint)
		require.Equal(t, "vim", creates[0].Env["EDITOR"])
		require.Equal(t, coderURL, creates[0].Env[sandbox.EnvAgentURL])
		require.NotEmpty(t, creates[0].Env[sandbox.EnvAgentToken])
		require.Equal(t, creates[0].Env[sandbox.EnvAgentToken], token(t, g))
		require.Contains(t, string(apply.GetState()), sandbox.ContainerName(h.ws))
		require.Equal(t, sandboxtest.OperationDone, h.ops.Status(b))
	})

	t.Run("StartWithoutEntrypointBootstrapsTheAgent", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("the bootstrap is a POSIX shell script")
		}

		// coderd serves the agent binary for the spec's arch. This one is a
		// script that reports how the bootstrap ran it.
		agent := "#!/bin/sh\n[ \"$1\" = --version ] && echo Coder && exit 0\n" +
			"echo \"ran $1 auth=$CODER_AGENT_AUTH url=$CODER_AGENT_URL token=$CODER_AGENT_TOKEN\"\n"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/bin/coder-linux-arm64" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(agent))
		}))
		t.Cleanup(srv.Close)
		h := newHarness(t)
		h.url = srv.URL
		h.archive = specArchive(t, "sandbox.yaml", `  entrypoint: ["/bin/sh", "-c", "sleep infinity"]`+"\n", "", "arch: amd64", "arch: arm64")
		apply, _ := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_START, nil)
		require.Empty(t, apply.GetError())
		create := h.rt.Creates()[0]
		require.NotEmpty(t, create.Entrypoint)

		// A failed bootstrap retries or sleeps, so the context bounds it, and
		// a sleep that returns at once leaves no process behind.
		bin := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(bin, "sleep"), []byte("#!/bin/sh\n"), 0o700)) //nolint:gosec // The stub must be executable.
		ctx := testutil.Context(t, testutil.WaitMedium)
		cmd := exec.CommandContext(ctx, create.Entrypoint[0], create.Entrypoint[1:]...) //nolint:gosec // The engine built the command.
		cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "BINARY_DIR=" + t.TempDir()}
		for k, v := range create.Env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		cmd.WaitDelay = time.Second
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		require.Contains(t, string(out), "ran agent auth=token url="+srv.URL+"/ token="+create.Env[sandbox.EnvAgentToken]+"\n")
	})

	t.Run("EveryStartReplacesTheContainer", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		name := sandbox.ContainerName(h.ws)
		x, g := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_START, nil)
		first := token(t, g)
		stop, _ := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_STOP, x.GetState())
		require.Empty(t, stop.GetError())
		require.Equal(t, x.GetState(), stop.GetState())
		require.Equal(t, sandbox.ContainerStateStopped, h.rt.Containers()[name].State)

		// A start after a stop, and a start of a running container, each
		// replace the container and keep the token.
		again, g := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_START, stop.GetState())
		require.Empty(t, again.GetError())
		require.Equal(t, first, token(t, g))
		_, g = h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_START, again.GetState())
		require.Equal(t, first, token(t, g))
		require.Equal(t, []string{"Create", "Start", "Stop", "Create", "Stop", "Remove", "Create", "Start", "Create", "Stop", "Remove", "Create", "Start"}, h.rt.Calls())

		// A start with spec Y loses its state, and a rollback to spec X
		// arrives with the older state of X. It must not keep the Y container.
		h.archive = specArchive(t, "sandbox.yaml", "alpine:3.20", "alpine:3.21")
		y, _ := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_START, x.GetState())
		require.Empty(t, y.GetError())
		h.archive = specArchive(t, "sandbox.yaml")
		rollback, g := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_START, x.GetState())
		require.Empty(t, rollback.GetError())
		require.Equal(t, first, token(t, g))
		creates := h.rt.Creates()
		require.Len(t, creates, 5)
		require.Equal(t, "docker.io/library/alpine:3.21", creates[3].Image)
		require.Equal(t, "docker.io/library/alpine:3.20", creates[4].Image)
		require.Equal(t, sandbox.ContainerStateRunning, h.rt.Containers()[name].State)
	})

	t.Run("RecreateKeepsTheRecordedToken", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		start, g := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_START, nil)
		first := token(t, g)
		require.NoError(t, h.rt.Remove(context.Background(), sandbox.ContainerName(h.ws)))

		again, g := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_START, start.GetState())
		require.Empty(t, again.GetError())
		require.Equal(t, first, token(t, g))
		creates := h.rt.Creates()
		require.Len(t, creates, 2)
		require.Equal(t, first, creates[1].Env[sandbox.EnvAgentToken])

		// A replay from the older state, as after a lost job state, replaces
		// the container again with the same token.
		replay, g := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_START, start.GetState())
		require.Empty(t, replay.GetError())
		require.Equal(t, first, token(t, g))
		creates = h.rt.Creates()
		require.Len(t, creates, 3)
		require.Equal(t, first, creates[2].Env[sandbox.EnvAgentToken])
	})

	t.Run("VolumesOutliveTheContainerUntilDestroy", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		ctx := context.Background()
		env, withVolume := "  env:\n", "  volumes:\n    - {name: home, path: /home/coder}\n  env:\n"
		h.archive = specArchive(t, "sandbox.yaml", env, withVolume)
		start, _ := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_START, nil)
		stop, _ := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_STOP, start.GetState())
		again, _ := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_START, stop.GetState())
		h.archive = specArchive(t, "sandbox.yaml", env, withVolume, "alpine:3.20", "alpine:3.21")
		changed, _ := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_START, again.GetState())
		require.Empty(t, changed.GetError())
		home := sandbox.ContainerName(h.ws) + "-home"
		creates := h.rt.Creates()
		require.Len(t, creates, 3)
		require.Equal(t, "docker.io/library/alpine:3.21", creates[2].Image)
		for _, c := range creates {
			require.Equal(t, []sandbox.VolumeMount{{Name: home, Path: "/home/coder"}}, c.Volumes)
		}
		require.NotContains(t, h.rt.Calls(), "RemoveVolume")

		// A volume that an older spec declared, and the volume of another
		// workspace, outlive their containers.
		other := sandbox.ContainerName(uuid.New())
		for id, vol := range map[string]string{"older": sandbox.ContainerName(h.ws) + "-old", other: other + "-home"} {
			_, err := h.rt.Create(ctx, sandbox.CreateRequest{ID: id, Volumes: []sandbox.VolumeMount{{Name: vol, Path: "/data"}}})
			require.NoError(t, err)
			require.NoError(t, h.rt.Remove(ctx, id))
		}

		// The destroy removes the running container first, then every volume
		// of the workspace, and only those.
		destroy, _ := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_DESTROY, changed.GetState())
		require.Empty(t, destroy.GetError())
		left, err := h.rt.Volumes(ctx, "")
		require.NoError(t, err)
		require.Equal(t, []string{other + "-home"}, left)
	})

	t.Run("StateOfAnotherHostFailsBeforeTheRuntime", func(t *testing.T) {
		t.Parallel()

		// Replica A starts the container. Replica B reaches another host,
		// where the container is missing.
		h := newHarness(t)
		h.rt.SetHostID("host-a")
		start, _ := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_START, nil)
		require.Empty(t, start.GetError())
		require.Contains(t, string(start.GetState()), `"host":"host-a"`)
		replicaB := sandboxtest.NewFakeRuntime()
		replicaB.SetHostID("host-b")
		h.runtime = replicaB
		for _, tr := range []proto.WorkspaceTransition{proto.WorkspaceTransition_STOP, proto.WorkspaceTransition_DESTROY, proto.WorkspaceTransition_START} {
			b := h.ops.NewBuild(h.ws)
			apply, _ := h.build(t, b, tr, start.GetState())
			for _, want := range []string{`host "host-a"`, `host "host-b"`, "retry the build", "coder delete --orphan"} {
				require.Contains(t, apply.GetError(), want, tr.String())
			}
			require.Empty(t, replicaB.Calls(), tr.String())
			require.Equal(t, sandboxtest.OperationFailed, h.ops.Status(b), tr.String())
			require.JSONEq(t, string(start.GetState()), string(apply.GetState()), tr.String())
		}
		require.Equal(t, sandbox.ContainerStateRunning, h.rt.Containers()[sandbox.ContainerName(h.ws)].State)

		// Replica A still stops it.
		h.runtime = h.rt
		stop, _ := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_STOP, start.GetState())
		require.Empty(t, stop.GetError())
		require.Equal(t, sandbox.ContainerStateStopped, h.rt.Containers()[sandbox.ContainerName(h.ws)].State)
	})

	t.Run("StateWithoutHostRunsOnAnyHost", func(t *testing.T) {
		t.Parallel()

		// A state from before hosts were recorded keeps the old behavior: a
		// stop on another host succeeds, and the next start records its host.
		// A stop that finds the container records its host.
		h := newHarness(t)
		h.rt.SetHostID("host-a")
		start, _ := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_START, nil)
		require.Empty(t, start.GetError())
		var legacy map[string]any
		require.NoError(t, json.Unmarshal(start.GetState(), &legacy))
		delete(legacy, "host")
		state, err := json.Marshal(legacy)
		require.NoError(t, err)
		replicaB := sandboxtest.NewFakeRuntime()
		replicaB.SetHostID("host-b")
		h.runtime = replicaB
		stop, _ := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_STOP, state)
		require.Empty(t, stop.GetError())
		require.Equal(t, []string{"Stop"}, replicaB.Calls())
		require.NotContains(t, string(stop.GetState()), `"host"`)
		h.runtime = h.rt
		found, _ := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_STOP, state)
		require.Empty(t, found.GetError())
		require.Contains(t, string(found.GetState()), `"host":"host-a"`)
		h.runtime = replicaB
		again, _ := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_START, stop.GetState())
		require.Empty(t, again.GetError())
		require.Contains(t, string(again.GetState()), `"host":"host-b"`)
	})

	t.Run("CancelEndsABlockedRuntimeCall", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		b := h.ops.NewBuild(h.ws)
		s := serve(t, blockedStart{h.rt}, h.ops, h.archive)
		require.Empty(t, plan(t, s, nil).GetError())
		require.NoError(t, s.Send(h.apply(b, proto.WorkspaceTransition_START)))
		apply := call(t, s, &proto.Request{Type: &proto.Request_Cancel{Cancel: &proto.CancelRequest{}}}).GetApply()
		require.Contains(t, apply.GetError(), "context canceled")
		require.Equal(t, sandboxtest.OperationFailed, h.ops.Status(b))
	})

	t.Run("LostJobStateReplaysTheStart", func(t *testing.T) {
		t.Parallel()

		// The start completed in the log, but its job state never reached
		// coderd, so the next build has no state and no token.
		h := newHarness(t)
		first := h.ops.NewBuild(h.ws)
		start, _ := h.build(t, first, proto.WorkspaceTransition_START, nil)
		require.Empty(t, start.GetError())
		require.Equal(t, sandboxtest.OperationDone, h.ops.Status(first))

		next := h.ops.NewBuild(h.ws)
		replay, g := h.build(t, next, proto.WorkspaceTransition_START, nil)
		require.Empty(t, replay.GetError())
		creates := h.rt.Creates()
		require.Len(t, creates, 2)
		require.Equal(t, creates[1].Env[sandbox.EnvAgentToken], token(t, g))
		require.Equal(t, sandbox.ContainerStateRunning, h.rt.Containers()[sandbox.ContainerName(h.ws)].State)
		require.Equal(t, sandboxtest.OperationDone, h.ops.Status(next))
	})

	t.Run("CrashedBuildOrphanIsFoundByName", func(t *testing.T) {
		t.Parallel()

		for _, tr := range []proto.WorkspaceTransition{proto.WorkspaceTransition_START, proto.WorkspaceTransition_STOP, proto.WorkspaceTransition_DESTROY} {
			// A crashed build began, created and started its container and
			// never completed or returned a state.
			h := newHarness(t)
			ctx := context.Background()
			crashed := h.ops.NewBuild(h.ws)
			_, err := h.ops.Begin(ctx, h.ws, crashed)
			require.NoError(t, err)
			name := sandbox.ContainerName(h.ws)
			_, err = h.rt.Create(ctx, sandbox.CreateRequest{ID: name, Env: map[string]string{sandbox.EnvAgentToken: "orphan"}})
			require.NoError(t, err)
			require.NoError(t, h.rt.Start(ctx, name))

			apply, g := h.build(t, h.ops.NewBuild(h.ws), tr, nil)
			require.Empty(t, apply.GetError(), tr.String())
			require.Equal(t, sandboxtest.OperationReconciled, h.ops.Status(crashed), tr.String())
			switch tr {
			case proto.WorkspaceTransition_START:
				creates := h.rt.Creates()
				require.Len(t, creates, 2)
				require.Equal(t, creates[1].Env[sandbox.EnvAgentToken], token(t, g))
				require.Equal(t, sandbox.ContainerStateRunning, h.rt.Containers()[name].State)
			case proto.WorkspaceTransition_STOP:
				require.Equal(t, sandbox.ContainerStateStopped, h.rt.Containers()[name].State)
				require.Contains(t, string(apply.GetState()), `"host":"fake-`)
			default:
				require.Empty(t, apply.GetState())
				require.Empty(t, h.rt.Containers())
			}
			if tr != proto.WorkspaceTransition_START {
				// Without a container, the transition succeeds again.
				_ = h.rt.Remove(ctx, name)
				apply, _ = h.build(t, h.ops.NewBuild(h.ws), tr, nil)
				require.Empty(t, apply.GetError(), tr.String())
			}
		}
	})

	t.Run("StateNamingAnotherContainerFails", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		other := sandbox.ContainerName(uuid.New())
		_, err := h.rt.Create(context.Background(), sandbox.CreateRequest{ID: other})
		require.NoError(t, err)
		b := h.ops.NewBuild(h.ws)
		apply, _ := h.build(t, b, proto.WorkspaceTransition_DESTROY, []byte(`{"container_id":"`+other+`"}`))
		require.Contains(t, apply.GetError(), "another workspace")
		require.Contains(t, h.rt.Containers(), other)
		require.Empty(t, h.ops.Status(b))
	})

	t.Run("SupersededBuildDoesNotTouchTheRuntime", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		old := h.ops.NewBuild(h.ws)
		h.ops.NewBuild(h.ws)
		h.rt.Fail("HostID", xerrors.New("docker is down"))
		apply, _ := h.build(t, old, proto.WorkspaceTransition_START, nil)
		require.Contains(t, apply.GetError(), "superseded")
		require.Empty(t, apply.GetState())
		require.Empty(t, h.rt.Calls())
	})

	t.Run("SupersededMidApplyNewerBuildReplacesTheContainer", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		old := h.ops.NewBuild(h.ws)
		var newer uuid.UUID
		h.runtime = startHook{FakeRuntime: h.rt, fn: func() {
			if newer == uuid.Nil {
				newer = h.ops.NewBuild(h.ws)
			}
		}}
		apply, _ := h.build(t, old, proto.WorkspaceTransition_START, nil)
		require.Contains(t, apply.GetError(), "superseded")
		require.Empty(t, apply.GetState())
		require.Contains(t, h.rt.Containers(), sandbox.ContainerName(h.ws))

		// The newer build cannot know the token of the unrecorded container,
		// so it replaces it and reconciles the abandoned operation.
		apply, g := h.build(t, newer, proto.WorkspaceTransition_START, nil)
		require.Empty(t, apply.GetError())
		require.Equal(t, []string{"Create", "Start", "Create", "Stop", "Remove", "Create", "Start"}, h.rt.Calls())
		creates := h.rt.Creates()
		require.Len(t, creates, 2)
		require.Equal(t, creates[1].Env[sandbox.EnvAgentToken], token(t, g))
		require.Equal(t, sandboxtest.OperationReconciled, h.ops.Status(old))
		require.Equal(t, sandboxtest.OperationDone, h.ops.Status(newer))
	})

	// A renewal that finds a newer build ends the runtime calls of the older
	// one, which then releases its lease for the newer build.
	t.Run("SupersededRenewalStopsTheRuntimeAndReleases", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		ctx := testutil.Context(t, testutil.WaitShort)
		clock := quartz.NewMock(t)
		old := h.ops.NewBuild(h.ws)
		s, rt := h.startUnderLease(ctx, t, clock, old)

		h.ops.NewBuild(h.ws)
		clock.Advance(sandbox.LeaseRenewInterval).MustWait(ctx)
		require.ErrorIs(t, testutil.TryReceive(ctx, t, rt.stopped), context.Canceled)
		resp, err := s.Recv()
		require.NoError(t, err)
		require.Contains(t, resp.GetApply().GetError(), "superseded")
		require.Equal(t, []string{"Create"}, h.rt.Calls(), "no runtime call after the failed renewal")
		require.False(t, h.ops.Leased(old))
	})

	// A renewal that never answers ends the runtime calls once the last good
	// renewal is older than the lease minus its margin.
	t.Run("HungRenewalExpiresTheLease", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		ctx := testutil.Context(t, testutil.WaitShort)
		clock := quartz.NewMock(t)
		h.ops.SetRenew(func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})
		b := h.ops.NewBuild(h.ws)
		s, rt := h.startUnderLease(ctx, t, clock, b)

		for range (sandbox.LeaseTTL - sandbox.LeaseMargin) / sandbox.LeaseRenewInterval {
			clock.Advance(sandbox.LeaseRenewInterval).MustWait(ctx)
		}
		require.ErrorIs(t, testutil.TryReceive(ctx, t, rt.stopped), context.Canceled)
		resp, err := s.Recv()
		require.NoError(t, err)
		require.Contains(t, resp.GetApply().GetError(), "lease expired")
		require.Equal(t, []string{"Create"}, h.rt.Calls())
		require.Equal(t, sandboxtest.OperationFailed, h.ops.Status(b))
		require.False(t, h.ops.Leased(b))
	})

	t.Run("CorruptStateFailsBeforeTheOperationLog", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		b := h.ops.NewBuild(h.ws)
		apply, _ := h.build(t, b, proto.WorkspaceTransition_DESTROY, []byte("{not json"))
		require.Contains(t, apply.GetError(), "corrupt")
		require.Empty(t, h.rt.Calls())
		require.Empty(t, h.ops.Status(b))
	})

	t.Run("FailedStartKeepsTheStateAndRecordsFailed", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		b := h.ops.NewBuild(h.ws)
		h.rt.Fail("Start", xerrors.New("boom"))
		apply, _ := h.build(t, b, proto.WorkspaceTransition_START, nil)
		require.Contains(t, apply.GetError(), "boom")
		var state map[string]string
		require.NoError(t, json.Unmarshal(apply.GetState(), &state))
		require.Equal(t, sandbox.ContainerName(h.ws), state["container_id"])
		require.Equal(t, sandboxtest.OperationFailed, h.ops.Status(b))

		// A start that cannot replace the container keeps the recorded token.
		h.rt.Fail("Remove", xerrors.New("stuck"))
		again, _ := h.build(t, h.ops.NewBuild(h.ws), proto.WorkspaceTransition_START, apply.GetState())
		require.Contains(t, again.GetError(), "stuck")
		require.Equal(t, apply.GetState(), again.GetState())
	})
}
