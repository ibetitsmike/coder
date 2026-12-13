package forkcompute

import (
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/xerrors"
)

const (
	appCookie      = "__Host-app-session"
	appLoginCookie = "__Host-app-login"
)

// AppGatewayConfig is the per-site configuration of an independent gateway.
type AppGatewayConfig struct {
	OrganizationID uuid.UUID `json:"organization_id"`
	InstanceID     uuid.UUID `json:"instance_id"`
	Coder          string    `json:"coder"`
	Gateway        string    `json:"gateway"`
	GatewayToken   string    `json:"gateway_token"`
	PrivateOrigin  string    `json:"private_origin"`
}

type appGatewayHandler struct {
	AppGatewayConfig
	client *http.Client
	origin *httputil.ReverseProxy
}

// NewAppGateway serves one app on its own domain, behind TLS termination.
// The private origin must accept traffic only from this gateway.
func NewAppGateway(c AppGatewayConfig) (http.Handler, error) {
	if !separateAppDomains(c.Coder, c.Gateway) || !appOrigin(c.PrivateOrigin) || c.PrivateOrigin == c.Coder || c.PrivateOrigin == c.Gateway ||
		c.OrganizationID == uuid.Nil || c.InstanceID == uuid.Nil || len(c.GatewayToken) < 32 {
		return nil, xerrors.New("invalid gateway settings")
	}
	origin, err := url.Parse(c.PrivateOrigin)
	if err != nil {
		return nil, err
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(origin)
			r.Out.Header.Del("Cookie")
			r.Out.Header.Del("Authorization")
			r.Out.Header.Del("Coder-Session-Token")
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			resp.Header.Set("Cache-Control", "private, no-store")
			return nil
		},
	}
	return &appGatewayHandler{c, appClient(), proxy}, nil
}

func setAppCookie(w http.ResponseWriter, name, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: age, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

func (g *appGatewayHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if "https://"+r.Host != g.Gateway || r.Header.Get("Service-Worker") != "" || r.Header.Get("Upgrade") != "" ||
		(r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("Origin") != g.Gateway) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/_coder/login/"); ok && r.Method == http.MethodGet {
		binding, err := uuid.Parse(id)
		if err != nil || binding == uuid.Nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		verifier := appNonce()
		setAppCookie(w, appLoginCookie, binding.String()+"."+verifier, 300)
		query := url.Values{"challenge": {appChallenge(verifier)}, "state": {appChallenge("state:" + verifier)}}
		http.Redirect(w, r, g.Coder+"/api/v2/organizations/"+g.OrganizationID.String()+"/compute/execute/"+binding.String()+"/login?"+query.Encode(), http.StatusSeeOther)
		return
	}
	callback := r.URL.Path == appCallback
	name, action := appCookie, "authorize"
	if callback {
		name, action = appLoginCookie, "exchange"
	}
	cookie, err := r.Cookie(name)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	id, token, ok := strings.Cut(cookie.Value, ".")
	binding, err := uuid.Parse(id)
	if !ok || err != nil || len(token) != 43 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	input := appAuthorization{InstanceID: g.InstanceID, Ticket: token}
	if callback {
		if r.Method != http.MethodGet || r.URL.Query().Get("state") != appChallenge("state:"+token) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		input.Verifier = token
		input.Ticket = r.URL.Query().Get("code")
	}
	endpoint := g.Coder + "/api/v2/compute/gateway/" + g.OrganizationID.String() + "/" + binding.String() + "/" + action
	var result appSession
	if appPost(r.Context(), g.client, endpoint, g.GatewayToken, input, &result) != nil || !result.Authorized {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if callback {
		if len(result.Token) != 43 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		setAppCookie(w, appLoginCookie, "", -1)
		setAppCookie(w, appCookie, binding.String()+"."+result.Token, int(appSessionTTL.Seconds()))
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	g.origin.ServeHTTP(w, r)
}
