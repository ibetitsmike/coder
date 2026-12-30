package chatd

// This file holds the safety pause of the fork-runaway-guard experiment. A
// paused chat has the status error and a last error of the kind safety_pause.
// Only the user ends the pause. Everything else that is sent waits in the
// queue. The row in chat_safety_pauses only holds the details.
//
// The API key decides whether the user sent a message, because the API stamps
// every request as the user's. This stops accidents, not an attacker: a script
// can make itself a key like the one that coder login makes.

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
)

// forkMobileAppRedirectURIs are the OAuth2 redirect URIs of the iOS and the
// Android app in github.com/ibetitsmike/coder-mobile. Another OAuth2 app, such
// as an MCP client, can be an agent, so it counts as a script.
var forkMobileAppRedirectURIs = []string{
	"coder-ios://oauth2/callback",
	"com.coder.mobile://oauth2/callback",
}

const (
	safetyPauseHeld = "This chat is paused because it repeated the same tool calls. Only the user can continue it, " +
		"with a message from the web page or the mobile app. This message waits in the queue until then."
	safetyPauseUnknownSender = "The server could not tell whether the user sent this message, so it does not continue the chat. "
)

// ErrChatSafetyPaused means that only the user can do this to a paused chat, or
// that it has to wait until the user continues the chat.
var ErrChatSafetyPaused = xerrors.New("the chat is paused because it repeated the same tool calls")

// safetyAction is what a request does to a paused chat.
type safetyAction string

const (
	safetySend    safetyAction = "send"
	safetyPromote safetyAction = "promote"
	safetyEdit    safetyAction = "edit"
	safetyClear   safetyAction = "clear"
	// The compact route sets no sender key, so a paused chat refuses it for
	// everyone. The user continues the chat first.
	safetyCompact safetyAction = "compact"
)

// safetyEndReasons has the end reason of each action that ends a pause.
var safetyEndReasons = map[safetyAction]string{
	safetySend: "continued", safetyPromote: "continued", safetyEdit: "edited", safetyClear: "cleared",
}

// forkSenderKey is the context key of the API key of a request.
type forkSenderKey struct{}

// ForkWithSenderKey returns ctx with the API key of the request that it serves.
// A message without one comes from the server or an agent.
func ForkWithSenderKey(ctx context.Context, key database.APIKey) context.Context {
	return context.WithValue(ctx, forkSenderKey{}, key)
}

// safetyGate applies the pause to one request.
type safetyGate struct {
	server *Server
	// byUser is set when the user sent the request, and unknown when that
	// could not be found out.
	byUser, unknown bool
	// paused is set in the transaction.
	paused bool
}

// newSafetyGate finds out who sent the request on ctx. It runs before the
// transaction, because a failed query would end that and lose the message.
func (p *Server) newSafetyGate(ctx context.Context) *safetyGate {
	gate := &safetyGate{server: p}
	key, ok := ctx.Value(forkSenderKey{}).(database.APIKey)
	if p.runawayGuard == nil || !ok {
		return gate
	}
	byUser, err := p.isUserKey(ctx, key)
	if err != nil {
		p.logger.Warn(ctx, "check who sent a chat request", slog.F("api_key_id", key.ID), slog.Error(err))
	}
	gate.byUser, gate.unknown = byUser, err != nil
	return gate
}

// isUserKey reports whether key is from a login of the user. The keys of a
// workspace and of a plugin have the login type of their owner, but a name.
func (p *Server) isUserKey(ctx context.Context, key database.APIKey) (bool, error) {
	switch key.LoginType {
	case database.LoginTypePassword, database.LoginTypeGithub, database.LoginTypeOIDC:
		return key.TokenName == "", nil
	case database.LoginTypeToken:
		return false, nil
	case database.LoginTypeOAuth2ProviderApp:
		//nolint:gocritic // Users cannot read the OAuth2 app of a key.
		ctx = dbauthz.AsSystemOAuth2(ctx)
		token, err := p.db.GetOAuth2ProviderAppTokenByAPIKeyID(ctx, key.ID)
		if err != nil {
			return false, xerrors.Errorf("get OAuth2 token: %w", err)
		}
		app, err := p.db.GetOAuth2ProviderAppByID(ctx, token.AppID)
		if err != nil {
			return false, xerrors.Errorf("get OAuth2 app: %w", err)
		}
		return len(app.RedirectUris) > 0 && !slices.ContainsFunc(app.RedirectUris, func(uri string) bool {
			return !slices.Contains(forkMobileAppRedirectURIs, uri)
		}), nil
	default:
		return false, xerrors.Errorf("unknown login type %q", key.LoginType)
	}
}

// chatSafetyPaused reports whether chat is in the safety pause. The user cannot
// message a workflow step, so nothing holds one.
func chatSafetyPaused(chat database.Chat) bool {
	var lastError codersdk.ChatError
	return chat.Status == database.ChatStatusError && !chat.Archived && !IsWorkflowStepChat(chat) &&
		json.Unmarshal(chat.LastError.RawMessage, &lastError) == nil && lastError.Kind == codersdk.ChatErrorKindSafetyPause
}

// safetyPaused is chatSafetyPaused, and false with the experiment off.
func (p *Server) safetyPaused(chat database.Chat) bool {
	return p.runawayGuard != nil && chatSafetyPaused(chat)
}

// updateChat is Server.updateChat for a request that does action. It refuses
// what a paused chat does not allow, and closes the row of a pause that ended.
// A send that only waits passes, see hold.
func (g *safetyGate) updateChat(ctx context.Context, chatID uuid.UUID, action safetyAction, transition func(*chatstate.Tx, database.Store, *chatstate.ChatSnapshot) error) (database.Chat, error) {
	return g.server.updateChat(ctx, chatID, func(tx *chatstate.Tx, store database.Store, snapshot *chatstate.ChatSnapshot) error {
		g.paused = g.server.safetyPaused(snapshot.Chat)
		if g.paused && !g.byUser && action != safetySend {
			return ErrChatSafetyPaused
		}
		if err := transition(tx, store, snapshot); err != nil || !g.paused || g.hold() {
			return err
		}
		chat, err := store.GetChatByID(ctx, chatID)
		if err != nil {
			return xerrors.Errorf("reload chat: %w", err)
		}
		if chat.Status == database.ChatStatusError {
			// A queued message under edit still holds the message back.
			return nil
		}
		fdb, err := forkdb.From(store)
		if err != nil {
			return xerrors.Errorf("fork queries: %w", err)
		}
		//nolint:gocritic // chatd records its own bookkeeping rows.
		if err := fdb.EndChatSafetyPause(dbauthz.AsChatd(ctx), forkdb.EndChatSafetyPauseParams{ChatID: chatID, EndReason: safetyEndReasons[action]}); err != nil {
			return xerrors.Errorf("end safety pause: %w", err)
		}
		return nil
	})
}

// hold reports whether the message has to wait in the queue.
func (g *safetyGate) hold() bool { return g.paused && !g.byUser }

// busyBehavior returns the lane of the message. One that ends the pause is
// delivered with the steer messages that waited, not after them.
func (g *safetyGate) busyBehavior(requested chatstate.BusyBehavior) chatstate.BusyBehavior {
	if g.paused && g.byUser {
		return chatstate.BusyBehaviorSteer
	}
	return requested
}

// warnings tells the sender of a message why it waits.
func (g *safetyGate) warnings() []string {
	switch {
	case !g.hold():
		return nil
	case g.unknown:
		return []string{safetyPauseUnknownSender + safetyPauseHeld}
	default:
		return []string{safetyPauseHeld}
	}
}
