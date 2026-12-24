package forkclitool

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"
)

// BridgedVersion is the version of the bridged process stream: the
// websocket that the owning coderd replica opens to the agent with
// workspacesdk.ForkBridgedConn to start one bash process with a tool bridge.
//
// coderd sends one BridgedStart. The agent answers with one BridgedStarted.
// When BridgedStarted.Bridged is true, each later message is one Frame: the
// agent sends the requests of the process's `coder tool` connections, minus
// hello, with IDs it picks from 1, and coderd answers each with a response
// of the same ID. The stream carries no secret and grants nothing by
// itself. The agent ends tool access when the stream closes, and the
// process keeps running.
const BridgedVersion = "coder-tool-bridge/v1"

// BridgeEnv is the variable that locates the local channel of a bridged
// process, as "unix:" and a socket path. It only locates the channel: the
// agent admits a peer by its process session, not by the variable.
const BridgeEnv = "CODER_TOOL_BRIDGE"

const (
	// MaxBridgedStartBytes bounds the BridgedStart message.
	MaxBridgedStartBytes = 1 << 20
	// MaxBridgedFrameBytes bounds Limits.MaxRequestBytes and
	// Limits.MaxResultBytes of a bridged process.
	MaxBridgedFrameBytes = 16 << 20
	// MaxBridgedTTL bounds BridgedStart.TTLMS.
	MaxBridgedTTL = 24 * time.Hour
	// MaxBridgedConcurrentCalls bounds Limits.MaxConcurrentCalls.
	MaxBridgedConcurrentCalls = 64
)

// BridgedStart starts a bridged process. ToolCallID names the bash call: it
// is the agent process ID, and a second start with the same chat and
// ToolCallID returns the process the first one started, without a bridge.
// The chat comes from the chat header of the request. TTLMS is how long the
// bridge may serve from when the agent received the start. A duration, not a
// deadline, keeps the clocks of coderd and the agent apart.
type BridgedStart struct {
	Version      string         `json:"version"`
	ToolCallID   uuid.UUID      `json:"tool_call_id"`
	BindingID    uuid.UUID      `json:"binding_id"`
	Process      ProcessRequest `json:"process"`
	TTLMS        int64          `json:"ttl_ms"`
	Limits       Limits         `json:"limits"`
	Capabilities []Capability   `json:"capabilities"`
}

var bridgedCapabilities = []Capability{CapabilityStdin, CapabilityAttach, CapabilityCancel, CapabilityAsync, CapabilityEvents}

// Validate checks every field of s.
func (s BridgedStart) Validate() error {
	switch {
	case s.Version != BridgedVersion:
		return xerrors.Errorf("start version %q is not %s", s.Version, BridgedVersion)
	case s.ToolCallID == uuid.Nil || s.BindingID == uuid.Nil:
		return xerrors.New("a start needs a tool call ID and a binding ID")
	case s.Process.Command == "":
		return xerrors.New("a start needs a command")
	case s.Process.Background && s.Process.TimeoutMs != 0:
		return xerrors.New("a background process cannot have a timeout")
	case s.Process.TimeoutMs < 0:
		return xerrors.New("the process timeout cannot be negative")
	case CheckShell(s.Process.Shell) != nil:
		return CheckShell(s.Process.Shell)
	case s.TTLMS <= 0 || s.TTLMS > MaxBridgedTTL.Milliseconds():
		return xerrors.Errorf("the TTL must be between 1 ms and %s", MaxBridgedTTL)
	case s.Limits.MaxRequestBytes <= 0 || s.Limits.MaxRequestBytes > MaxBridgedFrameBytes,
		s.Limits.MaxResultBytes <= 0 || s.Limits.MaxResultBytes > MaxBridgedFrameBytes:
		return xerrors.Errorf("frame limits must be between 1 and %d bytes", MaxBridgedFrameBytes)
	case s.Limits.MaxConcurrentCalls <= 0 || s.Limits.MaxConcurrentCalls > MaxBridgedConcurrentCalls:
		return xerrors.Errorf("concurrent calls must be between 1 and %d", MaxBridgedConcurrentCalls)
	case s.Limits.CallTimeoutMS <= 0 || s.Limits.CallTimeoutMS > s.TTLMS:
		return xerrors.New("the call timeout must be positive and within the TTL")
	}
	for i, c := range s.Capabilities {
		if !slices.Contains(bridgedCapabilities, c) || slices.Contains(s.Capabilities[:i], c) {
			return xerrors.Errorf("invalid capability %q", c)
		}
	}
	return nil
}

// ParseBridgedStart strictly decodes and validates one BridgedStart.
func ParseBridgedStart(data []byte) (BridgedStart, error) {
	var s BridgedStart
	if len(data) > MaxBridgedStartBytes {
		return s, xerrors.Errorf("a start exceeds %d bytes", MaxBridgedStartBytes)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&s); err != nil {
		return BridgedStart{}, xerrors.Errorf("decode start: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return BridgedStart{}, xerrors.New("trailing data after start")
	}
	return s, s.Validate()
}

// TTL returns s.TTLMS as a duration.
func (s BridgedStart) TTL() time.Duration {
	return time.Duration(s.TTLMS) * time.Millisecond
}

// BridgedStarted is the agent's answer to BridgedStart. Error is set when
// no process runs for the start, and the other fields are then zero. Bridged
// tells whether the process got CODER_TOOL_BRIDGE and frames may follow.
// Replayed tells that the process came from an earlier start of the same
// tool call: it is never bridged and has no LaunchDigest.
type BridgedStarted struct {
	Version   string `json:"version"`
	ProcessID string `json:"process_id,omitempty"`
	Bridged   bool   `json:"bridged"`
	Replayed  bool   `json:"replayed"`
	// LaunchDigest is the hex LaunchDigest of the start as the agent
	// received it, before the agent added its own environment, with the
	// chat of the request and ToolCallID as the process ID.
	LaunchDigest string `json:"launch_digest,omitempty"`
	Error        *Error `json:"error,omitempty"`
	// Shell is the shell that runs the process, set only when the start
	// set ProcessRequest.Shell, because a server from before #723 refuses
	// an answer with a field it does not know.
	Shell string `json:"shell,omitempty"`
}

// BridgedLaunch returns the Launch of s for chat chatID.
func BridgedLaunch(s BridgedStart, chatID uuid.UUID) Launch {
	return Launch{
		BindingID: s.BindingID,
		ChatID:    chatID,
		ProcessID: s.ToolCallID.String(),
		Request:   s.Process,
	}
}

// HexLaunchDigest returns the hex LaunchDigest of l.
func HexLaunchDigest(l Launch) (string, error) {
	digest, err := LaunchDigest(l)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(digest[:]), nil
}
