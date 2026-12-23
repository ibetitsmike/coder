package forkclitool_test

import (
	"bytes"
	"encoding/json"
	"io"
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

type framesFixture struct {
	Session     []forkclitool.Frame `json:"session"`
	BeforeHello []forkclitool.Frame `json:"before_hello"`
	Unreadable  forkclitool.Frame   `json:"unreadable"`
	Invalid     []string            `json:"invalid"`
}

// decodeFixture strictly decodes testdata/v1/<name>.json into T and checks
// that T encodes it back unchanged, so no field is unknown or dropped.
func decodeFixture[T any](t *testing.T, name string) T {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "v1", name+".json"))
	require.NoError(t, err)
	return requireStrict[T](t, raw)
}

// requireStrict decodes raw into T, rejecting unknown fields and trailing
// data, and checks that T encodes it back unchanged.
func requireStrict[T any](t *testing.T, raw []byte) T {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var value T
	require.NoError(t, decoder.Decode(&value))
	_, err := decoder.Token()
	require.ErrorIs(t, err, io.EOF, "trailing data")
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	require.JSONEq(t, string(raw), string(encoded))
	return value
}

// requireFrameBody checks that the params or result of a frame decode
// strictly into the type the method names, and carry the version.
func requireFrameBody(t *testing.T, method forkclitool.Method, raw json.RawMessage, result bool) {
	t.Helper()
	switch {
	case method == forkclitool.MethodHello && !result:
		require.Contains(t, requireStrict[forkclitool.Hello](t, raw).Versions, forkclitool.Version)
		return
	case method == forkclitool.MethodHello:
		requireStrict[forkclitool.HelloResult](t, raw)
	case method == forkclitool.MethodWhoami && !result:
		requireStrict[forkclitool.WhoamiRequest](t, raw)
	case method == forkclitool.MethodWhoami:
		requireStrict[forkclitool.Whoami](t, raw)
	case method == forkclitool.MethodList && !result:
		requireStrict[forkclitool.ListRequest](t, raw)
	case method == forkclitool.MethodList:
		requireStrict[forkclitool.ListResult](t, raw)
	case method == forkclitool.MethodDescribe && !result:
		require.NotEmpty(t, requireStrict[forkclitool.DescribeRequest](t, raw).Name)
	case method == forkclitool.MethodDescribe:
		requireStrict[forkclitool.DescribeResult](t, raw)
	case method == forkclitool.MethodCall && !result:
		requireStrict[forkclitool.CallRequest](t, raw)
	case method == forkclitool.MethodCall:
		requireStrict[forkclitool.CallResult](t, raw)
	case method == forkclitool.MethodCancel && !result:
		requireStrict[forkclitool.CancelRequest](t, raw)
	case method == forkclitool.MethodCancel:
		requireStrict[forkclitool.CancelResult](t, raw)
	default:
		t.Fatalf("no types for method %q", method)
	}
	var versioned struct {
		Version string `json:"version"`
	}
	require.NoError(t, json.Unmarshal(raw, &versioned))
	require.Equal(t, forkclitool.Version, versioned.Version, method)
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

	t.Run("DescribeMCP", func(t *testing.T) {
		t.Parallel()
		// decodeFixture proves the full MCP schema survives the round trip.
		describe := decodeFixture[forkclitool.DescribeResult](t, "describe_mcp")
		requireToolID(t, describe.Tool.ID, forkclitool.SourceMCP, "docs__search")
		for _, keyword := range []string{`"$defs"`, `"$ref"`, `"anyOf"`, `"pattern"`, `"additionalProperties"`, `"minLength"`} {
			require.Contains(t, string(describe.InputSchema), keyword)
		}
	})

	t.Run("Frames", func(t *testing.T) {
		t.Parallel()
		frames := decodeFixture[framesFixture](t, "frames")
		session := frames.Session
		require.Equal(t, forkclitool.MethodHello, session[0].Method)
		require.False(t, session[1].Request())
		require.Equal(t, session[0].ID, session[1].ID)

		var (
			lastID     uint64
			limits     forkclitool.Limits
			outOfOrder bool
			pending    = make(map[uint64]forkclitool.Method)
			seen       = make(map[forkclitool.Method]bool)
		)
		for _, frame := range session {
			line, err := forkclitool.MarshalFrame(frame)
			require.NoError(t, err)
			require.Equal(t, 1, bytes.Count(line, []byte("\n")), string(line))
			require.True(t, bytes.HasSuffix(line, []byte("\n")))
			decoded, err := forkclitool.UnmarshalFrame(line)
			require.NoError(t, err)
			again, err := json.Marshal(decoded)
			require.NoError(t, err)
			require.JSONEq(t, string(line), string(again))

			if frame.Request() {
				require.Greater(t, frame.ID, lastID)
				lastID = frame.ID
				pending[frame.ID] = frame.Method
				seen[frame.Method] = true
				requireFrameBody(t, frame.Method, frame.Params, false)
				calls := 0
				for _, method := range pending {
					if method == forkclitool.MethodCall {
						calls++
					}
				}
				if limits.MaxConcurrentCalls > 0 {
					require.LessOrEqual(t, calls, limits.MaxConcurrentCalls)
				}
				continue
			}
			method, ok := pending[frame.ID]
			require.True(t, ok, "response %d has no request", frame.ID)
			if frame.ID != slices.Min(slices.Collect(maps.Keys(pending))) {
				outOfOrder = true
			}
			delete(pending, frame.ID)
			if frame.Error != nil {
				require.Equal(t, forkclitool.NewError(frame.Error.Code, frame.Error.Message), frame.Error)
				continue
			}
			requireFrameBody(t, method, frame.Result, true)
			if method == forkclitool.MethodHello {
				limits = requireStrict[forkclitool.HelloResult](t, frame.Result).Limits
			}
		}
		require.Empty(t, pending)
		require.True(t, outOfOrder, "the session shows an out of order response")
		require.Len(t, seen, len(forkclitool.Methods))

		before := frames.BeforeHello
		require.Len(t, before, 2)
		require.NotEqual(t, forkclitool.MethodHello, before[0].Method)
		require.Equal(t, before[0].ID, before[1].ID)
		require.Equal(t, forkclitool.NewError(forkclitool.ErrorUsage, "the first request must be hello"), before[1].Error)

		require.NoError(t, frames.Unreadable.Validate())
		require.Zero(t, frames.Unreadable.ID)
		require.Equal(t, forkclitool.ErrorTooLarge, frames.Unreadable.Error.Code)

		for _, line := range frames.Invalid {
			_, err := forkclitool.UnmarshalFrame([]byte(line))
			require.Error(t, err, line)
		}
		const valid = `{"version":"coder-tool/v1","id":1,"result":{}}`
		_, err := forkclitool.UnmarshalFrame([]byte(valid + " \n"))
		require.NoError(t, err)
		for _, trailing := range []string{"]", "}", " ]", "{}", "1"} {
			_, err := forkclitool.UnmarshalFrame([]byte(valid + trailing))
			require.ErrorContains(t, err, "trailing data", trailing)
		}
		_, err = forkclitool.MarshalFrame(forkclitool.Frame{Version: forkclitool.Version, ID: 1})
		require.Error(t, err)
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
			forkclitool.ErrorTurnFailed,
		}, codes)
		require.False(t, forkclitool.ErrorUncertain.Retryable(), "an uncertain call must never be replayed")
		require.False(t, forkclitool.ErrorTurnFailed.Retryable(), "a call that failed the turn may have had effects")
		require.Equal(t, forkclitool.ExitToolError, forkclitool.ErrorTurnFailed.ExitCode())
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

// TestAttachmentSummary proves the line the CLI prints and an old agent
// gets as a notice names the state, and that a withheld file shows no ID.
func TestAttachmentSummary(t *testing.T) {
	t.Parallel()

	id := uuid.MustParse("88888888-8888-4888-8888-888888888888")
	for _, tc := range []struct {
		name string
		in   forkclitool.Attachment
		want string
	}{
		{"Attached", forkclitool.Attachment{FileID: &id, Name: "a.pdf", MediaType: "application/pdf", State: forkclitool.AttachmentAttached}, "attached a.pdf (application/pdf, file " + id.String() + ")"},
		{"Saved", forkclitool.Attachment{FileID: &id, Name: "a.pdf", MediaType: "application/pdf", State: forkclitool.AttachmentSaved}, "saved a.pdf (application/pdf, file " + id.String() + ")"},
		{"Withheld", forkclitool.Attachment{FileID: &id, Name: "a.pdf", MediaType: "application/pdf", State: forkclitool.AttachmentWithheld}, "withheld a.pdf (application/pdf)"},
		// A result from before the state existed reads as attached.
		{"NoState", forkclitool.Attachment{FileID: &id, Name: "a.pdf", MediaType: "application/pdf"}, "attached a.pdf (application/pdf, file " + id.String() + ")"},
		{"NoFileID", forkclitool.Attachment{Name: "a.pdf", MediaType: "application/pdf", State: forkclitool.AttachmentSaved}, "saved a.pdf (application/pdf, file unknown)"},
	} {
		require.Equal(t, tc.want, tc.in.Summary(), tc.name)
	}

	encoded, err := json.Marshal(forkclitool.Attachment{Name: "a.pdf", State: forkclitool.AttachmentWithheld})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "file_id", "a withheld file sends no ID")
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
		{none, "bogus", false},
		{forkclitool.EventStarted, "bogus", false},
		{"bogus", forkclitool.EventAssociated, false},
		{"bogus", forkclitool.EventCompleted, false},
		{"bogus", forkclitool.EventDelivery, false},
	} {
		require.Equal(t, tc.ok, forkclitool.ValidTransition(tc.prev, tc.next), "%q after %q", tc.next, tc.prev)
	}
}
