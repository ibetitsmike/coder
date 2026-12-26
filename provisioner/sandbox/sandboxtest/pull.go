package sandboxtest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"golang.org/x/xerrors"

	"github.com/coder/retry"
)

const pullAttempts = 5

// PullImage pulls image through the Docker daemon at host, or, when host is
// empty, the one that the environment selects. The registry can fail a single
// request, for example with a 502, so a failed pull is tried again.
func PullImage(ctx context.Context, t testing.TB, host, image string) error {
	t.Helper()
	opts := []client.Opt{client.FromEnv, client.WithAPIVersionNegotiation()}
	if host != "" {
		opts = append(opts, client.WithHost(host))
	}
	c, err := client.New(opts...)
	if err != nil {
		return xerrors.Errorf("docker client: %w", err)
	}
	defer c.Close()

	pull := func() error {
		resp, err := c.ImagePull(ctx, image, client.ImagePullOptions{})
		if err != nil {
			return err
		}
		defer resp.Close()
		return resp.Wait(ctx)
	}
	backoff := retry.New(time.Second, 15*time.Second)
	for i := 1; i <= pullAttempts; i++ {
		if !backoff.Wait(ctx) {
			err = errors.Join(ctx.Err(), err)
			break
		}
		if err = pull(); err == nil {
			return nil
		}
		t.Logf("pull image %s, attempt %d of %d: %v", image, i, pullAttempts, err)
	}
	return xerrors.Errorf("pull image %s: %w", image, err)
}
