package forkcompute

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/coder/safedial"
)

const (
	moduleType   = "terraform-modules/v1"
	moduleRead   = "module.read"
	modulePrefix = "v1/modules/"
)

var (
	moduleHost      = regexp.MustCompile(`^([a-z0-9][a-z0-9-]{0,62}\.)+[a-z][a-z0-9-]{0,62}$`)
	modulePart      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
	moduleVersion   = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)
	errModulePolicy = errors.New("invalid module registry policy")
)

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
		!moduleHost.MatchString(cfg.Host) || !slices.Contains(m.hosts, cfg.Host) || cfg.Quota < 1 {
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
			if !moduleHost.MatchString(up.Registry) || len(up.Namespaces) == 0 || len(up.Origins) == 0 {
				return cfg, errModulePolicy
			}
			for _, ns := range up.Namespaces {
				if !modulePart.MatchString(ns) || namespaces[ns] {
					return cfg, errModulePolicy
				}
				namespaces[ns] = true
			}
			for _, origin := range up.Origins {
				host, ok := strings.CutPrefix(origin, "https://")
				if !ok || !moduleHost.MatchString(host) {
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
	parts := strings.Split(source, "/")
	if len(parts) == 4 && moduleHost.MatchString(parts[0]) && parts[0] != "github.com" && parts[0] != "bitbucket.org" {
		parts = parts[1:]
	}
	if !moduleHost.MatchString(host) || len(parts) != 3 || !moduleVersion.MatchString(version) {
		return "", errors.New("unsupported module source or version")
	}
	for _, p := range parts {
		if !modulePart.MatchString(p) {
			return "", errors.New("unsupported module source")
		}
	}
	return host + "/" + strings.Join(parts, "/"), nil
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

func (cfg modulePolicy) validRef(address, version string) bool {
	source, err := ScanModuleSource(address, version, cfg.Host)
	return err == nil && source == cfg.Host+"/"+address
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
	if b.Operation != moduleRead || !cfg.validRef(address, version) || (cfg.Policy == "pull-through" && !allowed) {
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
	return Observation{Health: "healthy", ObservedAt: time.Now(), Usage: &store.used}, nil
}

// ModuleProtocol dedicates configured hosts to Terraform. The pool supplies
// a bearer credential for Terraform and the same password via .netrc for
// go-getter. Every request, including the ZIP fetch, goes through API RBAC.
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
		req.Header.Set("Coder-Session-Token", session)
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
	if admin {
		var ref string
		operation, ref, _ = strings.Cut(g.Path, "/")
		address, version, _ = strings.Cut(ref, "@")
		if operation == "render" && cfg.validateRead(Binding{Operation: moduleRead, Scope: ref}) == nil {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = fmt.Fprintf(w, "module \"example\" {\n  source  = %q\n  version = %q\n}\n", cfg.Host+"/"+address, version)
			return
		}
		if cfg.Policy != "private" || !cfg.validRef(address, version) {
			http.Error(w, "invalid private module", http.StatusBadRequest)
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
	defer store.lock.Close()
	key := address + "@" + version
	if admin {
		store.manage(w, r, operation, key)
		return
	}
	if err := store.resolve(r.Context(), m.client, address, version); err != nil {
		if errors.Is(err, errModuleMissing) {
			http.Error(w, "missing module "+key, http.StatusNotFound)
		} else if errors.Is(err, errModuleNested) {
			http.Error(w, errModuleNested.Error(), http.StatusBadGateway)
		} else {
			http.Error(w, "module unavailable or rejected", http.StatusBadGateway)
		}
		return
	}
	switch operation {
	case "versions":
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"modules":[{"versions":[{"version":%q}]}]}`, version)
	case "download":
		w.Header().Set("X-Terraform-Get", "https://"+cfg.Host+"/"+modulePrefix+address+"/"+version+"/module.zip")
		w.WriteHeader(http.StatusNoContent)
	case "archive":
		store.serve(w, key)
	}
}
