package forkcompute

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func gitSigningKey(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	file := filepath.Join(t.TempDir(), "key.pem")
	require.NoError(t, os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600))
	return key, file
}

func TestGitAuthorities(t *testing.T) {
	t.Parallel()
	_, first := gitSigningKey(t)
	_, second := gitSigningKey(t)
	org, other := uuid.New(), uuid.New()
	deployment := func(id uuid.UUID, url, file string) string {
		return fmt.Sprintf(`{"organization_id":%q,"endpoint":%q,"issuer":"team","key_file":%q}`, id.String(), url, file)
	}
	const origin = "https://git.example"
	const another = "https://other.example"
	p := Profile{Type: "git/v1", OrganizationID: org, Settings: json.RawMessage(`{"endpoint":"https://git.example"}`)}
	config := func(extra string) *gitAdapter {
		return newGit("[" + deployment(org, origin, first) + "," + extra + "]")
	}
	a := config(deployment(other, another, second))
	require.NoError(t, a.ValidateProfile(p))
	for _, invalid := range []string{
		deployment(other, another, first),
		deployment(other, origin, second),
		deployment(other, another+"/path", second),
		deployment(other, "http://other.example", second),
	} {
		require.Error(t, config(invalid).ValidateProfile(p))
	}
	duplicate := config(deployment(org, another, second))
	require.Error(t, duplicate.ValidateProfile(p))
	p.Settings = json.RawMessage(`{"endpoint":"https://other.example"}`)
	require.Error(t, duplicate.ValidateProfile(p))
	p.Settings = json.RawMessage(`{"endpoint":"https://git.example","key_file":"/wrong"}`)
	require.Error(t, a.ValidateProfile(p))
}

func TestGitOpenStorage(t *testing.T) {
	t.Parallel()
	key, file := gitSigningKey(t)
	// Use a separate claims type to catch wire-format regressions.
	verify := func(raw, repo, scope string) {
		token, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.ES256})
		if !assert.NoError(t, err) {
			return
		}
		var claims struct {
			jwt.Claims
			Repository string          `json:"repo"`
			Scopes     []string        `json:"scopes"`
			Refs       json.RawMessage `json:"refs"`
		}
		if !assert.NoError(t, token.Claims(&key.PublicKey, &claims)) {
			return
		}
		assert.Equal(t, "team", claims.Issuer)
		assert.NotEmpty(t, claims.Subject)
		assert.Equal(t, repo, claims.Repository)
		assert.Equal(t, []string{scope}, claims.Scopes)
		assert.True(t, claims.Expiry.Time().After(time.Now()))
		assert.LessOrEqual(t, claims.Expiry.Time().Sub(claims.IssuedAt.Time()), time.Minute)
		if scope == "git:write" {
			assert.JSONEq(t, `[["refs/heads/tasks/a",["no-force-push"]],["*",["no-push"]]]`, string(claims.Refs))
			assert.LessOrEqual(t, claims.Expiry.Time().Sub(claims.IssuedAt.Time()), 30*time.Second)
		}
	}
	var unavailable atomic.Bool
	storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/meta":
			verify(raw, "org", "org:read")
			if unavailable.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			_, _ = io.WriteString(w, `{"ips":{"git":[],"api":[]}}`)
		case "POST /api/v1/repos":
			verify(raw, "source", "repo:write")
			data, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.JSONEq(t, `{"repo_name":"source"}`, string(data))
			if unavailable.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				w.WriteHeader(http.StatusCreated)
			}
			_, _ = io.WriteString(w, `{"repo_name":"source","http_url":"https://untrusted.example/other.git"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer storage.Close()
	org := uuid.New()
	config := fmt.Sprintf(`{"organization_id":%q,"endpoint":%q,"issuer":"team","key_file":%q}`, org.String(), storage.URL, file)
	a := newGit("[" + config + "]")
	a.client.Transport = storage.Client().Transport
	p := Profile{Type: "git/v1", OrganizationID: org, Settings: json.RawMessage(fmt.Sprintf(`{"endpoint":%q}`, storage.URL))}
	i := Instance{ID: uuid.New(), OrganizationID: org, Settings: json.RawMessage(`{"repositories":[{"name":"source","push_branches":["tasks/a"]}]}`)}
	untrusted := p
	untrusted.Settings = json.RawMessage(`{"endpoint":"https://other.example"}`)
	require.Error(t, a.ValidateProfile(untrusted))
	wildcard := i
	wildcard.Settings = json.RawMessage(`{"repositories":[{"name":"source","push_branches":["tasks/*"]}]}`)
	require.Error(t, a.ValidateInstance(p, wildcard))
	obs, err := a.Probe(t.Context(), p, i)
	require.NoError(t, err)
	require.Equal(t, "healthy", obs.Health)
	execute := func(g Grant, body string, status int) string {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(body))
		w := httptest.NewRecorder()
		a.Execute(w, r, g)
		require.Equal(t, status, w.Code)
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		if status != http.StatusOK {
			require.NotContains(t, w.Body.String(), "password")
			return ""
		}
		var resp map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Equal(t, storage.URL+"/source.git", resp["url"])
		return resp["password"]
	}
	admin := Grant{Admin: true, Profile: p, Instance: i}
	require.Empty(t, execute(admin, `{"repository":"source"}`, http.StatusOK))
	execute(admin, `{"repository":"unlisted"}`, http.StatusBadRequest)
	body := fmt.Sprintf(`{"url":%q}`, storage.URL+"/source.git")
	g := Grant{Profile: p, Instance: i, Binding: Binding{ID: uuid.New(), InstanceID: i.ID, Operation: "clone", Scope: "source", ExpiresAt: time.Now().Add(time.Hour)}}
	verify(execute(g, body, http.StatusOK), "source", "git:read")
	withPath := g
	withPath.Path = "/api/v1/repos"
	execute(withPath, body, http.StatusForbidden)
	execute(g, `{"repository":"source"}`, http.StatusForbidden)
	otherURL := strings.Replace(body, "source.git", "other.git", 1)
	execute(g, otherURL, http.StatusForbidden)
	unlisted := g
	unlisted.Binding.Scope = "other"
	execute(unlisted, otherURL, http.StatusForbidden)
	execute(g, strings.Replace(body, "}", `,"chat_id":"forged"}`, 1), http.StatusForbidden)
	g.Binding.Operation = "push"
	g.Binding.Scope = "source@tasks/a"
	g.Binding.ExpiresAt = time.Now().Add(30 * time.Second)
	verify(execute(g, body, http.StatusOK), "source", "git:write")
	for _, scope := range []string{"source", "source@main", "source@tasks/*"} {
		invalid := g
		invalid.Binding.Scope = scope
		execute(invalid, body, http.StatusForbidden)
	}
	g.Binding.ExpiresAt = time.Now().Add(-time.Minute)
	execute(g, body, http.StatusForbidden)
	unavailable.Store(true)
	_, err = a.Probe(t.Context(), p, i)
	assert.Error(t, err, "probe must fail when OpenStorage is unavailable")
	execute(admin, `{"repository":"source"}`, http.StatusBadGateway)
	other := uuid.New()
	admin.Instance.OrganizationID = other
	execute(admin, `{"repository":"source"}`, http.StatusForbidden)
	admin.Profile.OrganizationID = other
	execute(admin, `{"repository":"source"}`, http.StatusForbidden)
}
