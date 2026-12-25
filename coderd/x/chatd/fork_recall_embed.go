package chatd

// This file is fork code: it embeds text for the recall index
// (fork-chat-recall experiment) through AI Gateway, like every model call of
// chatd, so the gateway holds the provider key.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"time"

	fantasyopenaicompat "charm.land/fantasy/providers/openaicompat"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/aibridge"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
)

const (
	// recallEmbedBatch is how many texts one request embeds.
	recallEmbedBatch   = 32
	recallEmbedTimeout = time.Minute
	// recallEmbedMaxBytes bounds a response: a batch of 4096 values each
	// takes about 3 MiB as JSON.
	recallEmbedMaxBytes = 32 << 20
)

// ForkRecallProviderSupported reports whether chatd can embed text with a
// provider of the type: AI Gateway forwards embeddings only to providers with
// the OpenAI API.
func ForkRecallProviderSupported(providerType database.AIProviderType) bool {
	return providerType == database.AIProviderTypeOpenai || providerType == database.AIProviderTypeOpenaiCompat
}

// recallEmbedder embeds text with one model as one user.
type recallEmbedder struct {
	client *http.Client
	model  string
}

// newRecallEmbedder returns an embedder that calls model of the provider on
// behalf of the user and organization.
func (p *Server) newRecallEmbedder(ctx context.Context, ownerID, organizationID, providerID uuid.UUID, model string) (*recallEmbedder, error) {
	//nolint:gocritic // Provider summaries hold no secret.
	provider, err := p.db.GetAIProviderSummaryByID(dbauthz.AsAIProviderMetadataReader(ctx), providerID)
	if err != nil {
		return nil, xerrors.Errorf("get AI provider: %w", err)
	}
	if !provider.Enabled || !ForkRecallProviderSupported(provider.Type) {
		return nil, xerrors.Errorf("AI provider %s is disabled or cannot embed text", provider.ID)
	}
	auth, err := p.aiGatewayProviderAuthForUser(ctx, ownerID, provider.ID, fantasyopenaicompat.Name)
	if err != nil {
		return nil, xerrors.Errorf("resolve AI Gateway provider auth: %w", err)
	}
	apiKeyID, err := p.ensureSyntheticAPIKeyID(ctx, ownerID)
	if err != nil {
		return nil, xerrors.Errorf("get AI Gateway key: %w", err)
	}
	if p.aibridgeTransportFactory == nil {
		return nil, xerrors.New("AI Gateway transport factory is not configured")
	}
	factory := p.aibridgeTransportFactory.Load()
	if factory == nil || *factory == nil {
		return nil, xerrors.New("AI Gateway transport factory is not configured")
	}
	transport, err := (*factory).TransportFor(provider.Name, aibridge.SourceAgents)
	if err != nil {
		return nil, xerrors.Errorf("create AI Gateway transport: %w", err)
	}
	return &recallEmbedder{
		client: &http.Client{Transport: &aiGatewayRoundTripper{
			base:         transport,
			apiKeyID:     apiKeyID,
			attribution:  aibridge.Attribution{DelegatedOrganizationID: organizationID},
			providerAuth: auth,
		}},
		model: model,
	}, nil
}

// embed returns a unit vector for each text, in order.
func (e *recallEmbedder) embed(ctx context.Context, texts []string) ([][]float32, error) {
	vectors := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += recallEmbedBatch {
		batch, err := e.embedBatch(ctx, texts[start:min(start+recallEmbedBatch, len(texts))])
		if err != nil {
			return nil, err
		}
		vectors = append(vectors, batch...)
	}
	return vectors, nil
}

func (e *recallEmbedder) embedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	ctx, cancel := context.WithTimeout(ctx, recallEmbedTimeout)
	defer cancel()
	body, err := json.Marshal(map[string]any{"model": e.model, "input": texts, "encoding_format": "float"})
	if err != nil {
		return nil, xerrors.Errorf("encode embeddings request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, aibridgeLocalBaseURL+"/v1/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, xerrors.Errorf("create embeddings request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+aibridgePlaceholderAPIKey)
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, xerrors.Errorf("embed text: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// The body may repeat the text, so the error leaves it out.
		return nil, xerrors.Errorf("embed text: provider returned status %d", resp.StatusCode)
	}
	var result struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, recallEmbedMaxBytes)).Decode(&result); err != nil {
		return nil, xerrors.Errorf("decode embeddings response: %w", err)
	}
	vectors := make([][]float32, len(texts))
	for _, item := range result.Data {
		if item.Index < 0 || item.Index >= len(vectors) || vectors[item.Index] != nil || !normalizeRecallVector(item.Embedding) {
			return nil, xerrors.New("embeddings response has an invalid vector")
		}
		vectors[item.Index] = item.Embedding
	}
	for _, vector := range vectors {
		if len(vector) == 0 || len(vector) != len(vectors[0]) {
			return nil, xerrors.New("embeddings response lacks a vector or mixes sizes")
		}
	}
	return vectors, nil
}

// normalizeRecallVector scales v to length 1. It returns false for a vector
// without a direction.
func normalizeRecallVector(v []float32) bool {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	norm := math.Sqrt(sum)
	if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
		return false
	}
	for i := range v {
		v[i] = float32(float64(v[i]) / norm)
	}
	return true
}

// encodeRecallVector returns v as stored in chat_recall_chunks.embedding.
func encodeRecallVector(v []float32) []byte {
	data := make([]byte, 0, 4*len(v))
	for _, x := range v {
		data = binary.LittleEndian.AppendUint32(data, math.Float32bits(x))
	}
	return data
}
