package chatd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/quartz"
)

// forkCLIGrantScope is the server-side identity of the bash call whose
// script makes the calls. A grant is honored only when it names this scope.
type forkCLIGrantScope struct {
	ActorID        uuid.UUID
	OrganizationID uuid.UUID
	ChatID         uuid.UUID
	AgentID        uuid.UUID
	WorkspaceID    uuid.UUID
	ProcessID      string
	// ParentCallID is the provider call ID of the bash call.
	ParentCallID string
}

// forkCLISnapshot is one read of the turn's tools and policy. A call binds,
// is classified and runs against the same snapshot, so it never runs a
// handler other than the one that was authorized.
type forkCLISnapshot struct {
	env     turnEnvironment
	catalog forkCLICatalog
	// raw holds an entry per function tool and provider tool before the
	// catalog drops tools whose name a later tool reuses.
	raw   []forkCLICatalogEntry
	names map[string]int
	// refusals is nil for an entry a script may call. It is indexed like
	// catalog.Entries.
	refusals []*forkclitool.Error
	digest   string
}

func (d *forkCLIDispatcher) now() time.Time {
	if d.Clock == nil {
		return quartz.NewReal().Now()
	}
	return d.Clock.Now()
}

// mintGrant issues a grant for the bash call of d.Scope that covers the
// current catalog and policy until expiresAt.
func (d *forkCLIDispatcher) mintGrant(expiresAt time.Time) (forkclitool.Grant, error) {
	snap, err := d.snapshot()
	if err != nil {
		return forkclitool.Grant{}, err
	}
	return forkclitool.Grant{
		ActorID:        d.Scope.ActorID,
		OrganizationID: d.Scope.OrganizationID,
		ChatID:         d.Scope.ChatID,
		AgentID:        d.Scope.AgentID,
		WorkspaceID:    d.Scope.WorkspaceID,
		ProcessID:      d.Scope.ProcessID,
		PolicyDigest:   snap.digest,
		ParentCallID:   d.Scope.ParentCallID,
		ExpiresAt:      expiresAt,
	}, nil
}

// checkGrant refuses a grant that is incomplete, names another scope or has
// expired. The digest is checked against the snapshot the call runs on.
func (d *forkCLIDispatcher) checkGrant(grant forkclitool.Grant) *forkclitool.Error {
	incomplete := grant.ActorID == uuid.Nil || grant.OrganizationID == uuid.Nil || grant.ChatID == uuid.Nil ||
		grant.AgentID == uuid.Nil || grant.WorkspaceID == uuid.Nil || grant.ProcessID == "" ||
		grant.ParentCallID == "" || grant.PolicyDigest == "" || grant.ExpiresAt.IsZero()
	if incomplete {
		return forkclitool.NewError(forkclitool.ErrorGrantExpired, "the call has no complete grant")
	}
	scope := forkCLIGrantScope{
		ActorID:        grant.ActorID,
		OrganizationID: grant.OrganizationID,
		ChatID:         grant.ChatID,
		AgentID:        grant.AgentID,
		WorkspaceID:    grant.WorkspaceID,
		ProcessID:      grant.ProcessID,
		ParentCallID:   grant.ParentCallID,
	}
	if scope != d.Scope {
		return forkclitool.NewError(forkclitool.ErrorGrantExpired, "the grant was issued for another bash call")
	}
	if !d.now().Before(grant.ExpiresAt) {
		return forkclitool.NewError(forkclitool.ErrorGrantExpired, "the grant has expired")
	}
	return nil
}

// forkCLISchemaWarnings holds the IDs of tools whose schema failure is
// logged. A dispatcher holds it by pointer, because the dispatcher is
// copied by value for every bash call.
type forkCLISchemaWarnings struct {
	mu  sync.Mutex
	ids map[string]struct{}
}

func newForkCLISchemaWarnings() *forkCLISchemaWarnings {
	return &forkCLISchemaWarnings{ids: map[string]struct{}{}}
}

// first reports whether the schema failure of the tool is not logged yet,
// and marks it logged. A nil set reports true every time.
func (w *forkCLISchemaWarnings) first(id string) bool {
	if w == nil {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.ids[id]; ok {
		return false
	}
	w.ids[id] = struct{}{}
	return true
}

// snapshot reads the turn's tools and classifies every listed tool once.
func (d *forkCLIDispatcher) snapshot() (*forkCLISnapshot, error) {
	env := d.Env
	snap := &forkCLISnapshot{
		env:     env,
		catalog: buildForkCLICatalog(env, d.MCPSources),
		names:   make(map[string]int),
	}
	for _, tool := range env.Tools {
		snap.names[tool.Info().Name]++
		single := env
		single.Tools = []fantasy.AgentTool{tool}
		single.ProviderTools = nil
		snap.raw = append(snap.raw, buildForkCLICatalog(single, d.MCPSources).Entries...)
	}
	for _, provider := range env.ProviderTools {
		if provider.Runner != nil {
			snap.names[provider.Runner.Info().Name]++
		}
	}
	for _, entry := range snap.catalog.Entries {
		if entry.Source == forkCLISourceProvider {
			snap.raw = append(snap.raw, entry)
		}
	}

	// The ID carries the source and the routing identity: the server
	// config ID or workspace server name and the name the server listed.
	type digestEntry struct {
		ID          string             `json:"id"`
		Name        string             `json:"name"`
		Disposition forkCLIDisposition `json:"disposition"`
		Deferred    bool               `json:"deferred"`
		Description string             `json:"description"`
		Schema      json.RawMessage    `json:"schema"`
		Authority   string             `json:"authority"`
	}
	var listed []digestEntry
	snap.refusals = make([]*forkclitool.Error, len(snap.catalog.Entries))
	for i, entry := range snap.catalog.Entries {
		if !forkclitool.Disposition(entry.Disposition).Listed() {
			snap.refusals[i] = forkCLIUnavailableError(entry.Name)
			continue
		}
		// A schema that does not encode refuses only its own tool, so one
		// bad listing cannot fail every other call of the turn.
		schema, err := forkCLIInputSchema(entry.Tool)
		if err != nil {
			if d.schemaWarned.first(entry.ID) {
				d.Logger.Warn(context.Background(), "script tool has no input schema",
					slog.F("tool_id", entry.ID), slog.Error(err))
			}
			schema = nil
			snap.refusals[i] = forkCLIUnavailableError(entry.Name)
		} else {
			snap.refusals[i] = d.decide(env, entry, schema)
		}
		authority := "script"
		if refusal := snap.refusals[i]; refusal != nil {
			authority = string(refusal.Code)
		}
		listed = append(listed, digestEntry{
			ID:          entry.ID,
			Name:        entry.Name,
			Disposition: entry.Disposition,
			Deferred:    entry.Deferred,
			Description: entry.Tool.Info().Description,
			Schema:      schema,
			Authority:   authority,
		})
	}
	// Catalog names are unique, so the order is total.
	slices.SortFunc(listed, func(a, b digestEntry) int { return strings.Compare(a.Name, b.Name) })
	payload, err := json.Marshal(struct {
		Version string        `json:"version"`
		Entries []digestEntry `json:"entries"`
	}{Version: snap.catalog.Version, Entries: listed})
	if err != nil {
		return nil, xerrors.Errorf("encode catalog digest: %w", err)
	}
	sum := sha256.Sum256(payload)
	snap.digest = "sha256:" + hex.EncodeToString(sum[:])
	return snap, nil
}

// bind resolves a tool ID to exactly one catalog entry. An ID or name that
// more than one tool carries is refused before the catalog's own
// deduplication could pick one of them.
func (s *forkCLISnapshot) bind(id string) (int, *forkclitool.Error) {
	if _, err := forkclitool.ParseToolID(id); err != nil {
		return -1, forkclitool.NewError(forkclitool.ErrorInvalidInput, err.Error())
	}
	var matches []forkCLICatalogEntry
	for _, entry := range s.raw {
		if entry.ID == id {
			matches = append(matches, entry)
		}
	}
	switch {
	case len(matches) == 0:
		return -1, forkclitool.NewError(forkclitool.ErrorUnknownTool, "no tool with ID "+id+" is available in this chat")
	case len(matches) > 1:
		return -1, forkclitool.NewError(forkclitool.ErrorUnavailable, "more than one tool has ID "+id)
	}
	bound := matches[0]
	if s.names[bound.Name] > 1 {
		return -1, forkclitool.NewError(forkclitool.ErrorUnavailable, "more than one tool is named "+bound.Name)
	}
	// A provider runner can replace the bound tool in the catalog.
	for i, entry := range s.catalog.Entries {
		if entry.ID == id {
			return i, nil
		}
	}
	return -1, forkclitool.NewError(forkclitool.ErrorUnavailable, "the catalog has no entry for "+id)
}

// decide refuses a listed entry unless a script may call it. The catalog
// disposition is a ceiling the classifier can only narrow: no classification
// reaches a client handler, a provider tool, another shell, a builtin the
// turn does not offer or a tool that must be the sole foreground call.
func (d *forkCLIDispatcher) decide(env turnEnvironment, entry forkCLICatalogEntry, schema json.RawMessage) *forkclitool.Error {
	name := entry.Name
	if entry.Source == forkCLISourceDynamic || entry.Source == forkCLISourceProvider ||
		env.DynamicToolNames[name] || forkCLIShellToolNames[name] {
		return forkCLIUnavailableError(name)
	}
	builtin := entry.Source == forkCLISourceBuiltin
	if builtin && !env.BuiltinToolNames[name] {
		return forkCLIUnavailableError(name)
	}
	_, stopAfter := env.StopAfterTools[name]
	if builtin && (stopAfter || env.ExclusiveToolNames[name] || unbilledSubagentToolNames[name] ||
		entry.Disposition == forkCLIStandaloneCLI) {
		return forkCLIStandaloneError(name)
	}
	if (entry.Disposition != forkCLIWorkspaceCLI && entry.Disposition != forkCLINative) || d.Classify == nil {
		return forkCLIUnavailableError(name)
	}
	identity := forkCLIToolIdentity{
		ID:          entry.ID,
		Name:        name,
		Builtin:     builtin,
		Source:      entry.Source,
		Server:      entry.Server,
		Disposition: entry.Disposition,
		Schema:      schema,
		Info:        entry.Tool.Info(),
	}
	if mcp, ok := entry.Tool.(mcpclient.MCPToolIdentifier); ok {
		identity.ServerConfigID = mcp.MCPServerConfigID()
	}
	switch authority := d.Classify(identity); {
	case authority == forkCLIAuthorityScript:
		return nil
	case authority == forkCLIAuthorityStandalone && builtin:
		return forkCLIStandaloneError(name)
	default:
		return forkCLIUnavailableError(name)
	}
}

// forkCLIInputSchema is the full input schema the source listed, or the
// object schema of the tool's parameters when the source keeps none.
func forkCLIInputSchema(tool fantasy.AgentTool) (json.RawMessage, error) {
	if tool == nil {
		return nil, xerrors.New("the entry has no tool")
	}
	var schema any
	if full, ok := forkCLIUnwrapTool(tool).(interface{ ForkInputSchema() map[string]any }); ok && full.ForkInputSchema() != nil {
		schema = full.ForkInputSchema()
	} else {
		info := tool.Info()
		schema = map[string]any{"type": "object", "properties": info.Parameters, "required": info.Required}
	}
	return json.Marshal(schema)
}

func forkCLIUnavailableError(name string) *forkclitool.Error {
	return forkclitool.NewError(forkclitool.ErrorUnavailable, name+" cannot be called from a script")
}
