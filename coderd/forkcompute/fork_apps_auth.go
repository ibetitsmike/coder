package forkcompute

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	appCallback   = "/_coder/callback"
	appSessionTTL = 15 * time.Minute
)

// Codes and sessions are intentionally process-local. A replica switch or
// restart requires another login, never a fallback to a workspace cookie.
var appTickets = struct {
	sync.Mutex
	nextGC  time.Time
	entries map[[32]byte]appTicket
}{entries: make(map[[32]byte]appTicket)}

type appTicket struct {
	org, instance, binding, user uuid.UUID
	site, challenge              string
	gateway                      [32]byte
	expires                      time.Time
}

func appNonce() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func appChallenge(s string) string {
	hash := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(hash[:])
}

func saveAppTicket(t appTicket) string {
	appTickets.Lock()
	defer appTickets.Unlock()
	now := time.Now()
	if !now.Before(appTickets.nextGC) {
		maps.DeleteFunc(appTickets.entries, func(_ [32]byte, t appTicket) bool { return !now.Before(t.expires) })
		appTickets.nextGC = now.Add(time.Minute)
	}
	if len(appTickets.entries) >= 10000 {
		return ""
	}
	token := appNonce()
	appTickets.entries[sha256.Sum256([]byte(token))] = t
	return token
}

func appLogin(w http.ResponseWriter, r *http.Request, g Grant, t appTarget) {
	if "https://"+r.Host != t.Coder {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	state := r.URL.Query().Get("state")
	challenge := r.URL.Query().Get("challenge")
	for _, v := range []string{state, challenge} {
		if b, err := base64.RawURLEncoding.Strict().DecodeString(v); err != nil || len(v) != 43 || len(b) != 32 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	code := saveAppTicket(appTicket{
		org: t.OrganizationID, instance: g.Instance.ID, binding: g.Binding.ID, user: g.UserID, site: t.Site,
		gateway: sha256.Sum256([]byte(t.GatewayToken)), challenge: challenge, expires: time.Now().Add(time.Minute),
	})
	if code == "" {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	query := url.Values{"state": {state}, "code": {code}}
	http.Redirect(w, r, t.Gateway+appCallback+"?"+query.Encode(), http.StatusSeeOther)
}

type appAuthorization struct {
	Ticket     string    `json:"ticket"`
	Verifier   string    `json:"verifier,omitempty"`
	InstanceID uuid.UUID `json:"instance_id"`
}

type appSession struct {
	Token      string `json:"token,omitempty"`
	Authorized bool   `json:"authorized"`
}

// AppGateway exchanges a single-use login code or checks an app-only
// session. Resolve must freshly authorize the viewer on this exact binding.
func AppGateway(w http.ResponseWriter, r *http.Request, org, binding uuid.UUID, action string, resolve func(uuid.UUID) (Grant, error)) {
	w.Header().Set("Cache-Control", "no-store")
	var input appAuthorization
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	exchange := action == "exchange"
	secret, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if r.Method != http.MethodPost || (!exchange && action != "authorize") ||
		err != nil || Decode(body, &input) != nil || !bearer {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	key := sha256.Sum256([]byte(input.Ticket))
	gateway := sha256.Sum256([]byte(secret))
	appTickets.Lock()
	t, ok := appTickets.entries[key]
	granted := ok && t.org == org && t.instance == input.InstanceID && t.binding == binding &&
		time.Now().Before(t.expires) && subtle.ConstantTimeCompare(gateway[:], t.gateway[:]) == 1 && exchange == (t.challenge != "")
	if granted && exchange {
		granted = t.challenge == appChallenge(input.Verifier)
		if granted {
			delete(appTickets.entries, key)
		}
	}
	appTickets.Unlock()
	if !granted {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	g, err := resolve(t.user)
	if err != nil || g.Admin || g.UserID != t.user || g.Instance.OrganizationID != org || g.Instance.ID != t.instance ||
		g.Binding.ID != binding || g.Binding.InstanceID != t.instance || g.Binding.Operation != "app.view" ||
		g.Binding.Scope != t.site || g.Binding.Consumer != t.user.String() {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	session := appSession{Authorized: true}
	if exchange {
		t.challenge = ""
		t.expires = time.Now().Add(appSessionTTL)
		session.Token = saveAppTicket(t)
		if session.Token == "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(session)
}
