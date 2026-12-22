package agenttoolcall_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/agent/agentchat"
	"github.com/coder/coder/v2/agent/agenttoolcall"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

func forkClaimServer(t *testing.T) (*agenttoolcall.Table, http.Handler, chan uuid.UUID) {
	canceled := make(chan uuid.UUID, 10)
	table := agenttoolcall.New(quartz.NewMock(t), func(_ context.Context, _, id uuid.UUID) {
		canceled <- id
	})
	r := chi.NewRouter()
	r.Use(agentchat.Middleware, table.Middleware)
	r.Post("/run", func(rw http.ResponseWriter, r *http.Request) {
		httpapi.Write(r.Context(), rw, http.StatusCreated, codersdk.Response{Message: "ran"})
	})
	r.Mount("/tool-calls", table.Routes())
	return table, r, canceled
}

func forkClaimDo(ctx context.Context, handler http.Handler, path string, chatID, id uuid.UUID) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, nil)
	req.Header.Set(workspacesdk.CoderChatIDHeader, chatID.String())
	if id != uuid.Nil {
		req.Header.Set(workspacesdk.CoderToolCallIDHeader, id.String())
	}
	rw := httptest.NewRecorder()
	handler.ServeHTTP(rw, req)
	return rw
}

func TestForkClaim(t *testing.T) {
	t.Parallel()

	t.Run("RepeatsWaitForFinish", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		table, handler, _ := forkClaimServer(t)
		chatID, id := uuid.New(), uuid.New()

		claim, state := table.ForkClaim(chatID, id)
		require.Equal(t, agenttoolcall.ClaimNew, state)

		repeat := make(chan *httptest.ResponseRecorder, 1)
		go func() { repeat <- forkClaimDo(ctx, handler, "/run", chatID, id) }()
		again, state := table.ForkClaim(chatID, id)
		require.Equal(t, agenttoolcall.ClaimExisting, state)

		claim.Finish(ctx, http.StatusOK, codersdk.Response{Message: "first"})
		claim.Finish(ctx, http.StatusInternalServerError, codersdk.Response{Message: "second"})

		rw := testutil.TryReceive(ctx, t, repeat)
		require.Equal(t, http.StatusOK, rw.Code)
		require.Equal(t, "first", message(t, rw.Body.Bytes()))
		resp, err := again.Wait(ctx)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.Status)
		require.Equal(t, "first", message(t, resp.Body))
	})

	t.Run("WaitEndsWithContext", func(t *testing.T) {
		t.Parallel()
		table, _, _ := forkClaimServer(t)
		chatID, id := uuid.New(), uuid.New()
		_, state := table.ForkClaim(chatID, id)
		require.Equal(t, agenttoolcall.ClaimNew, state)
		again, _ := table.ForkClaim(chatID, id)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := again.Wait(ctx)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("CanceledBeforeClaim", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		table, handler, canceled := forkClaimServer(t)
		chatID, id := uuid.New(), uuid.New()
		require.Equal(t, http.StatusOK, forkClaimDo(ctx, handler, "/tool-calls/"+id.String()+"/cancel", chatID, uuid.Nil).Code)
		require.Equal(t, id, testutil.TryReceive(ctx, t, canceled))

		claim, state := table.ForkClaim(chatID, id)
		require.Equal(t, agenttoolcall.ClaimCanceled, state)
		require.Nil(t, claim)
	})

	t.Run("CancelWaitsForFinish", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		table, handler, canceled := forkClaimServer(t)
		chatID, id := uuid.New(), uuid.New()
		claim, state := table.ForkClaim(chatID, id)
		require.Equal(t, agenttoolcall.ClaimNew, state)

		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- forkClaimDo(ctx, handler, "/tool-calls/"+id.String()+"/cancel", chatID, uuid.Nil) }()
		// The cancel marks the entry first, so a later claim sees it.
		require.Eventually(t, func() bool {
			_, state := table.ForkClaim(chatID, id)
			return state == agenttoolcall.ClaimCanceled
		}, testutil.WaitShort, testutil.IntervalFast)
		select {
		case <-canceled:
			t.Fatal("the cancel ran before Finish")
		default:
		}

		claim.Finish(ctx, http.StatusOK, workspacesdk.StartProcessResponse{ID: id.String(), Started: true})
		require.Equal(t, id, testutil.TryReceive(ctx, t, canceled))
		require.Equal(t, http.StatusOK, testutil.TryReceive(ctx, t, done).Code)
		rw := forkClaimDo(ctx, handler, "/run", chatID, id)
		require.Equal(t, http.StatusConflict, rw.Code)
	})
}
