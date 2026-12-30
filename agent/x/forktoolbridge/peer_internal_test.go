//go:build linux

package forktoolbridge

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"
)

const fakeUID uint32 = 1000

const (
	fakeRoot = 100
	fakePeer = 101
)

// fakeProcs is a synthetic process table.
type fakeProcs map[int]procStat

func (f fakeProcs) stat(pid int) (procStat, error) {
	st, ok := f[pid]
	if !ok {
		return procStat{}, xerrors.New("the process does not exist")
	}
	return st, nil
}

func newFakeVerifier(t *testing.T) (*SessionVerifier, fakeProcs) {
	t.Helper()
	procs := fakeProcs{
		fakeRoot: {session: fakeRoot, start: 10},
		fakePeer: {session: fakeRoot, start: 20},
	}
	v, err := bindSessionVerifier(fakeRoot, fakeUID, procs.stat)
	require.NoError(t, err)
	return v, procs
}

func TestSessionVerifierAdmit(t *testing.T) {
	t.Parallel()

	t.Run("Match", func(t *testing.T) {
		t.Parallel()
		v, _ := newFakeVerifier(t)
		peer, err := v.admit(fakeUID, fakePeer)
		require.NoError(t, err)
		require.NoError(t, peer.Check())
	})

	t.Run("OtherUID", func(t *testing.T) {
		t.Parallel()
		v, _ := newFakeVerifier(t)
		_, err := v.admit(fakeUID+1, fakePeer)
		require.Error(t, err)
	})

	t.Run("NoPID", func(t *testing.T) {
		t.Parallel()
		v, _ := newFakeVerifier(t)
		_, err := v.admit(fakeUID, 0)
		require.Error(t, err)
	})

	t.Run("OtherSession", func(t *testing.T) {
		t.Parallel()
		v, procs := newFakeVerifier(t)
		procs[fakePeer] = procStat{session: fakePeer, start: 20}
		_, err := v.admit(fakeUID, fakePeer)
		require.Error(t, err)
	})

	t.Run("PeerStartChanges", func(t *testing.T) {
		t.Parallel()
		v, procs := newFakeVerifier(t)
		peer, err := v.admit(fakeUID, fakePeer)
		require.NoError(t, err)
		procs[fakePeer] = procStat{session: fakeRoot, start: 21}
		require.Error(t, peer.Check())
	})

	t.Run("RootStartChanges", func(t *testing.T) {
		t.Parallel()
		v, procs := newFakeVerifier(t)
		peer, err := v.admit(fakeUID, fakePeer)
		require.NoError(t, err)
		procs[fakeRoot] = procStat{session: fakeRoot, start: 11}
		require.Error(t, peer.Check())
		_, err = v.admit(fakeUID, fakePeer)
		require.Error(t, err)
	})
}
