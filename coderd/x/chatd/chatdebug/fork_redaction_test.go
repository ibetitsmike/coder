package chatdebug_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/x/chatd/chatdebug"
)

// TestRedactJSONSecretsKeepFlags checks that only true, false and null pass
// under a sensitive key.
func TestRedactJSONSecretsKeepFlags(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, in, want string }{
		{"flags", `{"secret":true,"token":false,"password":null}`, `{"secret":true,"token":false,"password":null}`},
		{"string", `{"secret":"true"}`, `{"secret":"[REDACTED]"}`},
		{"empty string", `{"secret":""}`, `{"secret":"[REDACTED]"}`},
		{"number", `{"password":1234}`, `{"password":"[REDACTED]"}`},
		{"object", `{"credentials":{"a":true}}`, `{"credentials":"[REDACTED]"}`},
		{"array", `{"secret":[true]}`, `{"secret":"[REDACTED]"}`},
		{
			"nested",
			`{"questions":[{"question":"Key?","secret":true},{"api_key":"sk"}]}`,
			`{"questions":[{"question":"Key?","secret":true},{"api_key":"[REDACTED]"}]}`,
		},
		{"already redacted", `{"secret":"[REDACTED]"}`, `{"secret":"[REDACTED]"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.JSONEq(t, tc.want, string(chatdebug.RedactJSONSecretsKeepFlags([]byte(tc.in))))
		})
	}

	// A body that is not one JSON value gets the placeholder of
	// RedactJSONSecrets.
	for _, in := range []string{`{"secret":"sk`, `{"secret":true}{"secret":"sk"}`} {
		got := chatdebug.RedactJSONSecretsKeepFlags([]byte(in))
		require.Equal(t, chatdebug.RedactJSONSecrets([]byte(in)), got)
		require.NotContains(t, string(got), "sk")
	}
}
