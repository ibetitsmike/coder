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
	maxErrorMessage  = 1 << 10
	omittedResultFmt = "the result was not stored: %d bytes"
)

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

// encodeResult returns the copy of result that the journal stores and the
// digest of the full result, which tells a repeat of the outcome from a
// different one.
func encodeResult(result forkclitool.CallResult) (json.RawMessage, []byte) {
	raw, _ := json.Marshal(result)
	digest := sha256.Sum256(raw)
	result.Error = boundError(result.Error)
	stored, _ := json.Marshal(result)
	stored = chatdebug.RedactJSONSecretsKeepFlags(stored)
	if len(stored) > maxStoredResult {
		result.Content = nil
		result.Notices = append([]string{fmt.Sprintf(omittedResultFmt, len(raw))}, result.Notices...)
		if len(result.Notices) > 8 {
			result.Notices = result.Notices[:8]
		}
		stored, _ = json.Marshal(result)
		stored = chatdebug.RedactJSONSecretsKeepFlags(stored)
	}
	if len(stored) > maxStoredResult {
		result.Attachments = nil
		result.Notices = []string{fmt.Sprintf(omittedResultFmt, len(raw))}
		stored, _ = json.Marshal(result)
		stored = chatdebug.RedactJSONSecretsKeepFlags(stored)
	}
	return stored, digest[:]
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
	bounded.Message = truncate(bounded.Message, maxErrorMessage)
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
