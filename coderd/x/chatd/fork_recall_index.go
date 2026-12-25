package chatd

// This file is fork code: it keeps the recall index of the fork-chat-recall
// experiment current. See "Chat recall index" in ARCHITECTURE.md.

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/quartz"
)

const (
	// recallIndexerInterval is how often a replica looks for chats to index.
	recallIndexerInterval = 30 * time.Second
	// recallPassInterval is the least time between two passes over one chat,
	// so a busy chat is not embedded again after every step.
	recallPassInterval = 5 * time.Minute
	// recallLease is how long a pass may go without storing excerpts before
	// another replica may take its chat.
	recallLease = 5 * time.Minute
	// recallMaxBackoff bounds the wait after failed passes.
	recallMaxBackoff = 30 * time.Minute
	// recallMessagePage is how many messages a pass reads at once.
	recallMessagePage = 100
	// recallStoreBatch is how many finished excerpts a pass stores at once.
	recallStoreBatch = 32
)

// errRecallLeaseLost ends a pass whose chat another replica took, whose
// organization changed its recall setting, or whose chat was deleted.
var errRecallLeaseLost = xerrors.New("recall pass lost its lease")

// runRecallIndexer indexes the chats that changed until ctx is done. It works
// on one chat at a time, because the embedding model may share its host with
// the models that chats use.
func (p *Server) runRecallIndexer(ctx context.Context, store database.Store, clock quartz.Clock) {
	//nolint:gocritic // The indexer reads the chats of every user.
	ctx = dbauthz.AsChatd(ctx)
	fdb, err := forkdb.From(store)
	if err != nil {
		p.logger.Warn(ctx, "recall indexer fork queries unavailable", slogError(err))
		return
	}
	ticker := clock.NewTicker(recallIndexerInterval, "chatd", "recall-indexer")
	defer ticker.Stop("chatd", "recall-indexer")
	for {
		p.indexDueRecallChats(ctx, store, fdb, clock)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// indexDueRecallChats indexes every due chat. It stops at the first failure,
// since the next chat would most likely fail the same way.
func (p *Server) indexDueRecallChats(ctx context.Context, store database.Store, fdb forkdb.Store, clock quartz.Clock) {
	now := func() time.Time { return dbtime.Time(clock.Now("chatd", "recall-indexer")).UTC() }
	if _, err := fdb.EnsureChatRecallCursors(ctx, now()); err != nil {
		if ctx.Err() == nil {
			p.logger.Warn(ctx, "add chats to the recall index", slogError(err))
		}
		return
	}
	for ctx.Err() == nil {
		began := now()
		claim, err := fdb.ClaimDueChatRecallCursor(ctx, forkdb.ClaimDueChatRecallCursorParams{Now: began, LeaseUntil: began.Add(recallLease)})
		if errors.Is(err, sql.ErrNoRows) {
			return
		}
		if err != nil {
			if ctx.Err() == nil {
				p.logger.Warn(ctx, "claim a chat for the recall index", slogError(err))
			}
			return
		}
		pass := &recallPass{store: store, fdb: fdb, now: now, claim: claim, lease: began.Add(recallLease)}
		err = func() error {
			embedder, err := p.newRecallEmbedder(ctx, claim.OwnerID, claim.OrganizationID, claim.AIProviderID, claim.EmbeddingModel)
			if err != nil {
				return err
			}
			pass.embed = embedder.embed
			return pass.run(ctx)
		}()
		if err == nil || errors.Is(err, errRecallLeaseLost) {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		backoff := min(recallIndexerInterval<<min(claim.Attempts, 10), recallMaxBackoff)
		p.logger.Warn(ctx, "index a chat for recall",
			slog.F("chat_id", claim.ChatID),
			slog.F("attempts", claim.Attempts+1),
			slog.F("retry_in", backoff),
			slogError(err),
		)
		if _, err := fdb.FailChatRecallPass(ctx, forkdb.FailChatRecallPassParams{
			ChatID:    claim.ChatID,
			Lease:     pass.lease,
			NextRunAt: now().Add(backoff),
		}); err != nil && ctx.Err() == nil {
			p.logger.Warn(ctx, "record a failed recall pass", slog.F("chat_id", claim.ChatID), slogError(err))
		}
		return
	}
}

// recallPass brings the excerpts of one claimed chat up to date. The last
// stored excerpt may still have been open, so the pass cuts the chat again
// from the start of that excerpt and replaces it.
type recallPass struct {
	store database.Store
	fdb   forkdb.Store
	embed func(ctx context.Context, texts []string) ([][]float32, error)
	now   func() time.Time
	claim forkdb.ClaimDueChatRecallCursorRow
	// lease is the end of the lease, which every store step moves.
	lease time.Time

	// tail is the last stored excerpt, until the first store step replaces
	// it.
	tail    *forkdb.ChatRecallChunk
	chunker recallChunker
	pending []recallChunk
}

func (r *recallPass) run(ctx context.Context) error {
	chatID := r.claim.ChatID
	if err := r.underLease(ctx, func(ftx forkdb.Store) error {
		if _, err := ftx.DeleteStaleChatRecallChunks(ctx, forkdb.DeleteStaleChatRecallChunksParams{
			ChatID:         chatID,
			AIProviderID:   r.claim.AIProviderID,
			EmbeddingModel: r.claim.EmbeddingModel,
		}); err != nil {
			return xerrors.Errorf("delete stale excerpts: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	prompts, err := r.fdb.GetChatWakeupPromptsByChatID(ctx, chatID)
	if err != nil {
		return xerrors.Errorf("list wake-up prompts: %w", err)
	}
	var afterID, firstID int64
	var firstPiece int32
	switch tail, err := r.fdb.GetLastChatRecallChunk(ctx, chatID); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return xerrors.Errorf("get last excerpt: %w", err)
	default:
		r.tail = &tail
		firstID, firstPiece = tail.MessageIds[0], tail.FirstPiece
		afterID = firstID - 1
		r.chunker.sessionStartedAt, r.chunker.lastAt = tail.SessionStartedAt, tail.StartedAt
	}

	for {
		messages, err := r.store.GetChatMessagesByChatIDAscPaginated(ctx, database.GetChatMessagesByChatIDAscPaginatedParams{
			ChatID:   chatID,
			AfterID:  afterID,
			LimitVal: recallMessagePage,
		})
		if err != nil {
			return xerrors.Errorf("list messages: %w", err)
		}
		var pieces []recallPiece
		for _, msg := range messages {
			afterID = msg.ID
			for _, piece := range recallPieces(msg, prompts) {
				if piece.messageID != firstID || piece.index >= firstPiece {
					pieces = append(pieces, piece)
				}
			}
		}
		texts := make([]string, len(pieces))
		for i, piece := range pieces {
			texts[i] = piece.text
		}
		vectors, err := r.embed(ctx, texts)
		if err != nil {
			return err
		}
		for i, piece := range pieces {
			if done := r.chunker.add(piece, vectors[i]); done != nil {
				r.pending = append(r.pending, *done)
			}
		}
		if len(messages) < recallMessagePage {
			break
		}
		if len(r.pending) >= recallStoreBatch {
			if err := r.storePending(ctx); err != nil {
				return err
			}
		}
	}
	if done := r.chunker.flush(); done != nil {
		r.pending = append(r.pending, *done)
	}
	if r.tail != nil && len(r.pending) == 1 && r.pending[0].content == r.tail.Content {
		// Nothing to index was added since the last pass.
		r.tail, r.pending = nil, nil
	}
	if err := r.storePending(ctx); err != nil {
		return err
	}
	// The version is the one of the claim, so a change during the pass makes
	// the chat due again.
	finished, err := r.fdb.FinishChatRecallPass(ctx, forkdb.FinishChatRecallPassParams{
		ChatID:         chatID,
		Lease:          r.lease,
		HistoryVersion: r.claim.HistoryVersion,
		AIProviderID:   r.claim.AIProviderID,
		EmbeddingModel: r.claim.EmbeddingModel,
		NextRunAt:      r.now().Add(recallPassInterval),
	})
	if err != nil {
		return xerrors.Errorf("finish pass: %w", err)
	}
	if finished == 0 {
		return errRecallLeaseLost
	}
	return nil
}

// underLease moves the lease and runs change in one transaction. When the pass
// no longer has its lease, it returns errRecallLeaseLost and changes nothing.
func (r *recallPass) underLease(ctx context.Context, change func(ftx forkdb.Store) error) error {
	lease := r.now().Add(recallLease)
	if err := forkdb.InTx(r.store, func(_ database.Store, ftx forkdb.Store) error {
		renewed, err := ftx.RenewChatRecallLease(ctx, forkdb.RenewChatRecallLeaseParams{
			ChatID:         r.claim.ChatID,
			Lease:          r.lease,
			LeaseUntil:     lease,
			AIProviderID:   r.claim.AIProviderID,
			EmbeddingModel: r.claim.EmbeddingModel,
		})
		if err != nil {
			return xerrors.Errorf("renew lease: %w", err)
		}
		if renewed == 0 {
			return errRecallLeaseLost
		}
		return change(ftx)
	}, nil); err != nil {
		return err
	}
	r.lease = lease
	return nil
}

// storePending replaces the last stored excerpt with the finished ones and
// moves the lease.
func (r *recallPass) storePending(ctx context.Context) error {
	if r.tail == nil && len(r.pending) == 0 {
		return nil
	}
	texts := make([]string, len(r.pending))
	for i, chunk := range r.pending {
		texts[i] = chunk.content
	}
	vectors, err := r.embed(ctx, texts)
	if err != nil {
		return err
	}
	err = r.underLease(ctx, func(ftx forkdb.Store) error {
		if r.tail != nil {
			if err := ftx.DeleteChatRecallChunk(ctx, forkdb.DeleteChatRecallChunkParams{ChatID: r.claim.ChatID, ID: r.tail.ID}); err != nil {
				return xerrors.Errorf("delete last excerpt: %w", err)
			}
		}
		for i, chunk := range r.pending {
			if err := ftx.InsertChatRecallChunk(ctx, forkdb.InsertChatRecallChunkParams{
				ChatID:           r.claim.ChatID,
				MessageIds:       chunk.messageIDs,
				FirstPiece:       chunk.firstPiece,
				SessionStartedAt: chunk.sessionStartedAt,
				StartedAt:        chunk.startedAt,
				EndedAt:          chunk.endedAt,
				Content:          chunk.content,
				Embedding:        encodeRecallVector(vectors[i]),
				AIProviderID:     r.claim.AIProviderID,
				EmbeddingModel:   r.claim.EmbeddingModel,
			}); err != nil {
				return xerrors.Errorf("insert excerpt: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	r.tail, r.pending = nil, nil
	return nil
}
