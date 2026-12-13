package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCredentialGet(t *testing.T) {
	t.Parallel()
	org, binding := uuid.NewString(), uuid.NewString()
	var revoked atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v2/organizations/"+org+"/compute/execute/"+binding, r.URL.Path)
		assert.Equal(t, "runner-session", r.Header.Get("Coder-Session-Token"))
		if revoked.Load() {
			http.Error(w, "revoked", http.StatusForbidden)
			return
		}
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		if strings.Contains(string(body), "redirect.git") {
			http.Redirect(w, r, "/not-coder", http.StatusTemporaryRedirect)
			return
		}
		if !strings.Contains(string(body), "other.example") {
			assert.JSONEq(t, `{"url":"https://git.example/source.git"}`, string(body))
		}
		_, _ = io.WriteString(w, `{"url":"https://git.example/source.git","password":"temporary"}`)
	}))
	defer server.Close()
	h := helper{server: server.URL, session: "runner-session", organization: org, binding: binding}
	h.client.Transport = server.Client().Transport
	input := "protocol=https\nhost=git.example\npath=source.git\n\n"
	var out strings.Builder
	require.NoError(t, h.get(t.Context(), strings.NewReader(input), &out))
	require.Equal(t, "username=t\npassword=temporary\n\n", out.String())
	out.Reset()
	for _, invalid := range []string{
		strings.Replace(input, "https", "http", 1),
		strings.Replace(input, "git.example", "other.example", 1),
		strings.Replace(input, "source.git", "redirect.git", 1),
		strings.Replace(input, "path=source.git", "", 1),
	} {
		require.Error(t, h.get(t.Context(), strings.NewReader(invalid), &out))
	}
	revoked.Store(true)
	require.Error(t, h.get(t.Context(), strings.NewReader(input), &out))
	require.Empty(t, out.String())
}
