package forkcompute

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
)

// NewGit loads one operator-pinned OpenStorage v0.20.0 authority per
// organization. A malformed or shared authority disables Git grants.
func NewGit() Adapter {
	return newGit(os.Getenv("CODER_FORK_GIT_DEPLOYMENTS"))
}

func newGit(config string) *gitAdapter {
	return &gitAdapter{
		deployments: gitDeployments(config),
		client: http.Client{
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

type gitAdapter struct {
	deployments map[uuid.UUID]gitDeployment
	client      http.Client
}

type gitDeployment struct {
	OrganizationID uuid.UUID `json:"organization_id"`
	Endpoint       string    `json:"endpoint"`
	Issuer         string    `json:"issuer"`
	KeyFile        string    `json:"key_file"`
	signer         jose.Signer
}

func gitDeployments(raw string) map[uuid.UUID]gitDeployment {
	var configs []gitDeployment
	if Decode([]byte(raw), &configs) != nil {
		return nil
	}
	deployments := make(map[uuid.UUID]gitDeployment)
	endpoints := make(map[string]bool)
	keys := make(map[string]bool)
	for _, d := range configs {
		u, err := url.Parse(d.Endpoint)
		if err != nil || u.Hostname() == "" || d.Endpoint != "https://"+strings.ToLower(u.Host) ||
			strings.HasSuffix(u.Hostname(), ".") || strings.HasSuffix(u.Host, ":") || u.Port() == "443" || strings.HasPrefix(u.Port(), "0") {
			return nil
		}
		if _, exists := deployments[d.OrganizationID]; exists || d.OrganizationID == uuid.Nil || d.Issuer == "" || endpoints[d.Endpoint] {
			return nil
		}
		if !filepath.IsAbs(d.KeyFile) || filepath.Clean(d.KeyFile) != d.KeyFile {
			return nil
		}
		data, err := os.ReadFile(d.KeyFile)
		if err != nil {
			return nil
		}
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
			return nil
		}
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		key, ok := parsed.(*ecdsa.PrivateKey)
		if err != nil || !ok || key.Curve != elliptic.P256() {
			return nil
		}
		public, err := key.PublicKey.Bytes()
		if err != nil || keys[string(public)] {
			return nil
		}
		d.signer, err = jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, (&jose.SignerOptions{}).WithType("JWT"))
		if err != nil {
			return nil
		}
		deployments[d.OrganizationID] = d
		endpoints[d.Endpoint] = true
		keys[string(public)] = true
	}
	return deployments
}

func (*gitAdapter) Type() string         { return "git/v1" }
func (*gitAdapter) Operations() []string { return []string{"clone", "push"} }

func (a *gitAdapter) ValidateProfile(p Profile) error {
	var cfg struct {
		Endpoint string `json:"endpoint"`
	}
	d, ok := a.deployments[p.OrganizationID]
	if !ok || p.Type != a.Type() || Decode(p.Settings, &cfg) != nil || cfg.Endpoint != d.Endpoint {
		return errors.New("unapproved OpenStorage deployment")
	}
	return nil
}

type gitRepository struct {
	Name         string   `json:"name"`
	PushBranches []string `json:"push_branches"`
}

var gitSegment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

type gitRepositories map[string]gitRepository

func (a *gitAdapter) repositories(p Profile, i Instance) (gitRepositories, error) {
	if err := a.ValidateProfile(p); err != nil {
		return nil, err
	}
	var cfg struct {
		Repositories []gitRepository `json:"repositories"`
	}
	if i.OrganizationID != p.OrganizationID || Decode(i.Settings, &cfg) != nil || len(cfg.Repositories) == 0 {
		return nil, errors.New("invalid Git instance")
	}
	repos := make(gitRepositories)
	for _, repo := range cfg.Repositories {
		// Avoid confusing a name with OpenStorage's org sentinel or a repo_ ID.
		if _, exists := repos[repo.Name]; exists || repo.Name == "org" || strings.HasPrefix(repo.Name, "repo_") || !gitSegment.MatchString(repo.Name) || strings.Contains(repo.Name, "..") {
			return nil, errors.New("invalid Git repository name")
		}
		for _, branch := range repo.PushBranches {
			for part := range strings.SplitSeq(branch, "/") {
				if !gitSegment.MatchString(part) || strings.Contains(part, "..") || strings.HasSuffix(part, ".lock") || strings.HasSuffix(part, ".") {
					return nil, errors.New("expected an exact Git branch name")
				}
			}
		}
		repos[repo.Name] = repo
	}
	return repos, nil
}

func (a *gitAdapter) ValidateInstance(p Profile, i Instance) error {
	_, err := a.repositories(p, i)
	return err
}

func (a *gitAdapter) ValidateBinding(p Profile, i Instance, b Delegation) error {
	repos, err := a.repositories(p, i)
	if err != nil {
		return err
	}
	return repos.validate(b.Binding)
}

func (repos gitRepositories) validate(b Binding) error {
	name, branch, hasBranch := strings.Cut(b.Scope, "@")
	repo, ok := repos[name]
	if ok && ((b.Operation == "clone" && !hasBranch) || (b.Operation == "push" && slices.Contains(repo.PushBranches, branch))) {
		return nil
	}
	return errors.New("Git operation or repository scope not allowed")
}

type gitClaims struct {
	Issuer   string   `json:"iss"`
	Subject  string   `json:"sub"`
	Repo     string   `json:"repo"`
	Scopes   []string `json:"scopes"`
	IssuedAt int64    `json:"iat"`
	Expires  int64    `json:"exp"`
	Refs     [][2]any `json:"refs,omitempty"`
}

func (d gitDeployment) sign(repo, scope, subject, branch string, expiry time.Time) (string, error) {
	now := time.Now()
	expires := now.Add(time.Minute)
	if expiry.Before(expires) {
		expires = expiry
	}
	if expires.Unix() <= now.Unix() {
		return "", errors.New("Git binding expired")
	}
	claims := gitClaims{
		Issuer: d.Issuer, Subject: subject, Repo: repo, Scopes: []string{scope},
		IssuedAt: now.Unix(), Expires: expires.Unix(),
	}
	if scope == "git:write" {
		// OpenStorage applies the first matching rule and allows unmatched refs.
		claims.Refs = [][2]any{
			{"refs/heads/" + branch, []string{"no-force-push"}},
			{"*", []string{"no-push"}},
		}
	}
	return jwt.Signed(d.signer).Claims(claims).Serialize()
}

type gitRequest struct {
	method, path string
	repo, scope  string
	body         []byte
}

func (a *gitAdapter) doSigned(ctx context.Context, d gitDeployment, in gitRequest, out any) (int, error) {
	token, err := d.sign(in.repo, in.scope, "coder", "", time.Now().Add(time.Minute))
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, in.method, d.Endpoint+in.path, bytes.NewReader(in.body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := a.client.Do(req)
	if err != nil {
		return 0, errors.New("OpenStorage unreachable")
	}
	defer res.Body.Close()
	if json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(out) != nil {
		return 0, errors.New("invalid OpenStorage response")
	}
	return res.StatusCode, nil
}

func (a *gitAdapter) Probe(ctx context.Context, p Profile, i Instance) (Observation, error) {
	if err := a.ValidateInstance(p, i); err != nil {
		return Observation{}, err
	}
	var meta struct {
		IPs *struct{} `json:"ips"`
	}
	status, err := a.doSigned(ctx, a.deployments[p.OrganizationID], gitRequest{
		method: http.MethodGet, path: "/api/meta", repo: "org", scope: "org:read",
	}, &meta)
	if err != nil {
		return Observation{}, err
	}
	if status != http.StatusOK || meta.IPs == nil {
		return Observation{}, errors.New("unexpected OpenStorage metadata")
	}
	return Observation{Health: "healthy"}, nil
}

func (a *gitAdapter) createRepository(ctx context.Context, d gitDeployment, repository string) error {
	body, _ := json.Marshal(map[string]string{"repo_name": repository})
	var response struct {
		RepoName string `json:"repo_name"`
	}
	status, err := a.doSigned(ctx, d, gitRequest{
		method: http.MethodPost, path: "/api/v1/repos", repo: repository, scope: "repo:write", body: body,
	}, &response)
	if err != nil {
		return err
	}
	if (status != http.StatusOK && status != http.StatusCreated) || response.RepoName != repository {
		return errors.New("unexpected OpenStorage repository response")
	}
	return nil
}

func (a *gitAdapter) Execute(w http.ResponseWriter, r *http.Request, g Grant) {
	w.Header().Set("Cache-Control", "no-store")
	repos, err := a.repositories(g.Profile, g.Instance)
	if err != nil || g.Path != "" || r.Method != http.MethodPost {
		http.Error(w, "Git request denied", http.StatusForbidden)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil {
		http.Error(w, "invalid Git request", http.StatusBadRequest)
		return
	}
	d := a.deployments[g.Profile.OrganizationID]
	var response struct {
		URL      string `json:"url"`
		Password string `json:"password,omitempty"`
	}
	if g.Admin {
		var req struct {
			Repository string `json:"repository"`
		}
		if Decode(data, &req) != nil || repos[req.Repository].Name == "" {
			http.Error(w, "invalid Git repository", http.StatusBadRequest)
			return
		}
		if err := a.createRepository(r.Context(), d, req.Repository); err != nil {
			http.Error(w, "repository creation failed", http.StatusBadGateway)
			return
		}
		response.URL = d.Endpoint + "/" + req.Repository + ".git"
	} else {
		name, branch, _ := strings.Cut(g.Binding.Scope, "@")
		var req struct {
			URL string `json:"url"`
		}
		if g.Binding.ID == uuid.Nil || g.Binding.InstanceID != g.Instance.ID || repos.validate(g.Binding) != nil ||
			Decode(data, &req) != nil || req.URL != d.Endpoint+"/"+name+".git" {
			http.Error(w, "Git binding denied", http.StatusForbidden)
			return
		}
		scope := "git:read"
		if g.Binding.Operation == "push" {
			scope = "git:write"
		}
		response.URL = req.URL
		response.Password, err = d.sign(name, scope, g.Binding.ID.String(), branch, g.Binding.ExpiresAt)
		if err != nil {
			http.Error(w, "Git credential denied", http.StatusForbidden)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}
