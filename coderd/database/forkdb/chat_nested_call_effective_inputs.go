package forkdb

import (
	"database/sql"

	"golang.org/x/xerrors"
)

// MaxChatNestedCallEffectiveInputBytes is the largest plaintext effective
// input, in bytes, that chat_nested_call_effective_inputs stores. A larger
// input is recorded with no value and only its length.
const MaxChatNestedCallEffectiveInputBytes = 262144

// ErrInvalidChatNestedCallEffectiveInput reports an effective input that is
// not a JSON object of at most MaxChatNestedCallEffectiveInputBytes bytes
// whose length is input_bytes, or a missing input that is not oversized. It
// never holds the input.
var ErrInvalidChatNestedCallEffectiveInput = xerrors.New("nested call effective input must be a JSON object of at most 262144 bytes whose length is input_bytes, or absent and larger")

// ValidateChatNestedCallEffectiveInput applies the plaintext CHECK of
// chat_nested_call_effective_inputs in Go. dbcrypt calls it before it
// encrypts the input, because the CHECK only bounds the length of
// ciphertext.
func ValidateChatNestedCallEffectiveInput(input sql.NullString, inputBytes int32) error {
	if !input.Valid {
		if inputBytes <= MaxChatNestedCallEffectiveInputBytes {
			return ErrInvalidChatNestedCallEffectiveInput
		}
		return nil
	}
	if len(input.String) != int(inputBytes) || !isJSONObjectWithin(input.String, MaxChatNestedCallEffectiveInputBytes) {
		return ErrInvalidChatNestedCallEffectiveInput
	}
	return nil
}
