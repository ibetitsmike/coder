// Package dockerruntime is fork code: a sandbox.Runtime on the Docker Engine
// API. The sandbox engine names each container after its workspace, so the
// runtime addresses containers by that name.
package dockerruntime

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/provisioner/sandbox"
)

// LabelSandbox marks the containers this runtime creates. The runtime acts
// only on containers that carry it.
const LabelSandbox = "com.coder.sandbox"

// ErrNotOwned reports a container or volume of the name that this runtime
// did not create.
var ErrNotOwned = xerrors.New("not created by the sandbox runtime")

// hostGateway is the name of the Docker host in a sandbox container. The
// runtime maps it to the host gateway, as the Docker template does.
const hostGateway = "host.docker.internal"

// volumeLock prefixes the lock key of a volume, so it never shares a lock
// with a container ID.
const volumeLock = "volume/"

// ContainerURL rewrites a loopback host in raw to the host gateway name, and
// keeps the port and path. Loopback in a container is the container itself,
// so an agent could not reach a coderd whose access URL names localhost or
// 127.0.0.1.
func ContainerURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	host, port := u.Hostname(), u.Port()
	ip, err := netip.ParseAddr(host)
	if !strings.EqualFold(host, "localhost") && (err != nil || !ip.IsLoopback()) {
		return raw
	}
	u.Host = hostGateway
	if port != "" {
		u.Host = net.JoinHostPort(hostGateway, port)
	}
	return u.String()
}

// Runtime drives sandbox containers through a Docker daemon. It serializes
// the calls on one container, so a call from a reaped job cannot interleave
// with a call from a newer build of the same workspace.
type Runtime struct {
	client *client.Client
	locks  locks
}

var _ sandbox.Runtime = (*Runtime)(nil)

// New connects to the Docker daemon at host, or, when host is empty, the one
// that the DOCKER_HOST environment selects or the local socket, and checks
// that it answers.
func New(ctx context.Context, host string) (*Runtime, error) {
	opts := []client.Opt{client.FromEnv, client.WithAPIVersionNegotiation()}
	if host != "" {
		opts = append(opts, client.WithHost(host))
	}
	c, err := client.New(opts...)
	if err != nil {
		return nil, xerrors.Errorf("docker client: %w", err)
	}
	if _, err := c.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true}); err != nil {
		_ = c.Close()
		return nil, xerrors.Errorf("ping docker: %w", err)
	}
	return &Runtime{client: c, locks: locks{held: map[string]*lock{}}}, nil
}

// Close releases the client's connections.
func (r *Runtime) Close() error {
	return r.client.Close()
}

// Create makes the missing volumes and the container, and pulls its image
// when the daemon lacks it. It rewrites a loopback host in
// sandbox.EnvAgentURL to hostGateway.
func (r *Runtime) Create(ctx context.Context, req sandbox.CreateRequest) (sandbox.Container, error) {
	unlock, err := r.locks.acquire(ctx, req.ID)
	if err != nil {
		return sandbox.Container{}, err
	}
	defer unlock()

	// The volume locks keep RemoveVolume from deleting a volume between its
	// create and the container create, where the daemon would make an
	// unlabeled empty one instead.
	names := make([]string, 0, len(req.Volumes))
	for _, v := range req.Volumes {
		names = append(names, volumeLock+v.Name)
	}
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		unlockVolume, err := r.locks.acquire(ctx, name)
		if err != nil {
			return sandbox.Container{}, err
		}
		defer unlockVolume() //nolint:revive // Each lock is held until Create returns.
	}
	mounts := make([]mount.Mount, 0, len(req.Volumes))
	for _, v := range req.Volumes {
		// The daemon returns an existing volume of the name as it is.
		res, err := r.client.VolumeCreate(ctx, client.VolumeCreateOptions{
			Name:   v.Name,
			Labels: map[string]string{LabelSandbox: "true"},
		})
		if err != nil {
			return sandbox.Container{}, xerrors.Errorf("create volume %s: %w", v.Name, err)
		}
		if res.Volume.Labels[LabelSandbox] != "true" {
			return sandbox.Container{}, xerrors.Errorf("%w: volume %s", ErrNotOwned, v.Name)
		}
		mounts = append(mounts, mount.Mount{Type: mount.TypeVolume, Source: v.Name, Target: v.Path})
	}
	env := make([]string, 0, len(req.Env))
	for k, v := range req.Env {
		if k == sandbox.EnvAgentURL {
			v = ContainerURL(v)
		}
		env = append(env, k+"="+v)
	}
	slices.Sort(env)
	opts := client.ContainerCreateOptions{
		Name: req.ID,
		Config: &container.Config{
			Image:      req.Image,
			Entrypoint: req.Entrypoint,
			Env:        env,
			Labels:     map[string]string{LabelSandbox: "true"},
		},
		HostConfig: &container.HostConfig{
			ExtraHosts: []string{hostGateway + ":host-gateway"},
			Mounts:     mounts,
			Resources: container.Resources{
				NanoCPUs: req.CPUMillis * 1_000_000,
				Memory:   req.MemoryMiB << 20,
			},
		},
	}
	_, err = r.client.ContainerCreate(ctx, opts)
	if cerrdefs.IsNotFound(err) {
		// The daemon does not have the image.
		if err := r.pullImage(ctx, req.Image); err != nil {
			return sandbox.Container{}, xerrors.Errorf("pull image %q: %w", req.Image, err)
		}
		_, err = r.client.ContainerCreate(ctx, opts)
	}
	if cerrdefs.IsConflict(err) {
		if _, err := r.inspect(ctx, req.ID); err != nil {
			return sandbox.Container{}, err
		}
		return sandbox.Container{}, xerrors.Errorf("%w: %s", sandbox.ErrExists, req.ID)
	}
	if err != nil {
		return sandbox.Container{}, xerrors.Errorf("create container %s: %w", req.ID, err)
	}
	return r.inspect(ctx, req.ID)
}

// pullImage pulls an image through the daemon and waits for it to finish.
func (r *Runtime) pullImage(ctx context.Context, image string) error {
	resp, err := r.client.ImagePull(ctx, image, client.ImagePullOptions{})
	if err != nil {
		return err
	}
	defer resp.Close()
	return resp.Wait(ctx)
}

// Pull makes the daemon hold image, so a build that creates a container of
// it does not pull inside the caller's wait. It is a no-op when the daemon
// already has the image.
func (r *Runtime) Pull(ctx context.Context, image string) error {
	_, err := r.client.ImageInspect(ctx, image)
	if cerrdefs.IsNotFound(err) {
		return r.pullImage(ctx, image)
	}
	return err
}

// Start runs the container. The daemon accepts a start of a running
// container without restarting it.
func (r *Runtime) Start(ctx context.Context, containerID string) error {
	unlock, err := r.locks.acquire(ctx, containerID)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := r.inspect(ctx, containerID); err != nil {
		return err
	}
	_, err = r.client.ContainerStart(ctx, containerID, client.ContainerStartOptions{})
	return mapError("start", containerID, err)
}

// Stop stops the container, and kills it after timeout. The daemon accepts
// a stop of a container that is not running.
func (r *Runtime) Stop(ctx context.Context, containerID string, timeout time.Duration) error {
	unlock, err := r.locks.acquire(ctx, containerID)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := r.inspect(ctx, containerID); err != nil {
		return err
	}
	seconds := int(timeout / time.Second)
	_, err = r.client.ContainerStop(ctx, containerID, client.ContainerStopOptions{Timeout: &seconds})
	return mapError("stop", containerID, err)
}

// Remove deletes the container, running or not, with its anonymous volumes.
// It keeps the named volumes.
func (r *Runtime) Remove(ctx context.Context, containerID string) error {
	unlock, err := r.locks.acquire(ctx, containerID)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := r.inspect(ctx, containerID); err != nil {
		return err
	}
	_, err = r.client.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	return mapError("remove", containerID, err)
}

// Status reads the container.
func (r *Runtime) Status(ctx context.Context, containerID string) (sandbox.Container, error) {
	unlock, err := r.locks.acquire(ctx, containerID)
	if err != nil {
		return sandbox.Container{}, err
	}
	defer unlock()
	return r.inspect(ctx, containerID)
}

// Volumes lists the volumes that carry LabelSandbox and whose names start
// with prefix. The daemon's name filter matches a substring, so the prefix
// is checked here.
func (r *Runtime) Volumes(ctx context.Context, prefix string) ([]string, error) {
	res, err := r.client.VolumeList(ctx, client.VolumeListOptions{
		Filters: make(client.Filters).Add("label", LabelSandbox+"=true").Add("name", prefix),
	})
	if err != nil {
		return nil, xerrors.Errorf("list volumes: %w", err)
	}
	var names []string
	for _, v := range res.Items {
		if strings.HasPrefix(v.Name, prefix) && v.Labels[LabelSandbox] == "true" {
			names = append(names, v.Name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// RemoveVolume deletes a volume that carries LabelSandbox. The daemon
// refuses to remove a volume that a container mounts.
func (r *Runtime) RemoveVolume(ctx context.Context, name string) error {
	unlock, err := r.locks.acquire(ctx, volumeLock+name)
	if err != nil {
		return err
	}
	defer unlock()
	res, err := r.client.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return xerrors.Errorf("%w: volume %s", sandbox.ErrNotFound, name)
	}
	if err != nil {
		return xerrors.Errorf("inspect volume %s: %w", name, err)
	}
	if res.Volume.Labels[LabelSandbox] != "true" {
		return xerrors.Errorf("%w: volume %s", ErrNotOwned, name)
	}
	_, err = r.client.VolumeRemove(ctx, name, client.VolumeRemoveOptions{})
	if cerrdefs.IsNotFound(err) {
		return xerrors.Errorf("%w: volume %s", sandbox.ErrNotFound, name)
	}
	if err != nil {
		return xerrors.Errorf("remove volume %s: %w", name, err)
	}
	return nil
}

// HostID returns the ID of the Docker daemon. Replicas that share one
// daemon see the same ID, and replicas on their own local sockets do not.
func (r *Runtime) HostID(ctx context.Context) (string, error) {
	res, err := r.client.Info(ctx, client.InfoOptions{})
	if err != nil {
		return "", xerrors.Errorf("docker info: %w", err)
	}
	if res.Info.ID == "" {
		return "", xerrors.New("the docker daemon reports no ID")
	}
	return res.Info.ID, nil
}

// inspect reads the container and fails with ErrNotOwned when it lacks
// LabelSandbox.
func (r *Runtime) inspect(ctx context.Context, containerID string) (sandbox.Container, error) {
	res, err := r.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return sandbox.Container{}, mapError("inspect", containerID, err)
	}
	in := res.Container
	if in.Config == nil || in.Config.Labels[LabelSandbox] != "true" {
		return sandbox.Container{}, xerrors.Errorf("%w: %s", ErrNotOwned, containerID)
	}
	c := sandbox.Container{
		ID:        containerID,
		State:     sandbox.ContainerStateStopped,
		CreatedAt: parseTime(in.Created),
	}
	c.Image = in.Config.Image
	if in.State != nil {
		switch in.State.Status {
		case container.StateCreated:
			c.State = sandbox.ContainerStateCreated
		case container.StateRunning, container.StatePaused, container.StateRestarting:
			c.State = sandbox.ContainerStateRunning
		}
		c.StartedAt = parseTime(in.State.StartedAt)
		c.StoppedAt = parseTime(in.State.FinishedAt)
	}
	return c, nil
}

// mapError reports a container the daemon does not know as
// sandbox.ErrNotFound.
func mapError(op, containerID string, err error) error {
	switch {
	case err == nil:
		return nil
	case cerrdefs.IsNotFound(err):
		return xerrors.Errorf("%w: %s", sandbox.ErrNotFound, containerID)
	default:
		return xerrors.Errorf("%s container %s: %w", op, containerID, err)
	}
}

// parseTime reads a daemon timestamp. The daemon reports a time that has not
// happened as the zero time, and an unreadable one is treated the same.
func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.IsZero() {
		return time.Time{}
	}
	return t
}
