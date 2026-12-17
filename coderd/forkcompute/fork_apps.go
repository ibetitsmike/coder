package forkcompute

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
	"golang.org/x/xerrors"
)

const (
	staticSite = "static-site/v1"
	serverApp  = "server-app/v1"
)

var (
	errAppConflict = xerrors.New("app generation conflict")
	errAppInput    = xerrors.New("invalid release input")
	appSite        = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	appDigest      = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	appCommit      = regexp.MustCompile(`^[a-f0-9]{40}$`)
)

// Targets, site-scoped credentials and builder trust roots are paired by
// the deployment operator. No URL or credential selector comes from a caller.
type appTarget struct {
	OrganizationID uuid.UUID   `json:"organization_id"`
	Site           string      `json:"site"`
	Type           string      `json:"type"`
	Operator       string      `json:"operator"`
	Token          string      `json:"token"`
	Coder          string      `json:"coder"`
	Gateway        string      `json:"gateway"`
	GatewayToken   string      `json:"gateway_token"`
	Builder        string      `json:"builder"`
	BuilderToken   string      `json:"builder_token"`
	BuilderKey     []byte      `json:"builder_key"`
	Repository     string      `json:"repository"`
	Runtime        *appRuntime `json:"runtime"`
}

type appRuntime struct {
	Image      string      `json:"image"`
	Identity   string      `json:"identity"`
	Bindings   []uuid.UUID `json:"bindings"`
	SecretRefs []string    `json:"secret_refs"`
	LogSink    string      `json:"log_sink"`
}

type appsAdapter struct {
	kind    string
	targets map[string]appTarget
	client  *http.Client
}

// NewApps registers the external deploy protocols. Unconfigured sites fail closed.
func NewApps() []Adapter {
	targets := make(map[string]appTarget)
	var config []appTarget
	if path := os.Getenv("CODER_COMPUTE_APPS_CONFIG"); path != "" {
		data, err := os.ReadFile(path)
		if err == nil && Decode(data, &config) == nil {
			for _, t := range config {
				if _, dup := targets[t.Site]; dup {
					clear(targets)
					break
				}
				targets[t.Site] = t
			}
		}
	}
	client := appClient()
	return []Adapter{&appsAdapter{staticSite, targets, client}, &appsAdapter{serverApp, targets, client}}
}

func appClient() *http.Client {
	return &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (a *appsAdapter) Type() string       { return a.kind }
func (*appsAdapter) Operations() []string { return []string{"app.view", "app.publish", "app.rollback"} }

func appOrigin(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && raw == "https://"+u.Host
}

func separateAppDomains(coder, gateway string) bool {
	domain := func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil || !appOrigin(raw) {
			return ""
		}
		host, err := idna.Lookup.ToASCII(u.Hostname())
		_, ipErr := netip.ParseAddr(host)
		if err != nil || ipErr == nil || host != u.Hostname() || strings.HasSuffix(host, ".") {
			return ""
		}
		d, err := publicsuffix.EffectiveTLDPlusOne(host)
		if err != nil {
			return ""
		}
		return d
	}
	c, g := domain(coder), domain(gateway)
	return c != "" && g != "" && c != g
}

func (a *appsAdapter) target(p Profile) (appTarget, error) {
	var settings struct {
		Site string `json:"site"`
	}
	if Decode(p.Settings, &settings) != nil || !appSite.MatchString(settings.Site) {
		return appTarget{}, xerrors.New("expected site slug")
	}
	t := a.targets[settings.Site]
	if p.OrganizationID == uuid.Nil || p.OrganizationID != t.OrganizationID || t.Type != a.kind || p.Type != a.kind ||
		!appOrigin(t.Operator) || t.Token == "" || !separateAppDomains(t.Coder, t.Gateway) ||
		len(t.GatewayToken) < 32 || t.Token == t.GatewayToken {
		return appTarget{}, xerrors.New("unconfigured app target")
	}
	if a.kind == serverApp && (!appOrigin(t.Builder) || t.BuilderToken == "" ||
		t.BuilderToken == t.GatewayToken || t.BuilderToken == t.Token ||
		len(t.BuilderKey) != ed25519.PublicKeySize || t.Repository == "" || t.Runtime == nil ||
		t.Runtime.Image == "" || t.Runtime.Identity == "" || t.Runtime.LogSink == "") {
		return appTarget{}, xerrors.New("unconfigured builder or runtime")
	}
	return t, nil
}

func (a *appsAdapter) ValidateProfile(p Profile) error {
	_, err := a.target(p)
	return err
}

func (a *appsAdapter) ValidateInstance(p Profile, i Instance) error {
	if i.OrganizationID != p.OrganizationID || Decode(i.Settings, &struct{}{}) != nil {
		return xerrors.New("instance requires empty settings")
	}
	return a.ValidateProfile(p)
}

func (a *appsAdapter) ValidateBinding(p Profile, i Instance, b Delegation) error {
	t, err := a.target(p)
	if err != nil || i.OrganizationID != p.OrganizationID || b.Scope != t.Site {
		return xerrors.New("binding must name this site")
	}
	switch b.Operation {
	case "app.publish", "app.rollback":
		return nil
	case "app.view":
		if u, err := uuid.Parse(b.Consumer); b.TaskID == uuid.Nil && err == nil && u != uuid.Nil && u.String() == b.Consumer {
			return nil
		}
	}
	return xerrors.New("unsupported app operation or viewer")
}

type appStatus struct {
	Revision   string `json:"revision"`
	Generation int64  `json:"generation"`
	Healthy    bool   `json:"healthy"`
	Private    bool   `json:"private"`
	Usage      *int64 `json:"usage,omitempty"`
	Cost       *int64 `json:"cost,omitempty"`
}

func (t appTarget) endpoint(i Instance) string {
	return t.Operator + "/v1/sites/" + t.Site + "/" + t.OrganizationID.String() + "/" + i.ID.String() + "/"
}

func appPost(ctx context.Context, c *http.Client, endpoint, token string, in, out any) error {
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return errAppConflict
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || resp.StatusCode != http.StatusOK || len(data) > 65536 || Decode(data, out) != nil {
		return xerrors.New("invalid app service response")
	}
	return nil
}

func (a *appsAdapter) Probe(ctx context.Context, p Profile, i Instance) (Observation, error) {
	t, err := a.target(p)
	if err != nil {
		return Observation{}, err
	}
	s, err := a.status(ctx, t, i)
	if err != nil || !s.Healthy {
		return Observation{}, xerrors.New("app is not healthy")
	}
	return Observation{ObservedAt: time.Now(), Health: "healthy", Usage: s.Usage, Cost: s.Cost}, nil
}

func (a *appsAdapter) status(ctx context.Context, t appTarget, i Instance) (appStatus, error) {
	var s appStatus
	if i.OrganizationID != t.OrganizationID || i.ID == uuid.Nil ||
		appPost(ctx, a.client, t.endpoint(i)+"status", t.Token, struct{}{}, &s) != nil ||
		!s.Private || !appDigest.MatchString(s.Revision) || s.Generation < 1 {
		return appStatus{}, xerrors.New("invalid app status")
	}
	return s, nil
}

type appBuild struct {
	OrganizationID uuid.UUID `json:"organization_id"`
	InstanceID     uuid.UUID `json:"instance_id"`
	Site           string    `json:"site"`
	Repository     string    `json:"repository"`
	Commit         string    `json:"commit"`
	Image          string    `json:"image"`
}

type appStage struct {
	Revision  string      `json:"revision"`
	Bundle    []byte      `json:"bundle,omitempty"`
	Runtime   *appRuntime `json:"runtime,omitempty"`
	Build     *appBuild   `json:"build,omitempty"`
	Signature []byte      `json:"signature,omitempty"`
}

type appRelease struct {
	Expected *int64 `json:"expected_generation"`
	Bundle   []byte `json:"bundle"`
	Commit   string `json:"commit"`
	Revision string `json:"revision"`
}

func (a *appsAdapter) stage(ctx context.Context, t appTarget, i Instance, r appRelease) (string, error) {
	var stage appStage
	if a.kind == staticSite {
		if len(r.Bundle) == 0 || r.Commit != "" {
			return "", errAppInput
		}
		stage.Bundle = r.Bundle
		stage.Revision = fmt.Sprintf("sha256:%x", sha256.Sum256(r.Bundle))
	} else {
		if !appCommit.MatchString(r.Commit) || len(r.Bundle) != 0 {
			return "", errAppInput
		}
		build := appBuild{t.OrganizationID, i.ID, t.Site, t.Repository, r.Commit, t.Runtime.Image}
		var result struct {
			Digest    string `json:"digest"`
			Signature []byte `json:"signature"`
		}
		if appPost(ctx, a.client, t.Builder+"/v1/build", t.BuilderToken, build, &result) != nil || !appDigest.MatchString(result.Digest) {
			return "", xerrors.New("build unavailable")
		}
		payload, err := json.Marshal(build)
		if err != nil || !ed25519.Verify(t.BuilderKey, append(payload, []byte("\n"+result.Digest)...), result.Signature) {
			return "", xerrors.New("invalid build attestation")
		}
		stage = appStage{Revision: result.Digest, Runtime: t.Runtime, Build: &build, Signature: result.Signature}
	}
	var staged appStatus
	if appPost(ctx, a.client, t.endpoint(i)+"stage", t.Token, stage, &staged) != nil || !staged.Private || staged.Revision != stage.Revision {
		return "", xerrors.New("private staging failed")
	}
	return staged.Revision, nil
}

func (a *appsAdapter) Execute(w http.ResponseWriter, r *http.Request, g Grant) {
	w.Header().Set("Cache-Control", "no-store")
	t, err := a.target(g.Profile)
	if err != nil || g.Instance.OrganizationID != t.OrganizationID || g.Instance.ID == uuid.Nil ||
		(!g.Admin && (g.Binding.InstanceID != g.Instance.ID || a.ValidateBinding(g.Profile, g.Instance, Delegation{Binding: g.Binding}) != nil)) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if g.Path == "login" && r.Method == http.MethodGet && !g.Admin && g.Binding.Operation == "app.view" && g.Binding.Consumer == g.UserID.String() {
		appLogin(w, r, g, t)
		return
	}
	if r.Method != http.MethodPost || (g.Admin && g.Path != "status") || (!g.Admin && g.Binding.Operation != "app."+g.Path) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	var status appStatus
	endpoint := t.endpoint(g.Instance)
	ctx := r.Context()
	switch g.Path {
	case "status":
		status, err = a.status(ctx, t, g.Instance)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
	case "publish", "rollback":
		var release appRelease
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<20))
		if err != nil || Decode(data, &release) != nil || release.Expected == nil || *release.Expected < 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		revision := release.Revision
		if g.Path == "publish" && revision == "" {
			revision, err = a.stage(ctx, t, g.Instance, release)
			if xerrors.Is(err, errAppInput) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
		} else if g.Path != "rollback" || !appDigest.MatchString(revision) || release.Commit != "" || len(release.Bundle) != 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if appPost(ctx, a.client, endpoint+"probe", t.Token, map[string]string{"revision": revision}, &status) != nil ||
			!status.Private || !status.Healthy || status.Revision != revision {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		promotion := struct {
			Revision string `json:"revision"`
			Expected int64  `json:"expected_generation"`
			Rollback bool   `json:"rollback"`
		}{revision, *release.Expected, g.Path == "rollback"}
		status = appStatus{}
		err = appPost(ctx, a.client, endpoint+"promote", t.Token, promotion, &status)
		if xerrors.Is(err, errAppConflict) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if err != nil || !status.Private || !status.Healthy || status.Revision != revision || status.Generation != *release.Expected+1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
	default:
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(status)
}
