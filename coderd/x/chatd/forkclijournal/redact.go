package forkclijournal

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/coder/coder/v2/coderd/x/chatd/chatdebug"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// Stored payloads stay well under the jsonb checks of chat_nested_calls,
// because jsonb text adds spaces that the raw JSON may not have.
const (
	maxStoredInput   = 64 << 10
	maxStoredResult  = 256 << 10
	omittedResultFmt = "the result was not stored: %d bytes"
)

// MaxErrorMessage is the size in bytes that the journal cuts an error message
// to.
const MaxErrorMessage = 1 << 10

// boundInput returns the copy of input that the journal stores: secrets by
// key name redacted, except the flags true, false and null, and a
// placeholder when it is too large.
func boundInput(input json.RawMessage) json.RawMessage {
	if len(input) == 0 {
		return json.RawMessage(`null`)
	}
	stored := chatdebug.RedactJSONSecretsKeepFlags(input)
	if len(stored) > maxStoredInput {
		return json.RawMessage(fmt.Sprintf(`{"omitted":"input too large","bytes":%d}`, len(input)))
	}
	return stored
}

// stored is the result row of a finished call: the result the CLI gets
// and the user-only result that only the journal and the UI read.
type stored struct {
	forkclitool.CallResult
	UserResult json.RawMessage `json:"user_result,omitempty"`
}

// encodeResult returns the copy of result and userResult that the journal
// stores and the digest of both in full, which tells a repeat of the outcome
// from a different one. A call with no user result has the digest of the
// result alone. Over the cap the user result goes first, then the content,
// then the attachments.
func encodeResult(result forkclitool.CallResult, userResult json.RawMessage) (json.RawMessage, []byte) {
	row := stored{CallResult: result}
	if json.Valid(userResult) {
		row.UserResult = userResult
	}
	raw, _ := json.Marshal(row) //nolint:errcheck // The row has no channel or func field, and the user result is valid JSON.
	digest := sha256.Sum256(raw)
	row.Error = boundError(row.Error)
	encode := func() json.RawMessage {
		out, _ := json.Marshal(row) //nolint:errcheck // The same row as above.
		return chatdebug.RedactJSONSecretsKeepFlags(out)
	}
	out := encode()
	if len(out) > maxStoredResult && row.UserResult != nil {
		row.UserResult = nil
		out = encode()
	}
	if len(out) > maxStoredResult {
		row.Content = nil
		row.Notices = append([]string{fmt.Sprintf(omittedResultFmt, len(raw))}, row.Notices...)
		if len(row.Notices) > 8 {
			row.Notices = row.Notices[:8]
		}
		out = encode()
	}
	if len(out) > maxStoredResult {
		row.Attachments = nil
		row.Notices = []string{fmt.Sprintf(omittedResultFmt, len(raw))}
		out = encode()
	}
	return out, digest[:]
}

// encodeError returns the stored copy of an event error.
func encodeError(cerr *forkclitool.Error) json.RawMessage {
	stored, _ := json.Marshal(boundError(cerr))
	return chatdebug.RedactJSONSecretsKeepFlags(stored)
}

func boundError(cerr *forkclitool.Error) *forkclitool.Error {
	if cerr == nil {
		return nil
	}
	bounded := *cerr
	bounded.Message = truncate(bounded.Message, MaxErrorMessage)
	return &bounded
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
