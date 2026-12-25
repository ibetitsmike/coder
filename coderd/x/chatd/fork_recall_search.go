package chatd

// This file is fork code: it searches the recall index (fork-chat-recall
// experiment) by meaning and by keyword. See "Chat recall index" in
// ARCHITECTURE.md.

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/forksecrets"
)

const (
	// recallQueryRunes is the most text of a query that is searched for.
	recallQueryRunes = 4000
	// recallQueryTimeout bounds the embedding of a query, because a turn
	// waits for it.
	recallQueryTimeout = 10 * time.Second
	recallSearchPage   = 500
	// recallSearchHits is how many of the best excerpts are considered. The
	// text budget usually ends a result earlier.
	recallSearchHits = 50
	// recallVectorWeight is the share of the meaning in the score of an
	// excerpt. Keywords have the rest, and all of it without a vector.
	recallVectorWeight = 0.7
	// The usual BM25 parameters.
	recallBM25K1 = 1.2
	recallBM25B  = 0.75
	// recallQwenQueryPrefix is the instruction that Qwen3 embedding models
	// expect before a query, but not before a document.
	recallQwenQueryPrefix = "Instruct: Given a question about earlier conversations, retrieve the passages that answer it\nQuery: "
)

// recallCandidate is what a search keeps of an excerpt while it reads the
// index.
type recallCandidate struct {
	id        int64
	chatID    uuid.UUID
	session   time.Time
	cosine    float64
	termCount []int
	words     int
	score     float64
}

// searchRecall returns the excerpts of earlier chats of the owner of chat, in
// its organization, that fit query best, oldest first. They take at most
// maxBytes with their markup. It returns none while recall is off for the
// organization. Without an embedding of the query it searches by keyword only.
func (p *Server) searchRecall(ctx context.Context, chat database.Chat, query string, maxBytes int) ([]forkdb.ChatRecallChunk, error) {
	fdb, err := forkdb.From(p.db)
	if err != nil {
		return nil, xerrors.Errorf("fork queries: %w", err)
	}
	settings, err := fdb.GetChatRecallSettings(ctx, chat.OrganizationID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, xerrors.Errorf("get recall setting: %w", err)
	}
	query = strings.TrimSpace(forksecrets.Redact(query))
	if runes := []rune(query); len(runes) > recallQueryRunes {
		query = string(runes[:recallQueryRunes])
	}
	if query == "" {
		return nil, nil
	}
	vector, err := p.embedRecallQuery(ctx, chat, settings, query)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		p.logger.Warn(ctx, "embed a recall query, searching by keyword only", slog.F("chat_id", chat.ID), slog.Error(err))
	}

	// The prompt already holds the current context window of the chat, and a
	// clear hides what came before it.
	rows, err := fdb.ListChatHistoryRows(ctx, chat.ID)
	if err != nil {
		return nil, xerrors.Errorf("read chat history: %w", err)
	}
	windows := chatHistoryWindows(chat, rows)
	afterMessage, beforeMessage := windows[0].after, windows[len(windows)-1].after

	terms := recallTerms(query)
	var candidates []recallCandidate
	page := forkdb.ListChatRecallChunksParams{OwnerID: chat.OwnerID, OrganizationID: chat.OrganizationID, LimitVal: recallSearchPage}
	for {
		chunks, err := fdb.ListChatRecallChunks(ctx, page)
		if err != nil {
			return nil, xerrors.Errorf("list excerpts: %w", err)
		}
		for _, chunk := range chunks {
			page.AfterChatID, page.AfterID = chunk.ChatID, chunk.ID
			if chunk.ChatID == chat.ID &&
				(chunk.MessageIds[0] <= afterMessage || chunk.MessageIds[len(chunk.MessageIds)-1] >= beforeMessage) {
				continue
			}
			candidate := recallCandidate{id: chunk.ID, chatID: chunk.ChatID, session: chunk.SessionStartedAt}
			candidate.termCount, candidate.words = countRecallTerms(chunk.Content, terms)
			if chunk.EmbeddingModel == settings.EmbeddingModel {
				candidate.cosine = recallCosine(vector, decodeRecallVector(chunk.Embedding))
			}
			candidates = append(candidates, candidate)
		}
		if len(chunks) < recallSearchPage {
			break
		}
	}
	vectorWeight := recallVectorWeight
	if vector == nil {
		vectorWeight = 0
	}
	scoreRecallCandidates(candidates, len(terms), vectorWeight)
	return loadRecallHits(ctx, fdb, chat, candidates, maxBytes)
}

// embedRecallQuery embeds query like the excerpts of the organization.
func (p *Server) embedRecallQuery(ctx context.Context, chat database.Chat, settings forkdb.ChatRecallSetting, query string) ([]float32, error) {
	ctx, cancel := context.WithTimeout(ctx, recallQueryTimeout)
	defer cancel()
	embedder, err := p.newRecallEmbedder(ctx, chat.OwnerID, chat.OrganizationID, settings.AIProviderID, settings.EmbeddingModel)
	if err != nil {
		return nil, err
	}
	if strings.Contains(strings.ToLower(settings.EmbeddingModel), "qwen3-embedding") {
		query = recallQwenQueryPrefix + query
	}
	vectors, err := embedder.embed(ctx, []string{query})
	if err != nil {
		return nil, err
	}
	return vectors[0], nil
}

// scoreRecallCandidates scores every candidate by meaning and by keyword. The
// keyword score is BM25, divided by the best one so that both have the same
// range.
func scoreRecallCandidates(candidates []recallCandidate, terms int, vectorWeight float64) {
	if len(candidates) == 0 {
		return
	}
	having := make([]int, terms)
	var words int
	for _, c := range candidates {
		words += c.words
		for term, count := range c.termCount {
			if count > 0 {
				having[term]++
			}
		}
	}
	total := float64(len(candidates))
	averageWords := max(float64(words)/total, 1)
	var best float64
	for i := range candidates {
		c := &candidates[i]
		for term, count := range c.termCount {
			if count == 0 {
				continue
			}
			rarity := math.Log(1 + (total-float64(having[term])+0.5)/(float64(having[term])+0.5))
			tf := float64(count)
			c.score += rarity * tf * (recallBM25K1 + 1) / (tf + recallBM25K1*(1-recallBM25B+recallBM25B*float64(c.words)/averageWords))
		}
		best = max(best, c.score)
	}
	for i := range candidates {
		c := &candidates[i]
		if best > 0 {
			c.score /= best
		}
		c.score = vectorWeight*c.cosine + (1-vectorWeight)*c.score
	}
}

// loadRecallHits returns the best candidates with the excerpts around them,
// oldest first, up to maxBytes. The candidates are in the order of the index,
// so the excerpts around one are next to it.
func loadRecallHits(ctx context.Context, fdb forkdb.Store, chat database.Chat, candidates []recallCandidate, maxBytes int) ([]forkdb.ChatRecallChunk, error) {
	order := make([]int, 0, len(candidates))
	for i, c := range candidates {
		if c.score > 0 {
			order = append(order, i)
		}
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(candidates[b].score, candidates[a].score) })
	order = order[:min(len(order), recallSearchHits)]
	if len(order) == 0 {
		return nil, nil
	}
	around := func(i int) []int64 {
		ids := []int64{candidates[i].id}
		for _, j := range []int{i - 1, i + 1} {
			if j >= 0 && j < len(candidates) && candidates[j].chatID == candidates[i].chatID && candidates[j].session.Equal(candidates[i].session) {
				ids = append(ids, candidates[j].id)
			}
		}
		return ids
	}
	var ids []int64
	for _, i := range order {
		ids = append(ids, around(i)...)
	}
	chunks, err := fdb.GetChatRecallChunksByIDs(ctx, forkdb.GetChatRecallChunksByIDsParams{
		Ids:            ids,
		OwnerID:        chat.OwnerID,
		OrganizationID: chat.OrganizationID,
	})
	if err != nil {
		return nil, xerrors.Errorf("get excerpts: %w", err)
	}
	byID := make(map[int64]forkdb.ChatRecallChunk, len(chunks))
	for _, chunk := range chunks {
		byID[chunk.ID] = chunk
	}
	hits := selectRecallHits(order, around, byID, maxBytes)
	slices.SortFunc(hits, func(a, b forkdb.ChatRecallChunk) int {
		return cmp.Or(a.StartedAt.Compare(b.StartedAt), cmp.Compare(a.ID, b.ID))
	})
	return hits, nil
}

// selectRecallHits takes the excerpts in order, each with a later one on the
// same subject and those around it, until the next one does not fit. The later
// one may correct the hit, although it fits the query less.
func selectRecallHits(order []int, around func(int) []int64, byID map[int64]forkdb.ChatRecallChunk, maxBytes int) []forkdb.ChatRecallChunk {
	pool := make([]forkdb.ChatRecallChunk, 0, len(order))
	for _, i := range order {
		if chunk, ok := byID[around(i)[0]]; ok {
			pool = append(pool, chunk)
		}
	}
	var hits []forkdb.ChatRecallChunk
	taken := map[int64]bool{}
	for _, i := range order {
		ids := around(i)
		if later, ok := laterOnSubject(byID[ids[0]], pool); ok {
			ids = slices.Insert(ids, 1, later)
		}
		for _, id := range ids {
			chunk, ok := byID[id]
			if !ok || taken[id] {
				continue
			}
			size := len(formatRecallChunk(chunk))
			if size > maxBytes {
				return hits
			}
			maxBytes -= size
			hits = append(hits, chunk)
			taken[id] = true
		}
	}
	return hits
}

// laterOnSubject returns the excerpt of pool that is closest to hit in
// meaning among those that came after it.
func laterOnSubject(hit forkdb.ChatRecallChunk, pool []forkdb.ChatRecallChunk) (int64, bool) {
	var id int64
	closest := 1 - recallTopicDistance
	vector := decodeRecallVector(hit.Embedding)
	for _, chunk := range pool {
		if chunk.EmbeddingModel != hit.EmbeddingModel || !chunk.StartedAt.After(hit.EndedAt) {
			continue
		}
		if cosine := recallCosine(vector, decodeRecallVector(chunk.Embedding)); cosine >= closest {
			id, closest = chunk.ID, cosine
		}
	}
	return id, id != 0
}

// recallStopWords are frequent English words that say nothing about a
// subject.
var recallStopWords = func() map[string]struct{} {
	words := map[string]struct{}{}
	for _, word := range strings.Fields("a an the and or of to in on for is was were are be it this that with as at by from " +
		"did do does what when which who why how i you my me we our your not but if then than so") {
		words[word] = struct{}{}
	}
	return words
}()

// recallWords calls yield for each word of text in lower case. A compound,
// such as a path or a branch name, also gives its parts.
func recallWords(text string, yield func(word string)) {
	visit := func(word string) {
		if _, stop := recallStopWords[word]; word != "" && !stop {
			yield(word)
		}
	}
	for _, word := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("_./#-", r)
	}) {
		word = strings.Trim(word, ".-/")
		visit(word)
		if strings.ContainsAny(word, "_./#-") {
			for _, part := range strings.FieldsFunc(word, func(r rune) bool { return strings.ContainsRune("_./#-", r) }) {
				visit(part)
			}
		}
	}
}

// recallTerms numbers the different words of query.
func recallTerms(query string) map[string]int {
	terms := map[string]int{}
	recallWords(query, func(word string) {
		if _, ok := terms[word]; !ok {
			terms[word] = len(terms)
		}
	})
	return terms
}

// countRecallTerms returns how often text has each term, and its word count.
func countRecallTerms(text string, terms map[string]int) (counts []int, words int) {
	counts = make([]int, len(terms))
	recallWords(text, func(word string) {
		words++
		if term, ok := terms[word]; ok {
			counts[term]++
		}
	})
	return counts, words
}

// decodeRecallVector reverses encodeRecallVector.
func decodeRecallVector(data []byte) []float32 {
	v := make([]float32, len(data)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(data[4*i:]))
	}
	return v
}

// recallCosine is the cosine similarity of two unit vectors, or 0 when their
// sizes differ.
func recallCosine(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0
	}
	return float64(1 - recallDistance(a, b))
}
