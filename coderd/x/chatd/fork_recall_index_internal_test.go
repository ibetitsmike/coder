package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/aibridge"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/quartz"
)

const recallTestModel = "embed-1"

// fakeEmbeddings is an OpenAI embeddings endpoint behind AI Gateway. It
// embeds text about boats and any other text in two different directions.
type fakeEmbeddings struct {
	mu       sync.Mutex
	requests int
	texts    []string
	models   []string
	// onRequest, when set, runs before each answer and may fail it with a
	// status.
	onRequest func(request int) int
}

func (f *fakeEmbeddings) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	_, delegated := aibridge.DelegatedAPIKeyIDFromContext(req.Context())
	status := http.StatusOK
	if req.Method != http.MethodPost || req.URL.Path != "/v1/embeddings" || !delegated {
		status = http.StatusTeapot
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	if f.onRequest != nil {
		if failed := f.onRequest(f.requests); failed != 0 {
			status = failed
		}
	}
	type item struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	}
	data := make([]item, 0, len(parsed.Input))
	for i, text := range parsed.Input {
		vector := []float32{2, 0}
		if strings.Contains(text, "boat") {
			vector = []float32{0, 2}
		}
		// Reversed, because the index and not the order counts.
		data = append([]item{{Index: i, Embedding: vector}}, data...)
	}
	if status == http.StatusOK {
		f.texts = append(f.texts, parsed.Input...)
		f.models = append(f.models, parsed.Model)
	}
	encoded, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(encoded))), Request: req}, nil
}

type recallFixture struct {
	*workerTestFixture
	server *Server
	store  database.Store
	fdb    forkdb.Store
	// clock is the indexer's alone. The other loops of the server have timers
	// that would keep it from jumping ahead.
	clock      *quartz.Mock
	embeddings *fakeEmbeddings
	provider   database.AIProvider
}

// newRecallFixture returns an indexer on an authorizing store, so its queries
// run with chatd's permissions only.
func newRecallFixture(t *testing.T) *recallFixture {
	t.Helper()
	f := &recallFixture{workerTestFixture: newWorkerTestFixture(t), clock: quartz.NewMock(t), embeddings: &fakeEmbeddings{}}
	f.clock.Set(dbtime.Now())
	f.store = dbauthz.New(f.db, rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry()), slogtest.Make(t, nil), nil)
	f.server = newInternalTestServer(t, f.store, f.pubsub,
		withInternalTestServerTransportFactory(&aibridgeTestFactory{rt: f.embeddings}),
		withInternalTestServerExperiments(codersdk.Experiments{codersdk.ExperimentForkChatRecall}),
	)
	var err error
	f.fdb, err = forkdb.From(f.db)
	require.NoError(t, err)
	f.provider = dbgen.AIProvider(t, f.db, database.AIProvider{Type: database.AIProviderTypeOpenaiCompat})
	return f
}

func (f *recallFixture) enable(ctx context.Context, t *testing.T, model string) {
	t.Helper()
	_, err := f.fdb.UpsertChatRecallSettings(ctx, forkdb.UpsertChatRecallSettingsParams{
		OrganizationID: f.org.ID,
		AIProviderID:   f.provider.ID,
		EmbeddingModel: model,
	})
	require.NoError(t, err)
}

func (f *recallFixture) chat(t *testing.T, seed database.Chat) database.Chat {
	t.Helper()
	seed.OrganizationID, seed.OwnerID, seed.LastModelConfigID = f.org.ID, f.user.ID, f.model.ID
	return dbgen.Chat(t, f.db, seed)
}

// beginChange moves the snapshot version of a chat like a chatstate
// transition, so the change that follows gets a new history version.
func (f *recallFixture) beginChange(t *testing.T, chatID uuid.UUID) {
	t.Helper()
	_, err := f.sqlDB.ExecContext(t.Context(), "UPDATE chats SET snapshot_version = snapshot_version + 1 WHERE id = $1", chatID)
	require.NoError(t, err)
}

func (f *recallFixture) say(t *testing.T, chatID uuid.UUID, role database.ChatMessageRole, text string) database.ChatMessage {
	t.Helper()
	f.beginChange(t, chatID)
	content, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{codersdk.ChatMessageText(text)})
	require.NoError(t, err)
	return dbgen.ChatMessage(t, f.db, database.ChatMessage{ChatID: chatID, Role: role, Content: content})
}

// index runs one look for due chats after advancing the clock.
func (f *recallFixture) index(ctx context.Context, t *testing.T, after time.Duration) {
	t.Helper()
	f.clock.Advance(after).MustWait(ctx)
	fdb, err := forkdb.From(f.store)
	require.NoError(t, err)
	f.server.indexDueRecallChats(dbauthz.AsChatd(ctx), f.store, fdb, f.clock)
}

// remove takes a chat out of the index, like the API.
func (f *recallFixture) remove(ctx context.Context, t *testing.T, chatID uuid.UUID) {
	t.Helper()
	require.NoError(t, f.fdb.SetChatRecallRemoved(ctx, forkdb.SetChatRecallRemovedParams{ChatID: chatID, Removed: true, Now: f.clock.Now()}))
	require.NoError(t, f.fdb.DeleteChatRecallChunksByChatID(ctx, chatID))
}

func (f *recallFixture) putBack(ctx context.Context, t *testing.T, chatID uuid.UUID) {
	t.Helper()
	require.NoError(t, f.fdb.SetChatRecallRemoved(ctx, forkdb.SetChatRecallRemovedParams{ChatID: chatID, Now: f.clock.Now()}))
}

func (f *recallFixture) chunks(ctx context.Context, t *testing.T, chatID uuid.UUID) []forkdb.ChatRecallChunk {
	t.Helper()
	chunks, err := f.fdb.GetChatRecallChunksByChatID(ctx, chatID)
	require.NoError(t, err)
	return chunks
}

func (f *recallFixture) contents(ctx context.Context, t *testing.T, chatID uuid.UUID) []string {
	t.Helper()
	contents := []string{}
	for _, chunk := range f.chunks(ctx, t, chatID) {
		contents = append(contents, chunk.Content)
	}
	return contents
}

func TestRecallIndexer(t *testing.T) {
	t.Parallel()
	const (
		user      = database.ChatMessageRoleUser
		assistant = database.ChatMessageRoleAssistant
	)
	cats := strings.Repeat("cats ", 90)
	boats := strings.Repeat("boat ", 90)
	line := func(role database.ChatMessageRole, text string) string {
		return "[" + string(role) + "] " + strings.TrimSpace(text)
	}

	t.Run("FollowsTheChat", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newRecallFixture(t)
		chat := f.chat(t, database.Chat{})
		child := f.chat(t, database.Chat{ParentChatID: uuid.NullUUID{UUID: chat.ID, Valid: true}, RootChatID: uuid.NullUUID{UUID: chat.ID, Valid: true}})
		first := f.say(t, chat.ID, user, cats)
		f.say(t, chat.ID, assistant, "Cats it is.")
		f.say(t, child.ID, user, cats)

		f.index(ctx, t, 0)
		require.Zero(t, f.embeddings.requests, "an organization without a setting is not indexed")

		f.enable(ctx, t, recallTestModel)
		f.index(ctx, t, 0)
		require.Equal(t, []string{line(user, cats) + "\n" + line(assistant, "Cats it is.")}, f.contents(ctx, t, chat.ID))
		require.Empty(t, f.chunks(ctx, t, child.ID), "subagent chats are not indexed")
		chunk := f.chunks(ctx, t, chat.ID)[0]
		require.Equal(t, encodeRecallVector([]float32{1, 0}), chunk.Embedding, "stored as a unit vector")
		require.Equal(t, recallTestModel, chunk.EmbeddingModel)

		requests := f.embeddings.requests
		f.index(ctx, t, recallPassInterval)
		require.Equal(t, requests, f.embeddings.requests, "an unchanged chat is not read again")

		// A change waits for the pass interval, then the open excerpt grows
		// and the shift to boats ends it.
		f.say(t, chat.ID, user, "More about cats.")
		edited := f.say(t, chat.ID, user, boats)
		f.index(ctx, t, recallPassInterval)
		want := []string{
			line(user, cats) + "\n" + line(assistant, "Cats it is.") + "\n" + line(user, "More about cats."),
			line(user, boats),
		}
		require.Equal(t, want, f.contents(ctx, t, chat.ID))
		f.say(t, chat.ID, assistant, "A boat, then.")
		f.index(ctx, t, recallPassInterval-time.Second)
		require.Equal(t, want, f.contents(ctx, t, chat.ID), "a busy chat waits between passes")
		f.index(ctx, t, time.Second)
		require.Len(t, f.chunks(ctx, t, chat.ID), 2)

		// An edit deletes the message and those after it, then adds the new
		// one.
		f.beginChange(t, chat.ID)
		require.NoError(t, f.db.SoftDeleteChatMessagesAfterID(ctx, database.SoftDeleteChatMessagesAfterIDParams{ChatID: chat.ID, AfterID: edited.ID - 1}))
		f.say(t, chat.ID, user, "No boats after all.")
		f.index(ctx, t, recallPassInterval)
		require.Equal(t, []string{want[0], line(user, "No boats after all.")}, f.contents(ctx, t, chat.ID))

		// Another model embeds everything again.
		f.enable(ctx, t, "embed-2")
		f.index(ctx, t, recallPassInterval)
		require.Equal(t, []string{want[0], line(user, "No boats after all.")}, f.contents(ctx, t, chat.ID))
		for _, chunk := range f.chunks(ctx, t, chat.ID) {
			require.Equal(t, "embed-2", chunk.EmbeddingModel)
		}
		require.Equal(t, first.ID, f.chunks(ctx, t, chat.ID)[0].MessageIds[0])

		// So does another provider, which can serve another model under the
		// same name.
		f.provider = dbgen.AIProvider(t, f.db, database.AIProvider{Type: database.AIProviderTypeOpenaiCompat})
		f.enable(ctx, t, "embed-2")
		f.index(ctx, t, recallPassInterval)
		require.Equal(t, []string{want[0], line(user, "No boats after all.")}, f.contents(ctx, t, chat.ID))
		for _, chunk := range f.chunks(ctx, t, chat.ID) {
			require.Equal(t, f.provider.ID, chunk.AIProviderID)
		}

		// Deleting the chat deletes its excerpts.
		_, err := f.sqlDB.ExecContext(ctx, "DELETE FROM chats WHERE id IN ($1, $2)", child.ID, chat.ID)
		require.NoError(t, err)
		require.Empty(t, f.chunks(ctx, t, chat.ID))
	})

	t.Run("LeavesOutRemovedChats", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newRecallFixture(t)
		f.enable(ctx, t, recallTestModel)
		chat, other := f.chat(t, database.Chat{}), f.chat(t, database.Chat{})
		f.say(t, chat.ID, user, cats)
		f.say(t, other.ID, user, cats)
		f.index(ctx, t, 0)
		require.Len(t, f.chunks(ctx, t, chat.ID), 1)

		f.remove(ctx, t, chat.ID)
		f.say(t, chat.ID, user, boats)
		f.index(ctx, t, recallPassInterval)
		require.Empty(t, f.chunks(ctx, t, chat.ID), "a new message does not bring the chat back")

		require.NoError(t, f.fdb.DeleteChatRecallSettings(ctx, f.org.ID))
		require.NoError(t, f.fdb.DeleteChatRecallChunksByOrganizationID(ctx, f.org.ID))
		f.enable(ctx, t, "embed-2")
		f.index(ctx, t, recallPassInterval)
		require.Len(t, f.chunks(ctx, t, other.ID), 1)
		require.Empty(t, f.chunks(ctx, t, chat.ID), "turning recall off and on does not bring the chat back")

		want := []string{line(user, cats), line(user, boats)}
		f.putBack(ctx, t, chat.ID)
		f.index(ctx, t, 0)
		require.Equal(t, want, f.contents(ctx, t, chat.ID))

		f.remove(ctx, t, chat.ID)
		f.putBack(ctx, t, chat.ID)
		f.index(ctx, t, 0)
		require.Equal(t, want, f.contents(ctx, t, chat.ID), "a chat without changes is indexed again too")
	})

	t.Run("ResumesAfterAFailure", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newRecallFixture(t)
		f.enable(ctx, t, recallTestModel)
		chat := f.chat(t, database.Chat{})
		// Each message is an excerpt of its own, so the pass stores twice.
		var want []string
		for i := range 2*recallMessagePage + 10 {
			text := cats
			if i%2 == 1 {
				text = boats
			}
			f.say(t, chat.ID, user, text)
			want = append(want, line(user, text))
		}
		// The first page takes 4 requests to cut and 4 to store. The next
		// page fails.
		f.embeddings.onRequest = func(request int) int {
			if request == 9 {
				return http.StatusServiceUnavailable
			}
			return 0
		}
		f.index(ctx, t, 0)
		stored := f.contents(ctx, t, chat.ID)
		require.NotEmpty(t, stored)
		require.Less(t, len(stored), len(want))
		require.Equal(t, want[:len(stored)], stored, "finished excerpts stay")

		f.index(ctx, t, recallIndexerInterval-time.Second)
		require.Equal(t, 9, f.embeddings.requests, "a failed chat waits before the next try")
		f.index(ctx, t, time.Second)
		require.Equal(t, want, f.contents(ctx, t, chat.ID), "nothing is lost or stored twice")
	})

	t.Run("ALatePassDeletesNothing", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newRecallFixture(t)
		f.enable(ctx, t, recallTestModel)
		chat := f.chat(t, database.Chat{})
		f.say(t, chat.ID, user, cats)
		fdb, err := forkdb.From(f.store)
		require.NoError(t, err)
		now := func() time.Time { return f.clock.Now().UTC() }
		chatdCtx := dbauthz.AsChatd(ctx)
		_, err = fdb.EnsureChatRecallCursors(chatdCtx, now())
		require.NoError(t, err)
		lease := now().Add(recallLease)
		claim, err := fdb.ClaimDueChatRecallCursor(chatdCtx, forkdb.ClaimDueChatRecallCursorParams{Now: now(), LeaseUntil: lease})
		require.NoError(t, err)

		// Its lease runs out, and another replica indexes the chat with a new
		// model before it starts.
		f.enable(ctx, t, "embed-2")
		f.index(ctx, t, recallLease)
		require.Len(t, f.chunks(ctx, t, chat.ID), 1)
		late := &recallPass{store: f.store, fdb: fdb, now: now, claim: claim, lease: lease}
		require.ErrorIs(t, late.run(chatdCtx), errRecallLeaseLost)
		require.Len(t, f.chunks(ctx, t, chat.ID), 1)
	})

	t.Run("StopsWithoutItsLease", func(t *testing.T) {
		t.Parallel()
		for name, take := range map[string]func(ctx context.Context, t *testing.T, f *recallFixture, chatID uuid.UUID){
			"AnotherReplica": func(ctx context.Context, t *testing.T, f *recallFixture, chatID uuid.UUID) {
				_, err := f.sqlDB.ExecContext(ctx, "UPDATE chat_recall_cursors SET next_run_at = next_run_at + interval '1 hour' WHERE chat_id = $1", chatID)
				require.NoError(t, err)
			},
			"TurnedOff": func(ctx context.Context, t *testing.T, f *recallFixture, _ uuid.UUID) {
				require.NoError(t, f.fdb.DeleteChatRecallSettings(ctx, f.org.ID))
				require.NoError(t, f.fdb.DeleteChatRecallChunksByOrganizationID(ctx, f.org.ID))
			},
			"Removed": func(ctx context.Context, t *testing.T, f *recallFixture, chatID uuid.UUID) {
				f.remove(ctx, t, chatID)
			},
			"ProviderChanged": func(ctx context.Context, t *testing.T, f *recallFixture, _ uuid.UUID) {
				f.provider = dbgen.AIProvider(t, f.db, database.AIProvider{Type: database.AIProviderTypeOpenaiCompat})
				f.enable(ctx, t, recallTestModel)
				// Keep the chat from being claimed again within the test.
				f.embeddings.onRequest = func(int) int { return http.StatusServiceUnavailable }
			},
			"ModelChanged": func(ctx context.Context, t *testing.T, f *recallFixture, _ uuid.UUID) {
				f.enable(ctx, t, "embed-2")
				// Keep the chat from being claimed again within the test.
				f.embeddings.onRequest = func(int) int { return http.StatusServiceUnavailable }
			},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ctx := chatdTestContext(t)
				f := newRecallFixture(t)
				f.enable(ctx, t, recallTestModel)
				chat := f.chat(t, database.Chat{})
				f.say(t, chat.ID, user, cats)
				// The second request embeds the excerpt that the pass is about
				// to store.
				f.embeddings.onRequest = func(request int) int {
					if request == 2 {
						take(ctx, t, f, chat.ID)
					}
					return 0
				}
				f.index(ctx, t, 0)
				require.GreaterOrEqual(t, f.embeddings.requests, 2)
				require.Empty(t, f.chunks(ctx, t, chat.ID))
			})
		}
	})

	t.Run("ClaimsOnce", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newRecallFixture(t)
		f.enable(ctx, t, recallTestModel)
		chat := f.chat(t, database.Chat{})
		f.say(t, chat.ID, user, cats)
		now := dbtime.Now()
		_, err := f.fdb.EnsureChatRecallCursors(ctx, now)
		require.NoError(t, err)
		claim := forkdb.ClaimDueChatRecallCursorParams{Now: now, LeaseUntil: now.Add(recallLease)}
		got, err := f.fdb.ClaimDueChatRecallCursor(ctx, claim)
		require.NoError(t, err)
		require.Equal(t, chat.ID, got.ChatID)
		require.Equal(t, f.user.ID, got.OwnerID)
		_, err = f.fdb.ClaimDueChatRecallCursor(ctx, claim)
		require.ErrorIs(t, err, sql.ErrNoRows)
		claim.Now = claim.LeaseUntil
		_, err = f.fdb.ClaimDueChatRecallCursor(ctx, claim)
		require.NoError(t, err, "a pass that died frees its chat when the lease ends")
	})
}

func TestRecallEmbedderRejectsBadResponses(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"NotJSON":    `<html>`,
		"Missing":    `{"data":[{"index":0,"embedding":[1,0]}]}`,
		"Repeated":   `{"data":[{"index":0,"embedding":[1,0]},{"index":0,"embedding":[1,0]}]}`,
		"OutOfRange": `{"data":[{"index":0,"embedding":[1,0]},{"index":2,"embedding":[1,0]}]}`,
		"Zero":       `{"data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":[0,0]}]}`,
		"Empty":      `{"data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":[]}]}`,
		"MixedSizes": `{"data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":[1,0,0]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			embedder := &recallEmbedder{model: recallTestModel, client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}}
			_, err := embedder.embed(t.Context(), []string{"private text", "more private text"})
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private")
		})
	}
}
