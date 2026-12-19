package forkclitool_test

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

type callFixture struct {
	Request     forkclitool.CallRequest `json:"request"`
	Result      forkclitool.CallResult  `json:"result"`
	ErrorResult forkclitool.CallResult  `json:"error_result"`
}

type idsFixture struct {
	Valid []struct {
		ID     string             `json:"id"`
		Parsed forkclitool.ToolID `json:"parsed"`
	} `json:"valid"`
	Invalid   []string  `json:"invalid"`
	RequestID uuid.UUID `json:"request_id"`
}

type cancellationFixture struct {
	Request forkclitool.CancelRequest `json:"request"`
	Result  forkclitool.CancelResult  `json:"result"`
	Events  []forkclitool.Event       `json:"events"`
}

type negotiationFixture struct {
	ServerCapabilities []forkclitool.Capability `json:"server_capabilities"`
	Limits             forkclitool.Limits       `json:"limits"`
	Cases              []struct {
		Name   string                   `json:"name"`
		Hello  forkclitool.Hello        `json:"hello"`
		Result *forkclitool.HelloResult `json:"result,omitempty"`
		Error  *forkclitool.Error       `json:"error,omitempty"`
	} `json:"cases"`
}

// decodeFixture strictly decodes testdata/v1/<name>.json into T and checks
// that T encodes it back unchanged, so no field is unknown or dropped.
func decodeFixture[T any](t *testing.T, name string) T {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "v1", name+".json"))
	require.NoError(t, err)
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var value T
	require.NoError(t, decoder.Decode(&value))
	require.False(t, decoder.More(), "trailing data in %s", name)
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	require.JSONEq(t, string(raw), string(encoded))
	return value
}

func requireToolID(t *testing.T, id string, source forkclitool.Source, name string) {
	t.Helper()
	parsed, err := forkclitool.ParseToolID(id)
	require.NoError(t, err)
	require.Equal(t, source, parsed.Source)
	require.Equal(t, name, parsed.Name)
	require.Equal(t, id, parsed.String())
}

// requireJournal checks events of one or more calls: each key starts at seq
// 1, follows ValidTransition and has exactly one outcome.
func requireJournal(t *testing.T, events []forkclitool.Event) map[uuid.UUID]forkclitool.EventState {
	t.Helper()
	last := make(map[uuid.UUID]forkclitool.EventState)
	seq := make(map[uuid.UUID]int64)
	outcome := make(map[uuid.UUID]forkclitool.EventState)
	for _, event := range events {
		key := event.Key
		require.Equal(t, forkclitool.Version, event.Version)
		require.NotEqual(t, uuid.Nil, key.OrganizationID)
		require.NotEqual(t, uuid.Nil, key.ChatID)
		require.NotZero(t, key.AssistantMessageID)
		require.NotEmpty(t, key.ProviderCallID)
		_, err := forkclitool.ParseToolID(event.ToolID)
		require.NoError(t, err)
		require.Equal(t, seq[key.RequestID]+1, event.Seq, "seq of %s", key.RequestID)
		require.True(t, forkclitool.ValidTransition(last[key.RequestID], event.State), "%s after %q", event.State, last[key.RequestID])
		require.Equal(t, event.State == forkclitool.EventDelivery, event.Attempt > 0)
		require.Equal(t, event.State == forkclitool.EventAssociated, event.Association != nil)
		if event.State.Terminal() {
			outcome[key.RequestID] = event.State
		}
		seq[key.RequestID], last[key.RequestID] = event.Seq, event.State
	}
	for requestID := range last {
		require.Contains(t, outcome, requestID)
	}
	return outcome
}

func TestFixtures(t *testing.T) {
	t.Parallel()

	t.Run("Whoami", func(t *testing.T) {
		t.Parallel()
		whoami := decodeFixture[forkclitool.Whoami](t, "whoami")
		require.Equal(t, forkclitool.Version, whoami.Version)
		grant := whoami.Grant
		for _, id := range []uuid.UUID{grant.ActorID, grant.OrganizationID, grant.ChatID, grant.AgentID, grant.WorkspaceID} {
			require.NotEqual(t, uuid.Nil, id)
		}
		require.NotEmpty(t, grant.ProcessID)
		require.NotEmpty(t, grant.PolicyDigest)
		require.NotEmpty(t, grant.ParentCallID)
		require.False(t, grant.ExpiresAt.IsZero())
		// whoami shows correlation IDs, never a credential.
		var fields map[string]any
		encoded, err := json.Marshal(whoami)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(encoded, &fields))
		grantFields, ok := fields["grant"].(map[string]any)
		require.True(t, ok)
		for _, name := range slices.Concat(slices.Collect(maps.Keys(fields)), slices.Collect(maps.Keys(grantFields))) {
			for _, secret := range []string{"token", "secret", "key", "password", "credential"} {
				require.NotContains(t, name, secret)
			}
		}
	})

	t.Run("List", func(t *testing.T) {
		t.Parallel()
		list := decodeFixture[forkclitool.ListResult](t, "list")
		require.Equal(t, forkclitool.Version, list.Version)
		require.True(t, slices.IsSortedFunc(list.Tools, func(a, b forkclitool.ToolSummary) int {
			return strings.Compare(a.Name, b.Name)
		}))
		for _, tool := range list.Tools {
			requireToolID(t, tool.ID, tool.Source, tool.Name)
			require.True(t, tool.Disposition.Listed(), tool.Name)
		}
	})

	t.Run("Describe", func(t *testing.T) {
		t.Parallel()
		describe := decodeFixture[forkclitool.DescribeResult](t, "describe")
		require.Equal(t, forkclitool.Version, describe.Version)
		requireToolID(t, describe.Tool.ID, describe.Tool.Source, describe.Tool.Name)
		var schema map[string]any
		require.NoError(t, json.Unmarshal(describe.InputSchema, &schema))
		require.Equal(t, "object", schema["type"])
	})

	t.Run("Call", func(t *testing.T) {
		t.Parallel()
		call := decodeFixture[callFixture](t, "call")
		require.Equal(t, forkclitool.Version, call.Request.Version)
		require.Equal(t, call.Request.RequestID, call.Result.RequestID)
		require.Equal(t, call.Request.ToolID, call.Result.ToolID)
		requireToolID(t, call.Request.ToolID, forkclitool.SourceBuiltin, "attach_file")
		require.Equal(t, forkclitool.CallCompleted, call.Result.Status)
		require.Nil(t, call.Result.Error)
		require.Equal(t, forkclitool.CallError, call.ErrorResult.Status)
		require.Equal(t, forkclitool.NewError(forkclitool.ErrorInvalidInput, "path is required"), call.ErrorResult.Error)
	})

	t.Run("Errors", func(t *testing.T) {
		t.Parallel()
		errs := decodeFixture[[]forkclitool.Error](t, "errors")
		var codes []forkclitool.ErrorCode
		for _, want := range errs {
			require.Equal(t, forkclitool.NewError(want.Code, want.Message), &want)
			codes = append(codes, want.Code)
		}
		require.Equal(t, []forkclitool.ErrorCode{
			forkclitool.ErrorUsage, forkclitool.ErrorUnknownTool, forkclitool.ErrorInvalidInput,
			forkclitool.ErrorTooLarge, forkclitool.ErrorStandalone, forkclitool.ErrorToolFailed,
			forkclitool.ErrorDenied, forkclitool.ErrorUnavailable, forkclitool.ErrorCanceled,
			forkclitool.ErrorTimeout, forkclitool.ErrorUncertain, forkclitool.ErrorGrantExpired,
			forkclitool.ErrorVersionMismatch, forkclitool.ErrorBusy, forkclitool.ErrorInternal,
		}, codes)
		require.False(t, forkclitool.ErrorUncertain.Retryable(), "an uncertain call must never be replayed")
	})

	t.Run("Events", func(t *testing.T) {
		t.Parallel()
		events := decodeFixture[[]forkclitool.Event](t, "events")
		require.Equal(t, map[uuid.UUID]forkclitool.EventState{
			uuid.MustParse("77777777-7777-4777-8777-777777777777"): forkclitool.EventCompleted,
			uuid.MustParse("77777777-7777-4777-8777-777777777779"): forkclitool.EventDenied,
			uuid.MustParse("77777777-7777-4777-8777-77777777777a"): forkclitool.EventUncertain,
		}, requireJournal(t, events))
	})

	t.Run("IDs", func(t *testing.T) {
		t.Parallel()
		ids := decodeFixture[idsFixture](t, "ids")
		var sources []forkclitool.Source
		for _, tc := range ids.Valid {
			parsed, err := forkclitool.ParseToolID(tc.ID)
			require.NoError(t, err, tc.ID)
			require.Equal(t, tc.Parsed, parsed)
			require.Equal(t, tc.ID, parsed.String())
			sources = append(sources, parsed.Source)
		}
		require.Equal(t, forkclitool.Sources, sources)
		for _, id := range ids.Invalid {
			_, err := forkclitool.ParseToolID(id)
			require.Error(t, err, id)
		}
		require.Equal(t, uuid.Version(4), ids.RequestID.Version())
	})

	t.Run("Cancellation", func(t *testing.T) {
		t.Parallel()
		cancel := decodeFixture[cancellationFixture](t, "cancellation")
		require.Equal(t, cancel.Request.RequestID, cancel.Result.RequestID)
		require.Equal(t, forkclitool.CallCanceled, cancel.Result.Status)
		require.Equal(t, map[uuid.UUID]forkclitool.EventState{
			cancel.Request.RequestID: forkclitool.EventCanceled,
		}, requireJournal(t, cancel.Events))
	})

	t.Run("Negotiation", func(t *testing.T) {
		t.Parallel()
		negotiation := decodeFixture[negotiationFixture](t, "negotiation")
		require.Len(t, negotiation.Cases, 3)
		for _, tc := range negotiation.Cases {
			result, err := forkclitool.Negotiate(tc.Hello, negotiation.ServerCapabilities, negotiation.Limits)
			require.Equal(t, tc.Error, err, tc.Name)
			if tc.Result != nil {
				require.Equal(t, *tc.Result, result, tc.Name)
			}
		}
	})
}

func TestValidTransition(t *testing.T) {
	t.Parallel()

	const none forkclitool.EventState = ""
	for _, tc := range []struct {
		prev, next forkclitool.EventState
		ok         bool
	}{
		{none, forkclitool.EventStarted, true},
		{none, forkclitool.EventDenied, true},
		{none, forkclitool.EventCompleted, false},
		{none, forkclitool.EventDelivery, false},
		{forkclitool.EventStarted, forkclitool.EventStarted, false},
		{forkclitool.EventStarted, forkclitool.EventDelivery, false},
		{forkclitool.EventStarted, forkclitool.EventAssociated, true},
		{forkclitool.EventAssociated, forkclitool.EventUncertain, true},
		{forkclitool.EventCompleted, forkclitool.EventCanceled, false},
		{forkclitool.EventCompleted, forkclitool.EventDelivery, true},
		{forkclitool.EventDelivery, forkclitool.EventDelivery, true},
		{forkclitool.EventDelivery, forkclitool.EventCompleted, false},
	} {
		require.Equal(t, tc.ok, forkclitool.ValidTransition(tc.prev, tc.next), "%q after %q", tc.next, tc.prev)
	}
}
