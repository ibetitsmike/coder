package forkclitool_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

func validBridgedStart() forkclitool.BridgedStart {
	return forkclitool.BridgedStart{
		Version:    forkclitool.BridgedVersion,
		ToolCallID: uuid.New(),
		BindingID:  uuid.New(),
		Process:    forkclitool.ProcessRequest{Command: "true", TimeoutMs: 1000},
		TTLMS:      60_000,
		Limits: forkclitool.Limits{
			MaxRequestBytes:    1 << 16,
			MaxResultBytes:     1 << 20,
			MaxConcurrentCalls: 4,
			CallTimeoutMS:      30_000,
		},
		Capabilities: []forkclitool.Capability{forkclitool.CapabilityCancel, forkclitool.CapabilityAsync},
	}
}

func TestBridgedStartValidate(t *testing.T) {
	t.Parallel()

	require.NoError(t, validBridgedStart().Validate())
	require.Equal(t, time.Minute, validBridgedStart().TTL())

	tests := map[string]func(*forkclitool.BridgedStart){
		"Version":           func(s *forkclitool.BridgedStart) { s.Version = forkclitool.Version },
		"NoToolCall":        func(s *forkclitool.BridgedStart) { s.ToolCallID = uuid.Nil },
		"NoBinding":         func(s *forkclitool.BridgedStart) { s.BindingID = uuid.Nil },
		"NoCommand":         func(s *forkclitool.BridgedStart) { s.Process.Command = "" },
		"BackgroundTimeout": func(s *forkclitool.BridgedStart) { s.Process.Background = true },
		"NegativeTimeout":   func(s *forkclitool.BridgedStart) { s.Process.TimeoutMs = -1 },
		"NoTTL":             func(s *forkclitool.BridgedStart) { s.TTLMS = 0 },
		"LongTTL":           func(s *forkclitool.BridgedStart) { s.TTLMS = forkclitool.MaxBridgedTTL.Milliseconds() + 1 },
		"NoRequestBytes":    func(s *forkclitool.BridgedStart) { s.Limits.MaxRequestBytes = 0 },
		"BigResult":         func(s *forkclitool.BridgedStart) { s.Limits.MaxResultBytes = forkclitool.MaxBridgedFrameBytes + 1 },
		"NoCalls":           func(s *forkclitool.BridgedStart) { s.Limits.MaxConcurrentCalls = 0 },
		"ManyCalls": func(s *forkclitool.BridgedStart) {
			s.Limits.MaxConcurrentCalls = forkclitool.MaxBridgedConcurrentCalls + 1
		},
		"NoCallTimeout":   func(s *forkclitool.BridgedStart) { s.Limits.CallTimeoutMS = 0 },
		"CallOutlivesTTL": func(s *forkclitool.BridgedStart) { s.Limits.CallTimeoutMS = s.TTLMS + 1 },
		"UnknownCapability": func(s *forkclitool.BridgedStart) {
			s.Capabilities = append(s.Capabilities, "exec")
		},
		"RepeatedCapability": func(s *forkclitool.BridgedStart) {
			s.Capabilities = append(s.Capabilities, forkclitool.CapabilityCancel)
		},
		"UnknownShell": func(s *forkclitool.BridgedStart) { s.Process.Shell = "zsh" },
		"ShShell":      func(s *forkclitool.BridgedStart) { s.Process.Shell = forkclitool.ShellSh },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := validBridgedStart()
			mutate(&s)
			require.Error(t, s.Validate())
		})
	}
}

func TestParseBridgedStart(t *testing.T) {
	t.Parallel()

	want := validBridgedStart()
	data, err := json.Marshal(want)
	require.NoError(t, err)
	got, err := forkclitool.ParseBridgedStart(data)
	require.NoError(t, err)
	require.Equal(t, want, got)

	var fields map[string]any
	require.NoError(t, json.Unmarshal(data, &fields))
	fields["expires_at"] = "2030-01-01T00:00:00Z"
	unknown, err := json.Marshal(fields)
	require.NoError(t, err)

	for name, data := range map[string][]byte{
		"UnknownField": unknown,
		"TrailingData": append(append([]byte{}, data...), []byte(" {}")...),
		"Invalid":      []byte(`{"version":"` + forkclitool.BridgedVersion + `"}`),
		"TooLarge":     make([]byte, forkclitool.MaxBridgedStartBytes+1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := forkclitool.ParseBridgedStart(data)
			require.Error(t, err)
		})
	}
}

// oldBridgedStart and oldProcessRequest are the start as an agent from
// before #723 decodes it.
type oldBridgedStart struct {
	Version      string                   `json:"version"`
	ToolCallID   uuid.UUID                `json:"tool_call_id"`
	BindingID    uuid.UUID                `json:"binding_id"`
	Process      oldProcessRequest        `json:"process"`
	TTLMS        int64                    `json:"ttl_ms"`
	Limits       forkclitool.Limits       `json:"limits"`
	Capabilities []forkclitool.Capability `json:"capabilities"`
}

type oldProcessRequest struct {
	Command    string            `json:"command"`
	WorkDir    string            `json:"workdir,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Background bool              `json:"background,omitempty"`
	TimeoutMs  int64             `json:"timeout_ms,omitempty"`
}

func parseOldBridgedStart(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var s oldBridgedStart
	return decoder.Decode(&s)
}

// A start without a shell keeps its JSON byte for byte, so an agent from
// before #723 still accepts it, and refuses one with a shell.
func TestBridgedStartWithoutShellIsUnchanged(t *testing.T) {
	t.Parallel()

	s := validBridgedStart()
	s.ToolCallID = uuid.MustParse("3c1d2e4f-5a6b-4c7d-8e9f-0a1b2c3d4e5f")
	s.BindingID = uuid.MustParse("6a1f0c3e-6c7d-4b8e-9d1a-2f3b4c5d6e7f")
	s.Process.WorkDir = "/home/coder"
	s.Process.Env = map[string]string{"A": "1"}
	data, err := json.Marshal(s)
	require.NoError(t, err)
	require.Equal(t, `{"version":"coder-tool-bridge/v1",`+
		`"tool_call_id":"3c1d2e4f-5a6b-4c7d-8e9f-0a1b2c3d4e5f",`+
		`"binding_id":"6a1f0c3e-6c7d-4b8e-9d1a-2f3b4c5d6e7f",`+
		`"process":{"command":"true","workdir":"/home/coder","env":{"A":"1"},"timeout_ms":1000},`+
		`"ttl_ms":60000,`+
		`"limits":{"max_request_bytes":65536,"max_result_bytes":1048576,"max_concurrent_calls":4,"call_timeout_ms":30000},`+
		`"capabilities":["cancel","async"]}`, string(data))
	require.NoError(t, parseOldBridgedStart(data))

	s.Process.Shell = forkclitool.ShellBash
	data, err = json.Marshal(s)
	require.NoError(t, err)
	require.Error(t, parseOldBridgedStart(data))
	got, err := forkclitool.ParseBridgedStart(data)
	require.NoError(t, err)
	require.Equal(t, s, got)
}

func TestBridgedLaunchDigest(t *testing.T) {
	t.Parallel()

	s := validBridgedStart()
	chatID := uuid.New()
	launch := forkclitool.BridgedLaunch(s, chatID)
	require.Equal(t, forkclitool.Launch{BindingID: s.BindingID, ChatID: chatID, ProcessID: s.ToolCallID.String(), Request: s.Process}, launch)

	digest, err := forkclitool.HexLaunchDigest(launch)
	require.NoError(t, err)
	raw, err := forkclitool.LaunchDigest(launch)
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(raw[:]), digest)

	other, err := forkclitool.HexLaunchDigest(forkclitool.BridgedLaunch(s, uuid.New()))
	require.NoError(t, err)
	require.NotEqual(t, digest, other)
}
