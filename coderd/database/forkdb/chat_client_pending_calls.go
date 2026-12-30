package forkdb

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"golang.org/x/xerrors"
)

// MaxChatClientPendingCallArgsBytes is the largest plaintext args, in bytes,
// that chat_client_pending_calls accepts.
const MaxChatClientPendingCallArgsBytes = 262144

// ErrInvalidChatClientPendingCallArgs reports args that are not a JSON object
// of at most MaxChatClientPendingCallArgsBytes bytes. It never holds the args.
var ErrInvalidChatClientPendingCallArgs = xerrors.New("client pending call args must be a JSON object of at most 262144 bytes")

// ValidateChatClientPendingCallArgs applies the plaintext CHECK of
// chat_client_pending_calls in Go. dbcrypt calls it before it encrypts the
// args, because the CHECK only bounds the length of ciphertext. Like the json
// cast of Postgres, it accepts every valid JSON object and keeps no parsed
// value, so escaped U+0000 and numbers outside the numeric range pass.
func ValidateChatClientPendingCallArgs(args string) error {
	if !isJSONObjectWithin(args, MaxChatClientPendingCallArgsBytes) {
		return ErrInvalidChatClientPendingCallArgs
	}
	return nil
}

// isJSONObjectWithin reports whether s is a valid JSON object of at most
// maxBytes bytes, like the json cast of Postgres and a json_typeof check.
func isJSONObjectWithin(s string, maxBytes int) bool {
	if len(s) > maxBytes || !utf8.ValidString(s) || !json.Valid([]byte(s)) {
		return false
	}
	// The value is valid JSON, so the first byte after the JSON whitespace
	// names its type.
	return strings.HasPrefix(strings.TrimLeft(s, " \t\r\n"), "{")
}
