package forkclitool_test

import (
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

func validBridgedStart() forkclitool.BridgedStart {
	return forkclitool.BridgedStart{
		Version:    forkclitool.BridgedVersion,
		ToolCallID: uuid.New(),
		BindingID:  uuid.New(),
		Process:    workspacesdk.StartProcessRequest{Command: "true", TimeoutMs: 1000},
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
