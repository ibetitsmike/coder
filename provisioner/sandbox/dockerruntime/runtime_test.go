package dockerruntime_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/provisioner/sandbox"
	"github.com/coder/coder/v2/provisioner/sandbox/dockerruntime"
	"github.com/coder/coder/v2/provisioner/sandbox/sandboxtest"
	"github.com/coder/coder/v2/testutil"
)

const testImage = "alpine:3.21"

// newRuntime connects to the Docker daemon. fork-ci sets
// FORK_SANDBOX_DOCKER_TEST=1, and then a missing daemon fails the test
// instead of skipping it.
func newRuntime(t *testing.T) *dockerruntime.Runtime {
	t.Helper()
	if os.Getenv("FORK_SANDBOX_DOCKER_TEST") != "1" {
		t.Skip("set FORK_SANDBOX_DOCKER_TEST=1 to run against a Docker daemon")
	}
	rt, err := dockerruntime.New(testutil.Context(t, testutil.WaitLong), "")
	require.NoError(t, err, "FORK_SANDBOX_DOCKER_TEST=1 needs a Docker daemon")
	t.Cleanup(func() { _ = rt.Close() })
	return rt
}

// TestRuntimeContract runs the runtime contract against a Docker daemon.
func TestRuntimeContract(t *testing.T) {
	t.Parallel()
	rt := newRuntime(t)
	sandboxtest.RuntimeContract(t, testImage, func(*testing.T) sandbox.Runtime {
		return rt
	})
}

// TestForeignContainer checks that the runtime leaves alone a container of
// the same name that it did not create.
func TestForeignContainer(t *testing.T) {
	t.Parallel()
	rt := newRuntime(t)
	ctx := testutil.Context(t, testutil.WaitSuperLong)
	c, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	// Pull covers the image, as a build would have done before the create.
	require.NoError(t, rt.Pull(ctx, testImage))
	id := "sbx-foreign-" + uuid.NewString()
	_, err = c.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:   id,
		Config: &container.Config{Image: testImage, Entrypoint: []string{"sleep", "300"}},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = c.ContainerRemove(context.Background(), id, client.ContainerRemoveOptions{Force: true})
	})

	_, err = rt.Create(ctx, sandbox.CreateRequest{ID: id, Image: testImage})
	require.ErrorIs(t, err, dockerruntime.ErrNotOwned)
	require.NotErrorIs(t, err, sandbox.ErrExists)
	_, err = rt.Status(ctx, id)
	require.ErrorIs(t, err, dockerruntime.ErrNotOwned)
	require.ErrorIs(t, rt.Start(ctx, id), dockerruntime.ErrNotOwned)
	require.ErrorIs(t, rt.Stop(ctx, id, time.Second), dockerruntime.ErrNotOwned)
	require.ErrorIs(t, rt.Remove(ctx, id), dockerruntime.ErrNotOwned)

	in, err := c.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	require.NoError(t, err)
	require.Equal(t, container.StateCreated, in.Container.State.Status)
}

// TestVolumeKeepsData checks that a file written to a volume is still there
// in a new container, and that the runtime refuses a volume of the name that
// it did not create.
func TestVolumeKeepsData(t *testing.T) {
	t.Parallel()
	rt := newRuntime(t)
	ctx := testutil.Context(t, testutil.WaitSuperLong)
	c, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })

	id := "sbx-volume-" + uuid.NewString()
	vol := id + "-data"
	t.Cleanup(func() {
		_ = rt.Remove(context.Background(), id)
		_ = rt.RemoveVolume(context.Background(), vol)
	})
	run := func(script string) int {
		t.Helper()
		_, err := rt.Create(ctx, sandbox.CreateRequest{
			ID: id, Image: testImage, Entrypoint: []string{"sh", "-c", script},
			Volumes: []sandbox.VolumeMount{{Name: vol, Path: "/data"}},
		})
		require.NoError(t, err)
		require.NoError(t, rt.Start(ctx, id))
		require.Eventually(t, func() bool {
			got, err := rt.Status(ctx, id)
			return err == nil && got.State == sandbox.ContainerStateStopped
		}, testutil.WaitLong, testutil.IntervalFast)
		in, err := c.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		require.NoError(t, err)
		require.NoError(t, rt.Remove(ctx, id))
		return in.Container.State.ExitCode
	}
	require.Equal(t, 0, run("echo kept > /data/marker"))
	require.Equal(t, 0, run("test \"$(cat /data/marker)\" = kept"))

	foreign := "sbx-foreign-" + uuid.NewString()
	_, err = c.VolumeCreate(ctx, client.VolumeCreateOptions{Name: foreign})
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = c.VolumeRemove(context.Background(), foreign, client.VolumeRemoveOptions{}) })
	_, err = rt.Create(ctx, sandbox.CreateRequest{
		ID: "sbx-foreign-" + uuid.NewString(), Image: testImage,
		Volumes: []sandbox.VolumeMount{{Name: foreign, Path: "/data"}},
	})
	require.ErrorIs(t, err, dockerruntime.ErrNotOwned)
	require.ErrorIs(t, rt.RemoveVolume(ctx, foreign), dockerruntime.ErrNotOwned)
	names, err := rt.Volumes(ctx, foreign)
	require.NoError(t, err)
	require.Empty(t, names)
}

// TestRemoveVolumeWaitsForCreate checks that a volume removal cannot reach
// the daemon between the volume create and the container create of a
// Create that mounts it.
func TestRemoveVolumeWaitsForCreate(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var calls []string
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	labeled := volume.Volume{Name: "sbx-v-home", Labels: map[string]string{dockerruntime.LabelSandbox: "true"}}
	config := &container.Config{Labels: labeled.Labels}
	docker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := r.Method + " " + r.URL.Path[strings.Index(r.URL.Path[1:], "/")+1:]
		mu.Lock()
		calls = append(calls, call)
		mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("Api-Version", "1.47")
			_, _ = w.Write([]byte("OK"))
		case call == "POST /volumes/create":
			close(entered)
			<-release
			_ = json.NewEncoder(w).Encode(labeled)
		case call == "GET /volumes/sbx-v-home":
			_ = json.NewEncoder(w).Encode(labeled)
		case call == "DELETE /volumes/sbx-v-home":
			w.WriteHeader(http.StatusNoContent)
		case call == "POST /containers/create":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(container.CreateResponse{ID: "id"})
		default:
			_ = json.NewEncoder(w).Encode(container.InspectResponse{Config: config, State: &container.State{Status: container.StateCreated}})
		}
	}))
	t.Cleanup(docker.Close)
	t.Cleanup(unblock)
	ctx := testutil.Context(t, testutil.WaitShort)
	rt, err := dockerruntime.New(ctx, "tcp://"+docker.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	created := make(chan error, 1)
	go func() {
		_, err := rt.Create(ctx, sandbox.CreateRequest{ID: "sbx-v", Image: testImage, Volumes: []sandbox.VolumeMount{{Name: "sbx-v-home", Path: "/home"}}})
		created <- err
	}()
	testutil.TryReceive(ctx, t, entered)
	removed := make(chan error, 1)
	go func() { removed <- rt.RemoveVolume(ctx, "sbx-v-home") }()
	select {
	case err := <-removed:
		t.Fatalf("the removal ran during the create: %v", err)
	case <-time.After(testutil.IntervalMedium):
	}
	unblock()
	require.NoError(t, testutil.TryReceive(ctx, t, created))
	require.NoError(t, testutil.TryReceive(ctx, t, removed))
	mu.Lock()
	defer mu.Unlock()
	require.Less(t, slices.Index(calls, "POST /containers/create"), slices.Index(calls, "GET /volumes/sbx-v-home"))
}

// TestCreateMapsLoopbackToTheHost checks what the runtime asks the daemon
// for: the agent URL with a loopback host names the Docker host instead, the
// container maps that name to the host gateway, and other variables stay.
func TestCreateMapsLoopbackToTheHost(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var created container.CreateRequest
	docker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("Api-Version", "1.47")
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			created = container.CreateRequest{}
			if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(container.CreateResponse{ID: "id"})
		case strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(container.InspectResponse{
				Config: created.Config,
				State:  &container.State{Status: container.StateCreated},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(docker.Close)
	ctx := testutil.Context(t, testutil.WaitShort)
	rt, err := dockerruntime.New(ctx, "tcp://"+docker.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	for _, tc := range []struct{ url, want string }{
		{url: "http://127.0.0.1:3000", want: "http://host.docker.internal:3000"},
		{url: "http://LOCALHOST/", want: "http://host.docker.internal/"},
		{url: "http://[::1]:3000/coder", want: "http://host.docker.internal:3000/coder"},
		{url: "https://coder.example.com:8443", want: "https://coder.example.com:8443"},
	} {
		_, err := rt.Create(ctx, sandbox.CreateRequest{ID: "sbx-" + uuid.NewString(), Image: testImage, Env: map[string]string{
			sandbox.EnvAgentURL: tc.url,
			"APP_URL":           "http://127.0.0.1:8080",
		}})
		require.NoError(t, err, tc.url)
		mu.Lock()
		got := created
		mu.Unlock()
		require.Equal(t, []string{"APP_URL=http://127.0.0.1:8080", sandbox.EnvAgentURL + "=" + tc.want}, got.Env, tc.url)
		require.Equal(t, []string{"host.docker.internal:host-gateway"}, got.HostConfig.ExtraHosts, tc.url)
	}
}

// TestHostID checks that the host ID is the daemon ID, and that a daemon
// without an ID fails rather than match every other such daemon.
func TestHostID(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"daemon-a", ""} {
		docker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/_ping"):
				w.Header().Set("Api-Version", "1.47")
				_, _ = w.Write([]byte("OK"))
			case strings.HasSuffix(r.URL.Path, "/info"):
				_ = json.NewEncoder(w).Encode(map[string]string{"ID": id, "Name": "docker-host"})
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(docker.Close)
		ctx := testutil.Context(t, testutil.WaitShort)
		rt, err := dockerruntime.New(ctx, "tcp://"+docker.Listener.Addr().String())
		require.NoError(t, err)
		t.Cleanup(func() { _ = rt.Close() })
		got, err := rt.HostID(ctx)
		if id == "" {
			require.ErrorContains(t, err, "reports no ID")
			continue
		}
		require.NoError(t, err)
		require.Equal(t, id, got)
	}
}

// TestPull checks what Pull asks a daemon that lacks the image for, and that
// it skips the pull when the daemon already holds the image.
func TestPull(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		hasImage   bool
		pullStatus int
		wantPull   bool
	}{
		{name: "Missing", pullStatus: http.StatusOK, wantPull: true},
		{name: "Present", hasImage: true, wantPull: false},
		{name: "PullFails", pullStatus: http.StatusInternalServerError, wantPull: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var pulls int
			docker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.HasSuffix(r.URL.Path, "/_ping"):
					w.Header().Set("Api-Version", "1.54")
					_, _ = w.Write([]byte("OK"))
				case strings.HasSuffix(r.URL.Path, "/json") && tc.hasImage:
					_ = json.NewEncoder(w).Encode(image.InspectResponse{ID: "sha256:image"})
				case strings.HasSuffix(r.URL.Path, "/images/create"):
					pulls++
					if tc.pullStatus != http.StatusOK {
						http.Error(w, "pull failed", tc.pullStatus)
						return
					}
					_, _ = w.Write([]byte(`{"status":"Download complete"}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(docker.Close)
			ctx := testutil.Context(t, testutil.WaitShort)
			rt, err := dockerruntime.New(ctx, "tcp://"+docker.Listener.Addr().String())
			require.NoError(t, err)
			t.Cleanup(func() { _ = rt.Close() })

			err = rt.Pull(ctx, testImage)
			if tc.wantPull && tc.pullStatus != http.StatusOK {
				require.ErrorContains(t, err, "pull failed")
			} else {
				require.NoError(t, err)
			}
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, tc.wantPull, pulls > 0, tc.name)
		})
	}
}
