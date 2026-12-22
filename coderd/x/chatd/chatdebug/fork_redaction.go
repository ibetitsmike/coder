package chatdebug

import "encoding/json"

// This file is fork code: the redaction of the nested call journal, which a
// client renders, so it keeps the flags that RedactJSONSecrets would hide.

// RedactJSONSecretsKeepFlags redacts like RedactJSONSecrets, but keeps true,
// false and null under a sensitive key. None of them can hold a secret, and
// a reader needs them: `"secret": true` marks a question that asks for a
// secret. Any other value, such as the string "true", is redacted.
func RedactJSONSecretsKeepFlags(data []byte) []byte {
	value, err := decodeCompleteJSON(data)
	if err != nil {
		// The placeholder of a body that is not one JSON value.
		return RedactJSONSecrets(data)
	}
	if !forkRedactJSONKeepFlags(value) {
		return data
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return RedactJSONSecrets(data)
	}
	return encoded
}

// forkRedactJSONKeepFlags redacts value in place and reports a change.
func forkRedactJSONKeepFlags(value any) bool {
	changed := false
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			if !isSensitiveJSONKey(key) {
				changed = forkRedactJSONKeepFlags(child) || changed
				continue
			}
			if _, flag := child.(bool); flag || child == nil || child == RedactedValue {
				continue
			}
			typed[key] = RedactedValue
			changed = true
		}
	case []any:
		for _, child := range typed {
			changed = forkRedactJSONKeepFlags(child) || changed
		}
	}
	return changed
}
