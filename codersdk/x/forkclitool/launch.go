package forkclitool

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"slices"

	"github.com/google/uuid"
	"golang.org/x/xerrors"
)

// ProcessRequest is the process a bridged start runs. It has the fields and
// JSON of workspacesdk.StartProcessRequest and converts to it. It is its own
// type because workspacesdk imports codersdk, which imports this package.
type ProcessRequest struct {
	Command    string            `json:"command"`
	WorkDir    string            `json:"workdir,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Background bool              `json:"background,omitempty"`
	TimeoutMs  int64             `json:"timeout_ms,omitempty"`
	// Shell is empty or ShellBash. An agent from before #723 refuses a
	// bridged start that sets it, so a start without it must keep the JSON
	// it had before.
	Shell string `json:"shell,omitempty"`
}

// Shells of ProcessRequest.Shell and of the answers that report the shell.
const (
	ShellBash = "bash"
	// ShellSh is the shell of a start that named no shell, and the one an
	// agent without bash runs a ShellBash start under.
	ShellSh = "sh"
)

// CheckShell checks the Shell of a ProcessRequest.
func CheckShell(shell string) error {
	if shell != "" && shell != ShellBash {
		return xerrors.Errorf("unsupported shell %q", shell)
	}
	return nil
}

// Launch is everything that decides what a bridged process runs, as the
// broker asked for it.
type Launch struct {
	BindingID uuid.UUID
	ChatID    uuid.UUID
	// ProcessID is the agent process ID, the provider call ID of the bash
	// call.
	ProcessID string
	Request   ProcessRequest
}

const launchDomain = "coder-tool-bridge/launch/v1"

// LaunchDigest is the canonical SHA-256 of a launch. Every field, including
// each env value, is length-prefixed, and env entries are sorted by name, so
// two launches share a digest only if they are equal.
func LaunchDigest(l Launch) ([sha256.Size]byte, error) {
	if l.BindingID == uuid.Nil || l.ChatID == uuid.Nil || l.ProcessID == "" {
		return [sha256.Size]byte{}, xerrors.New("a launch needs a binding, a chat and a process ID")
	}
	h := sha256.New()
	writeField(h, []byte(launchDomain))
	writeField(h, l.BindingID[:])
	writeField(h, l.ChatID[:])
	writeField(h, []byte(l.ProcessID))
	writeField(h, []byte(l.Request.Command))
	writeField(h, []byte(l.Request.WorkDir))
	names := make([]string, 0, len(l.Request.Env))
	for name := range l.Request.Env {
		names = append(names, name)
	}
	slices.Sort(names)
	writeUint(h, uint64(len(names)))
	for _, name := range names {
		writeField(h, []byte(name))
		writeField(h, []byte(l.Request.Env[name]))
	}
	background := uint64(0)
	if l.Request.Background {
		background = 1
	}
	writeUint(h, background)
	writeUint(h, uint64(l.Request.TimeoutMs)) //nolint:gosec // G115: the bits are hashed, not interpreted.
	// The shell came after the first digests, so a launch without one
	// keeps the digest it had.
	if l.Request.Shell != "" {
		writeField(h, []byte(l.Request.Shell))
	}
	var digest [sha256.Size]byte
	h.Sum(digest[:0])
	return digest, nil
}

func writeField(h hash.Hash, b []byte) {
	writeUint(h, uint64(len(b)))
	_, _ = h.Write(b)
}

func writeUint(h hash.Hash, v uint64) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	_, _ = h.Write(buf[:])
}
