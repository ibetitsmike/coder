package forkcompute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/forkcompute/moduleref"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/safedial"
)

const (
	moduleType   = "terraform-modules/v1"
	moduleRead   = "module.read"
	modulePrefix = "v1/modules/"
)

var errModulePolicy = errors.New("invalid module registry policy")

type moduleRegistry struct {
	dir    string
	hosts  []string
	client *http.Client
}

type modulePolicy struct {
	Host      string           `json:"host"`
	Policy    string           `json:"policy"`
	Quota     int64            `json:"quota_bytes"`
	Retention int              `json:"retention_days"`
	Upstreams []moduleUpstream `json:"upstreams,omitempty"`
}

type moduleUpstream struct {
	Registry   string   `json:"registry"`
	Namespaces []string `json:"namespaces"`
	Origins    []string `json:"download_origins"`
}

// NewModules configures the built-in module registry. Without dedicated
// deployment hosts and storage, no profiles can be activated.
func NewModules() Adapter {
	return &moduleRegistry{
		dir:    os.Getenv("CODER_COMPUTE_MODULE_DIR"),
		hosts:  strings.Split(os.Getenv("CODER_COMPUTE_MODULE_HOSTS"), ","),
		client: safedial.NewHTTPClient(&http.Client{Timeout: 15 * time.Second}, safedial.WithRedirectPolicy(safedial.RedirectDeny)),
	}
}

func (*moduleRegistry) Type() string         { return moduleType }
func (*moduleRegistry) Operations() []string { return []string{moduleRead} }

func (m *moduleRegistry) policy(p Profile) (modulePolicy, error) {
	var cfg modulePolicy
	if p.Type != moduleType || !filepath.IsAbs(m.dir) || Decode(p.Settings, &cfg) != nil ||
		!moduleref.ValidHost(cfg.Host) || !slices.Contains(m.hosts, cfg.Host) || cfg.Quota < 1 {
		return cfg, errModulePolicy
	}
	switch cfg.Policy {
	case "private":
		if len(cfg.Upstreams) > 0 || cfg.Retention != 0 {
			return cfg, errModulePolicy
		}
	case "pull-through":
		if len(cfg.Upstreams) == 0 || cfg.Retention < 1 || cfg.Retention > 3650 {
			return cfg, errModulePolicy
		}
		namespaces := map[string]bool{}
		for _, up := range cfg.Upstreams {
			if !moduleref.ValidHost(up.Registry) || len(up.Namespaces) == 0 || len(up.Origins) == 0 {
				return cfg, errModulePolicy
			}
			for _, ns := range up.Namespaces {
				if !moduleref.ValidNamespace(ns) || namespaces[ns] {
					return cfg, errModulePolicy
				}
				namespaces[ns] = true
			}
			for _, origin := range up.Origins {
				host, ok := strings.CutPrefix(origin, "https://")
				if !ok || !moduleref.ValidHost(host) {
					return cfg, errModulePolicy
				}
			}
		}
	default:
		return cfg, errModulePolicy
	}
	return cfg, nil
}

func (m *moduleRegistry) ValidateProfile(p Profile) error {
	_, err := m.policy(p)
	return err
}

func (m *moduleRegistry) ValidateInstance(p Profile, i Instance) error {
	if err := m.ValidateProfile(p); err != nil {
		return err
	}
	return Decode(i.Settings, &struct{}{})
}

// ScanModuleSource suggests a source for the next template version. It does
// not resolve versions, contact registries or approve any content.
func ScanModuleSource(source, version, host string) (string, error) {
	registry, address, _ := strings.Cut(source, "/")
	if moduleref.ValidHost(registry) && registry != "github.com" && registry != "bitbucket.org" {
		source = address
	}
	if !moduleref.ValidHost(host) || !moduleref.Valid(source, version) {
		return "", errors.New("unsupported module source or version")
	}
	return host + "/" + source, nil
}

func (cfg modulePolicy) upstream(address string) (moduleUpstream, bool) {
	ns, _, _ := strings.Cut(address, "/")
	for _, up := range cfg.Upstreams {
		if slices.Contains(up.Namespaces, ns) {
			return up, true
		}
	}
	return moduleUpstream{}, false
}

func (m *moduleRegistry) ValidateBinding(p Profile, _ Instance, b Delegation) error {
	cfg, err := m.policy(p)
	if err != nil {
		return err
	}
	return cfg.validateRead(b.Binding)
}

func (cfg modulePolicy) validateRead(b Binding) error {
	address, version, _ := strings.Cut(b.Scope, "@")
	_, allowed := cfg.upstream(address)
	if b.Operation != moduleRead || !moduleref.Valid(address, version) || (cfg.Policy == "pull-through" && !allowed) {
		return errors.New("expected approved module.read scope namespace/name/provider@x.y.z")
	}
	return nil
}

func (m *moduleRegistry) Probe(ctx context.Context, p Profile, _ Instance) (Observation, error) {
	cfg, err := m.policy(p)
	if err != nil {
		return Observation{}, err
	}
	store, err := m.open(ctx, p, cfg)
	if err != nil {
		return Observation{}, err
	}
	defer store.lock.Close()
	for key, record := range store.records {
		if record.Size == 0 {
			continue
		}
		info, err := os.Stat(store.file(key))
		if err != nil || !info.Mode().IsRegular() || info.Size() != record.Size {
			return Observation{}, errors.New("module archive unavailable")
		}
	}
	return Observation{Health: "healthy", Usage: &store.used}, nil
}

// ModuleProtocol dedicates configured hosts to Terraform. The pool supplies
// a bearer credential for Terraform and the same password via .netrc for
// go-getter. Discovery is public. Module metadata and ZIP requests go
// through API RBAC.
func ModuleProtocol(next http.Handler) http.Handler {
	hosts := strings.Split(os.Getenv("CODER_COMPUTE_MODULE_HOSTS"), ",")
	return moduleProtocol(next, hosts)
}

func moduleProtocol(next http.Handler, hosts []string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "" || !slices.Contains(hosts, r.Host) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "private, no-store")
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/.well-known/terraform.json" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"modules.v1":"/%s"}`, modulePrefix)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/"+modulePrefix) || r.URL.RawPath != "" ||
			strings.Contains(r.URL.Path, "..") || strings.Contains(r.URL.Path, "//") {
			http.NotFound(w, r)
			return
		}
		token, authenticated := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if user, password, ok := r.BasicAuth(); ok && user == "terraform" {
			token, authenticated = password, true
		}
		org, rest, _ := strings.Cut(token, ":")
		binding, session, _ := strings.Cut(rest, ":")
		orgID, orgErr := uuid.Parse(org)
		bindingID, bindingErr := uuid.Parse(binding)
		if !authenticated || orgErr != nil || bindingErr != nil || session == "" {
			http.Error(w, "registry credential required", http.StatusUnauthorized)
			return
		}
		req := r.Clone(r.Context())
		req.Header = make(http.Header)
		req.Header.Set(codersdk.SessionTokenHeader, session)
		req.URL.Path = "/api/v2/organizations/" + orgID.String() + "/compute/execute/" + bindingID.String() + r.URL.Path
		req.URL.RawQuery = ""
		req.RequestURI = req.URL.Path
		next.ServeHTTP(w, req)
	})
}

func (m *moduleRegistry) Execute(w http.ResponseWriter, r *http.Request, g Grant) {
	w.Header().Set("Cache-Control", "private, no-store")
	cfg, err := m.policy(g.Profile)
	if err != nil || g.Profile.OrganizationID != g.Instance.OrganizationID ||
		g.Instance.Profile != g.Profile.Name || g.Instance.Version != g.Profile.Version {
		http.Error(w, "invalid registry", http.StatusForbidden)
		return
	}
	admin := g.Admin && g.Binding.ID == uuid.Nil && r.Method == http.MethodPost
	var operation, address, version string
	var body []byte
	if admin {
		var ref string
		operation, ref, _ = strings.Cut(g.Path, "/")
		address, version, _ = strings.Cut(ref, "@")
		if operation == "render" && cfg.validateRead(Binding{Operation: moduleRead, Scope: ref}) == nil {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = fmt.Fprintf(w, "module \"example\" {\n  source  = %q\n  version = %q\n}\n", cfg.Host+"/"+address, version)
			return
		}
		if cfg.Policy != "private" || !moduleref.Valid(address, version) {
			http.Error(w, "invalid private module", http.StatusBadRequest)
			return
		}
		switch operation {
		case "upload":
			body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, moduleMaxArchive))
			if err != nil {
				http.Error(w, "invalid module body", http.StatusBadRequest)
				return
			}
		case "publish":
			body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
			if err != nil {
				http.Error(w, errModuleDigest.Error(), http.StatusConflict)
				return
			}
		case "review":
		default:
			http.NotFound(w, r)
			return
		}
	} else {
		if r.Host != cfg.Host || r.Method != http.MethodGet || g.Binding.ID == uuid.Nil ||
			g.Binding.InstanceID != g.Instance.ID || cfg.validateRead(g.Binding) != nil {
			http.Error(w, "registry access denied", http.StatusForbidden)
			return
		}
		address, version, _ = strings.Cut(g.Binding.Scope, "@")
		base := modulePrefix + address + "/"
		switch g.Path {
		case base + "versions":
			operation = "versions"
		case base + version + "/download":
			operation = "download"
		case base + version + "/module.zip":
			operation = "archive"
		default:
			http.NotFound(w, r)
			return
		}
	}
	store, err := m.open(r.Context(), g.Profile, cfg)
	if err != nil {
		http.Error(w, "registry unavailable", http.StatusServiceUnavailable)
		return
	}
	key := address + "@" + version
	var archive []byte
	func() {
		defer store.lock.Close()
		if !admin {
			err = store.resolve(r.Context(), m.client, address, version)
			if err != nil {
				return
			}
		}
		switch operation {
		case "upload":
			err = store.put(key, body, moduleRecord{})
		case "publish":
			err = store.publish(key, body)
		case "review", "archive":
			archive, err = store.readArchive(key)
		}
	}()
	if err != nil {
		writeModuleError(w, operation, key, admin, err)
		return
	}
	record := store.records[key]
	switch operation {
	case "upload", "publish":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(record)
	case "versions":
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"modules":[{"versions":[{"version":%q}]}]}`, version)
	case "download":
		w.Header().Set("X-Terraform-Get", "https://"+cfg.Host+"/"+modulePrefix+address+"/"+version+"/module.zip")
		w.WriteHeader(http.StatusNoContent)
	case "review", "archive":
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("X-Module-SHA256", record.SHA256)
		_, _ = w.Write(archive)
	}
}

func writeModuleError(w http.ResponseWriter, operation, key string, admin bool, err error) {
	switch {
	case errors.Is(err, errModuleMissing):
		http.Error(w, "missing module "+key, http.StatusNotFound)
	case errors.Is(err, errModuleIntegrity):
		http.Error(w, errModuleIntegrity.Error(), http.StatusServiceUnavailable)
	case errors.Is(err, errModuleNested):
		status := http.StatusBadGateway
		if admin {
			status = http.StatusConflict
		}
		http.Error(w, errModuleNested.Error(), status)
	case !admin:
		http.Error(w, "module unavailable or rejected", http.StatusBadGateway)
	case errors.Is(err, errModuleRejected):
		http.Error(w, errModuleRejected.Error(), http.StatusConflict)
	case errors.Is(err, errModuleDigest):
		http.Error(w, errModuleDigest.Error(), http.StatusConflict)
	default:
		http.Error(w, operation+" failed", http.StatusServiceUnavailable)
	}
}
