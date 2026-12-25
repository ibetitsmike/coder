package forkcompute

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const (
	testModuleHost          = "modules.example.org"
	testModuleScope         = "ops/network/aws@1.2.0"
	testModuleAddr          = "/v1/modules/ops/network/aws/"
	testModulePrivatePolicy = `{"host":"modules.example.org","policy":"private","quota_bytes":1048576}`
	testModulePullPolicy    = `{"host":"modules.example.org","policy":"pull-through","quota_bytes":1048576,"retention_days":30,"upstreams":[{"registry":"registry.example.org","namespaces":["ops"],"download_origins":["https://files.example.org"]}]}`
)

type moduleTransport func(*http.Request) (*http.Response, error)

func (f moduleTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func moduleFixture(t *testing.T, policy string) (*moduleRegistry, Grant) {
	t.Helper()
	org, instance := uuid.New(), uuid.New()
	m := &moduleRegistry{
		dir:   t.TempDir(),
		hosts: []string{testModuleHost},
		client: &http.Client{Transport: moduleTransport(func(r *http.Request) (*http.Response, error) {
			t.Errorf("unexpected upstream request to %s", r.URL.Host)
			return nil, fmt.Errorf("offline")
		})},
	}
	return m, Grant{
		Profile:  Profile{OrganizationID: org, Type: "terraform-modules/v1", Name: "infra", Version: 1, Settings: []byte(policy)},
		Instance: Instance{OrganizationID: org, ID: instance, Profile: "infra", Version: 1, Settings: []byte(`{}`)},
		Binding:  Binding{ID: uuid.New(), InstanceID: instance, Operation: "module.read", Scope: testModuleScope},
	}
}

func moduleZip(t *testing.T, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	f, err := z.Create("main.tf")
	require.NoError(t, err)
	_, err = io.WriteString(f, content)
	require.NoError(t, err)
	require.NoError(t, z.Close())
	return buf.Bytes()
}

func moduleRequest(m *moduleRegistry, g Grant, method, path string, body []byte) *httptest.ResponseRecorder {
	g.Path = strings.TrimPrefix(path, "/")
	req := httptest.NewRequest(method, "https://"+testModuleHost+path, bytes.NewReader(body))
	w := httptest.NewRecorder()
	m.Execute(w, req, g)
	return w
}

func TestModulePrivatePublication(t *testing.T) {
	t.Parallel()
	m, g := moduleFixture(t, testModulePrivatePolicy)
	read := func(suffix string) *httptest.ResponseRecorder {
		return moduleRequest(m, g, http.MethodGet, testModuleAddr+suffix, nil)
	}
	missing := read("versions")
	require.Equal(t, 404, missing.Code)
	require.Contains(t, missing.Body.String(), testModuleScope)
	require.Equal(t, 404, read("1.2.0/download").Code)
	require.Equal(t, 404, read("1.2.0/module.zip").Code)
	admin := g
	admin.Binding = Binding{}
	admin.Admin = true
	manage := func(action string, body []byte) *httptest.ResponseRecorder {
		return moduleRequest(m, admin, http.MethodPost, "/"+action+"/"+testModuleScope, body)
	}
	rendered := manage("render", nil)
	require.Contains(t, rendered.Body.String(), `source  = "modules.example.org/ops/network/aws"`)
	require.Contains(t, rendered.Body.String(), `version = "1.2.0"`)
	data := moduleZip(t, `variable "cidr" {}`)
	require.Equal(t, 403, moduleRequest(m, g, http.MethodPost, "/upload/"+testModuleScope, data).Code)
	for _, source := range []string{"git::https://evil.example.org/modules.git", "../../other", "${var.source}"} {
		rejected := manage("upload", moduleZip(t, `module "child" { source = "`+source+`" }`))
		require.Equal(t, 409, rejected.Code)
		require.Contains(t, rejected.Body.String(), "unsupported nested module source")
	}
	limited := admin
	limited.Profile.Settings = []byte(strings.Replace(testModulePrivatePolicy, "1048576", "1", 1))
	require.Equal(t, 409, moduleRequest(m, limited, http.MethodPost, "/upload/"+testModuleScope, data).Code)
	require.Equal(t, 200, manage("upload", data).Code)
	require.Equal(t, 404, read("versions").Code)
	review := manage("review", nil)
	require.Equal(t, data, review.Body.Bytes())
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	require.Equal(t, digest, review.Header().Get("X-Module-SHA256"))
	require.Equal(t, 409, manage("publish", []byte(`{"sha256":"wrong"}`)).Code)
	require.Equal(t, 404, read("1.2.0/module.zip").Code)
	require.Equal(t, 200, manage("publish", []byte(`{"sha256":"`+digest+`"}`)).Code)
	require.Equal(t, 409, manage("upload", moduleZip(t, `variable "other" {}`)).Code)
	require.JSONEq(t, `{"modules":[{"versions":[{"version":"1.2.0"}]}]}`, read("versions").Body.String())
	download := read("1.2.0/download")
	require.Equal(t, 204, download.Code)
	require.Equal(t, "https://modules.example.org/v1/modules/ops/network/aws/1.2.0/module.zip", download.Header().Get("X-Terraform-Get"))
	require.Equal(t, data, read("1.2.0/module.zip").Body.Bytes())
	require.Equal(t, 404, read("1.2.1/module.zip").Code)
	observation, err := m.Probe(t.Context(), g.Profile, g.Instance)
	require.NoError(t, err)
	require.Equal(t, int64(len(data)), *observation.Usage)
	mismatch := g
	mismatch.Profile.Settings = []byte(strings.Replace(testModulePrivatePolicy, testModuleHost, "other.example.org", 1))
	m.hosts = append(m.hosts, "other.example.org")
	require.Equal(t, 403, moduleRequest(m, mismatch, http.MethodGet, testModuleAddr+"versions", nil).Code)
	g.Profile.OrganizationID = uuid.New()
	require.Equal(t, 403, read("versions").Code)
	g.Instance.OrganizationID = g.Profile.OrganizationID
	require.Equal(t, 404, read("versions").Code)
}

func TestModuleUploadStorageFailure(t *testing.T) {
	t.Parallel()
	m, g := moduleFixture(t, testModulePrivatePolicy)
	g.Admin, g.Binding = true, Binding{}
	cfg, err := m.policy(g.Profile)
	require.NoError(t, err)
	store, err := m.open(t.Context(), g.Profile, cfg)
	require.NoError(t, err)
	require.NoError(t, store.lock.Close())
	// A directory blocks the archive rename even when running as root.
	require.NoError(t, os.Mkdir(store.file(testModuleScope), 0o700))
	resp := moduleRequest(m, g, http.MethodPost, "/upload/"+testModuleScope, moduleZip(t, `variable "cidr" {}`))
	require.Equal(t, http.StatusServiceUnavailable, resp.Code, "archive persistence failure: %s", resp.Body)
	require.NotContains(t, resp.Body.String(), m.dir)
}

type moduleClientWriter struct {
	*httptest.ResponseRecorder
	check func()
}

func (w moduleClientWriter) Write(data []byte) (int, error) {
	w.check()
	return w.ResponseRecorder.Write(data)
}

func TestModuleClientIOAllowsProbe(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, g := moduleFixture(t, testModulePrivatePolicy)
		admin := g
		admin.Admin, admin.Binding = true, Binding{}
		client := func(phase string) moduleClientWriter {
			return moduleClientWriter{httptest.NewRecorder(), func() {
				if _, err := m.Probe(t.Context(), g.Profile, g.Instance); err != nil {
					t.Errorf("probe during %s: %v", phase, err)
				}
			}}
		}
		archive := moduleZip(t, `variable "cidr" {}`)
		post := func(op string, body []byte) {
			admin.Path = op + "/" + testModuleScope
			req := httptest.NewRequest(http.MethodPost, "/"+admin.Path, io.TeeReader(bytes.NewReader(body), client(op)))
			w := httptest.NewRecorder()
			m.Execute(w, req, admin)
			require.Equal(t, http.StatusOK, w.Code)
		}
		post("upload", archive)
		post("publish", fmt.Appendf(nil, `{"sha256":"%x"}`, sha256.Sum256(archive)))
		path := testModuleAddr + "1.2.0/module.zip"
		g.Path = strings.TrimPrefix(path, "/")
		w := client("download")
		m.Execute(w, httptest.NewRequest(http.MethodGet, "https://"+testModuleHost+path, nil), g)
		require.Equal(t, archive, w.Body.Bytes())
	})
}

func TestModulePullThrough(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, g := moduleFixture(t, testModulePullPolicy)
		archive := moduleZip(t, `variable "cidr" {}`)
		var artifacts atomic.Int32
		m.client = &http.Client{Transport: moduleTransport(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			switch r.URL.String() {
			case "https://registry.example.org/v1/modules/ops/network/aws/versions":
				_, _ = io.WriteString(w, `{"modules":[{"versions":[{"version":"1.2.0"}]}]}`)
			case "https://registry.example.org/v1/modules/ops/network/aws/1.2.0/download":
				w.Header().Set("X-Terraform-Get", "https://files.example.org/ops.zip")
				w.WriteHeader(204)
			case "https://files.example.org/ops.zip":
				artifacts.Add(1)
				_, _ = w.Write(archive)
			default:
				t.Errorf("unexpected upstream %s", r.URL.Host)
				w.WriteHeader(403)
			}
			return w.Result(), nil
		})}
		cfg, err := m.policy(g.Profile)
		require.NoError(t, err)
		store, err := m.open(t.Context(), g.Profile, cfg)
		require.NoError(t, err)
		require.NoError(t, store.lock.Close())
		blocked := store.file(testModuleScope)
		require.NoError(t, os.Mkdir(blocked, 0o700))
		failed := moduleRequest(m, g, http.MethodGet, testModuleAddr+"versions", nil)
		require.Equal(t, http.StatusServiceUnavailable, failed.Code)
		require.NotContains(t, failed.Body.String(), m.dir)
		require.NoError(t, os.Remove(blocked))
		artifacts.Store(0)

		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 2 {
			job := g
			job.Binding.ID = uuid.New()
			wg.Go(func() {
				<-start
				for _, suffix := range []string{"versions", "1.2.0/download", "1.2.0/module.zip"} {
					response := moduleRequest(m, job, http.MethodGet, testModuleAddr+suffix, nil)
					if response.Code >= 300 || suffix == "1.2.0/module.zip" && !bytes.Equal(response.Body.Bytes(), archive) {
						t.Errorf("import %s: %d", suffix, response.Code)
					}
				}
			})
		}
		close(start)
		wg.Wait()
		require.Equal(t, int32(1), artifacts.Load())
		fresh, _ := moduleFixture(t, testModulePullPolicy)
		fresh.dir = m.dir
		require.Equal(t, archive, moduleRequest(fresh, g, http.MethodGet, testModuleAddr+"1.2.0/module.zip", nil).Body.Bytes())
		switched := g
		switched.Profile.Settings = []byte(testModulePrivatePolicy)
		require.Equal(t, 404, moduleRequest(fresh, switched, http.MethodGet, testModuleAddr+"versions", nil).Code)
		<-time.After(31 * 24 * time.Hour)
		archive = moduleZip(t, `variable "tampered" {}`)
		require.Equal(t, 502, moduleRequest(m, g, http.MethodGet, testModuleAddr+"1.2.0/module.zip", nil).Code)
		require.Equal(t, int32(2), artifacts.Load())
	})
}

func TestModuleUnapprovedOrigin(t *testing.T) {
	t.Parallel()
	m, g := moduleFixture(t, testModulePullPolicy)
	var metadata atomic.Int32
	m.client = &http.Client{Transport: moduleTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "registry.example.org" {
			t.Errorf("contacted unapproved host %s", r.URL.Host)
		}
		metadata.Add(1)
		w := httptest.NewRecorder()
		if strings.HasSuffix(r.URL.Path, "/versions") {
			_, _ = io.WriteString(w, `{"modules":[{"versions":[{"version":"1.2.0"}]}]}`)
		} else {
			w.Header().Set("X-Terraform-Get", "https://files.example.org.attacker.example/archive.zip")
			w.WriteHeader(204)
		}
		return w.Result(), nil
	})}
	require.Equal(t, 502, moduleRequest(m, g, http.MethodGet, testModuleAddr+"versions", nil).Code)
	require.Equal(t, int32(2), metadata.Load())
}

func TestModuleProtocol(t *testing.T) {
	t.Parallel()
	m, g := moduleFixture(t, testModulePrivatePolicy)
	org, binding := g.Profile.OrganizationID.String(), g.Binding.ID.String()
	credential := org + ":" + binding + ":session"
	handler := moduleProtocol(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v2/organizations/"+org+"/compute/execute/"+binding+testModuleAddr+"1.2.0/module.zip", r.RequestURI)
		require.Empty(t, r.URL.RawQuery)
		require.Equal(t, "session", r.Header.Get("Coder-Session-Token"))
		require.Empty(t, r.Header.Get("Authorization"))
		require.Empty(t, r.Header.Get("Cookie"))
		w.WriteHeader(204)
	}), m.hosts)
	req := httptest.NewRequest(http.MethodGet, "https://modules.example.org/.well-known/terraform.json", nil)
	serve := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	require.JSONEq(t, `{"modules.v1":"/v1/modules/"}`, serve().Body.String())
	req = httptest.NewRequest(http.MethodGet, "https://modules.example.org"+testModuleAddr+"1.2.0/module.zip?coder_session_token=other", nil)
	req.Header.Set("Cookie", "coder_session_token=other")
	require.Equal(t, 401, serve().Code)
	req.Header.Set("Authorization", "Bearer "+credential)
	require.Equal(t, 204, serve().Code)
	req.SetBasicAuth("terraform", credential)
	require.Equal(t, 204, serve().Code)
}

func TestScanModuleSource(t *testing.T) {
	t.Parallel()
	suggested, err := ScanModuleSource("registry.terraform.io/ops/network/aws", "1.2.0", testModuleHost)
	require.NoError(t, err)
	require.Equal(t, "modules.example.org/ops/network/aws", suggested)
	for _, source := range []string{
		"ops/network/AWS",
		"registry-.example.org/ops/network/aws",
		"ops/network/aws//modules/helper",
		"git::https://other.example.org/network.git",
		"github.com/ops/network/aws",
		"../local",
	} {
		_, err = ScanModuleSource(source, "1.2.0", testModuleHost)
		if err == nil {
			t.Errorf("unexpectedly accepted %s", source)
		}
	}
}
