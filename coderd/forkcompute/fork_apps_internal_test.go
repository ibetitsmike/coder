package forkcompute

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"
)

type appTransport func(*http.Request) *httptest.ResponseRecorder

func (f appTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r).Result(), nil }

func appFixture(kind string) (*appsAdapter, Grant) {
	org, id, user := uuid.New(), uuid.New(), uuid.New()
	t := appTarget{
		Type: kind, OrganizationID: org, Site: "internal", Operator: "https://operator.example.net", Token: "site-only",
		Coder: "https://coder.example.com", Gateway: "https://apps.example.org", GatewayToken: uuid.NewString(),
	}
	g := Grant{
		Profile:  Profile{Type: kind, OrganizationID: org, Settings: json.RawMessage(`{"site":"internal"}`)},
		Instance: Instance{ID: id, OrganizationID: org, Settings: json.RawMessage(`{}`)},
		Binding:  Binding{ID: uuid.New(), InstanceID: id, Consumer: user.String(), Scope: t.Site, Operation: "app.publish"},
		UserID:   user, Path: "publish",
	}
	return &appsAdapter{kind, map[string]appTarget{t.Site: t}, appClient()}, g
}

func postApp(a Adapter, g Grant, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	a.Execute(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), g)
	return w
}

func TestAppRelease(t *testing.T) {
	t.Parallel()
	a, g := appFixture(staticSite)
	endpoint := "https://operator.example.net/v1/sites/internal/" + g.Instance.OrganizationID.String() + "/" + g.Instance.ID.String() + "/"
	var promotions []string
	var staged []string
	privateStage := true
	healthy := true
	a.client.Transport = appTransport(func(r *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		require.Equal(t, "Bearer site-only", r.Header.Get("Authorization"))
		var request struct {
			Bundle   []byte `json:"bundle"`
			Revision string `json:"revision"`
			Expected *int64 `json:"expected_generation"`
			Rollback bool   `json:"rollback"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		response := map[string]any{"private": true, "revision": request.Revision}
		switch r.URL.String() {
		case endpoint + "status":
			response["healthy"] = true
			response["generation"] = len(promotions)
			response["revision"] = promotions[len(promotions)-1]
			response["cost"] = 243
		case endpoint + "stage":
			require.Equal(t, fmt.Sprintf("sha256:%x", sha256.Sum256(request.Bundle)), request.Revision)
			response["private"] = privateStage
			staged = append(staged, request.Revision)
		case endpoint + "probe":
			require.True(t, privateStage, "must not probe public staging")
			response["healthy"] = healthy
		case endpoint + "promote":
			require.NotNil(t, request.Expected)
			if *request.Expected != int64(len(promotions)) {
				w.WriteHeader(http.StatusConflict)
				return w
			}
			if len(promotions) == 2 {
				require.True(t, request.Rollback)
			}
			promotions = append(promotions, request.Revision)
			response["generation"] = len(promotions)
			response["healthy"] = true
		default:
			t.Fatalf("unexpected endpoint: %s", r.URL.Path)
		}
		require.NoError(t, json.NewEncoder(w).Encode(response))
		return w
	})
	first := `{"expected_generation":0,"bundle":"djE="}`
	require.Equal(t, http.StatusOK, postApp(a, g, first).Code)
	require.Equal(t, http.StatusConflict, postApp(a, g, first).Code)
	require.Len(t, staged, 2)
	require.Equal(t, staged[0], staged[1])
	healthy = false
	g.UserID = uuid.New()
	g.Binding.Consumer = g.UserID.String()
	g.Binding.ID = uuid.New()
	second := `{"expected_generation":1,"bundle":"djI="}`
	require.NotEqual(t, http.StatusOK, postApp(a, g, second).Code)
	require.Equal(t, []string{staged[0]}, promotions)
	live, err := a.Probe(t.Context(), g.Profile, g.Instance)
	require.NoError(t, err)
	require.Equal(t, "healthy", live.Health)
	require.NotNil(t, live.Cost)
	require.Equal(t, int64(243), *live.Cost)
	healthy = true
	require.Equal(t, http.StatusOK, postApp(a, g, second).Code)
	g.Path = "rollback"
	rollback := fmt.Sprintf(`{"expected_generation":2,"revision":%q}`, staged[0])
	require.Equal(t, http.StatusForbidden, postApp(a, g, rollback).Code)
	g.Binding.Operation = "app.rollback"
	require.Equal(t, http.StatusOK, postApp(a, g, rollback).Code)
	require.Equal(t, []string{staged[0], staged[2], staged[0]}, promotions)

	privateStage = false
	g.Path, g.Binding.Operation = "publish", "app.publish"
	require.Equal(t, http.StatusBadGateway, postApp(a, g, `{"expected_generation":3,"bundle":"djM="}`).Code)
	require.Len(t, promotions, 3)

	admin := Grant{Admin: true, Profile: g.Profile, Instance: g.Instance, Path: "status"}
	require.Equal(t, http.StatusOK, postApp(a, admin, `{}`).Code)
	admin.Path = "publish"
	require.Equal(t, http.StatusForbidden, postApp(a, admin, `{"expected_generation":3,"bundle":"djM="}`).Code)
	admin.Path = "rollback"
	require.Equal(t, http.StatusForbidden, postApp(a, admin, fmt.Sprintf(`{"expected_generation":3,"revision":%q}`, staged[0])).Code)
}

func TestAppServerBuild(t *testing.T) {
	t.Parallel()
	a, g := appFixture(serverApp)
	key, signer, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	site := a.targets["internal"]
	site.Builder = "https://builder.example.net"
	site.BuilderToken = "build-only"
	site.BuilderKey = key
	site.Repository = "ops/openstorage"
	site.Runtime = &appRuntime{Image: "registry.internal/my-app", Identity: "my-app", LogSink: "logs", Bindings: []uuid.UUID{uuid.New()}, SecretRefs: []string{"vault/ref"}}
	a.targets["internal"] = site
	digest := "sha256:" + strings.Repeat("a", 64)
	commit := strings.Repeat("b", 40)
	wantBuild := fmt.Sprintf(`{"organization_id":%q,"instance_id":%q,"site":"internal","repository":"ops/openstorage","commit":%q,"image":"registry.internal/my-app"}`, site.OrganizationID, g.Instance.ID, commit)
	forged := true
	var called []string
	a.client.Transport = appTransport(func(r *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		payload, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		if r.URL.String() == site.Builder+"/v1/build" {
			require.Equal(t, "Bearer build-only", r.Header.Get("Authorization"))
			require.Equal(t, wantBuild, string(payload))
			signature := ed25519.Sign(signer, append(payload, []byte("\n"+digest)...))
			result := digest
			if forged {
				result = "sha256:" + strings.Repeat("c", 64)
			}
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"digest": result, "signature": signature}))
			return w
		}
		action := strings.TrimPrefix(r.URL.String(), site.endpoint(g.Instance))
		called = append(called, action)
		if action == "stage" {
			var s struct {
				Revision  string          `json:"revision"`
				Runtime   *appRuntime     `json:"runtime"`
				Build     json.RawMessage `json:"build"`
				Signature []byte          `json:"signature"`
			}
			require.NoError(t, json.Unmarshal(payload, &s))
			require.Equal(t, digest, s.Revision)
			require.Equal(t, site.Runtime, s.Runtime)
			require.Equal(t, wantBuild, string(s.Build), "operator must receive the signed build")
			require.True(t, ed25519.Verify(key, append(s.Build, []byte("\n"+s.Revision)...), s.Signature), "invalid staged build signature")
		}
		_, _ = fmt.Fprintf(w, `{"private":true,"healthy":true,"revision":%q,"generation":1}`, digest)
		return w
	})
	body := fmt.Sprintf(`{"expected_generation":0,"commit":%q}`, commit)
	require.NotEqual(t, http.StatusOK, postApp(a, g, body).Code)
	require.Empty(t, called)
	forged = false
	require.Equal(t, http.StatusOK, postApp(a, g, body).Code)
	require.Equal(t, []string{"stage", "probe", "promote"}, called)
}

func TestAppViewerIdentity(t *testing.T) {
	t.Parallel()
	a, g := appFixture(staticSite)
	g.Binding.Operation = "app.view"
	g.Binding.ExpiresAt = time.Now().Add(time.Minute)
	registry := NewRegistry(a)
	catalog := Catalog{Profiles: []Profile{g.Profile}, Instances: []Instance{g.Instance}}
	d := Delegation{Binding: g.Binding, Membership: "active"}
	require.NoError(t, catalog.Bind(registry, g.Profile.OrganizationID, d))
	d.ID, d.TaskID, d.RunnerKeyID, d.Turn = uuid.New(), uuid.New(), "runner", "active"
	require.ErrorIs(t, catalog.Bind(registry, g.Profile.OrganizationID, d), ErrInvalid)
}

func TestAppGateway(t *testing.T) {
	t.Parallel()
	a, g := appFixture(staticSite)
	g.Binding.Operation = "app.view"
	g.Path = "login"
	site := a.targets["internal"]
	c := AppGatewayConfig{site.OrganizationID, g.Instance.ID, site.Coder, site.Gateway, site.GatewayToken, "https://private.example.net"}
	h, err := NewAppGateway(c)
	require.NoError(t, err)
	gateway := h.(*appGatewayHandler)
	revoked := false
	gateway.client.Transport = appTransport(func(r *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		path := "/api/v2/compute/gateway/" + site.OrganizationID.String() + "/" + g.Binding.ID.String() + "/"
		AppGateway(w, r, site.OrganizationID, g.Binding.ID, strings.TrimPrefix(r.URL.Path, path), func(user uuid.UUID) (Grant, error) {
			require.Equal(t, g.UserID, user)
			if revoked {
				return Grant{}, xerrors.New("viewer removed")
			}
			return g, nil
		})
		return w
	})
	gateway.origin.Transport = appTransport(func(r *http.Request) *httptest.ResponseRecorder {
		require.Equal(t, c.PrivateOrigin+"/", r.URL.String())
		require.Empty(t, r.Header.Get("Cookie"))
		require.Empty(t, r.Header.Get("Authorization"))
		require.Empty(t, r.Header.Get("Coder-Session-Token"))
		w := httptest.NewRecorder()
		w.Header().Add("Set-Cookie", "untrusted=1")
		_, _ = w.WriteString("private application")
		return w
	})
	visit := func(target string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		r.Header.Set("Authorization", "Bearer do-not-forward")
		r.Header.Set("Coder-Session-Token", "do-not-forward")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	require.Equal(t, http.StatusUnauthorized, visit(site.Gateway+"/", nil).Code)
	start := visit(site.Gateway+"/_coder/login/"+g.Binding.ID.String(), nil)
	require.Equal(t, http.StatusSeeOther, start.Code)
	cookie := start.Result().Cookies()[0]
	login := httptest.NewRecorder()
	a.Execute(login, httptest.NewRequest(http.MethodGet, start.Header().Get("Location"), nil), g)
	require.Equal(t, http.StatusSeeOther, login.Code)
	callback := login.Header().Get("Location")
	require.Equal(t, http.StatusForbidden, visit(strings.Replace(callback, "state=", "state=x", 1), cookie).Code)
	other := visit(site.Gateway+"/_coder/login/"+g.Binding.ID.String(), nil)
	otherLogin, err := other.Result().Location()
	require.NoError(t, err)
	mixed, err := url.Parse(callback)
	require.NoError(t, err)
	query := mixed.Query()
	query.Set("state", otherLogin.Query().Get("state"))
	mixed.RawQuery = query.Encode()
	require.Equal(t, http.StatusForbidden, visit(mixed.String(), other.Result().Cookies()[0]).Code)
	gateway.GatewayToken = uuid.NewString()
	require.Equal(t, http.StatusForbidden, visit(callback, cookie).Code)
	gateway.GatewayToken = c.GatewayToken
	gateway.InstanceID = uuid.New()
	require.Equal(t, http.StatusForbidden, visit(callback, cookie).Code)
	gateway.InstanceID = c.InstanceID
	exchange := visit(callback, cookie)
	require.Equal(t, http.StatusSeeOther, exchange.Code)
	require.Equal(t, http.StatusForbidden, visit(callback, cookie).Code)
	session := exchange.Result().Cookies()[1]
	require.True(t, session.HttpOnly && session.Secure && session.Domain == "")
	view := visit(site.Gateway+"/", session)
	require.Equal(t, http.StatusOK, view.Code)
	require.Equal(t, "private application", view.Body.String())
	require.Empty(t, view.Result().Cookies())
	revoked = true
	denied := visit(site.Gateway+"/", session)
	require.Equal(t, http.StatusForbidden, denied.Code)
	require.Empty(t, denied.Body.String())
	c.Gateway = "https://other.example.com"
	_, err = NewAppGateway(c)
	require.Error(t, err)
}
