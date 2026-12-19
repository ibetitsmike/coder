// Package forkclitool defines the versioned wire contract of the `coder tool`
// CLI (#717). The CLI (#719), the nested call journal (#720) and the agent
// relay (#722) all build on these types. The contract is experimental and has
// no compatibility guarantee before the Bash CLI switch (#729).
//
// Tool IDs, sources and dispositions match the chatd tool catalog
// (coderd/x/chatd/fork_cli_catalog.go). No message carries a credential.
package forkclitool

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"
)

// Version is the only contract version. Every message carries it.
const Version = "coder-tool/v1"

// Exit codes of the CLI process.
const (
	ExitOK        = 0
	ExitToolError = 1
	ExitUsage     = 2
)

type Source string

const (
	SourceBuiltin      Source = "builtin"
	SourceMCP          Source = "mcp"
	SourceMCPInline    Source = "mcp_inline"
	SourceMCPInternal  Source = "mcp_internal"
	SourceMCPWorkspace Source = "mcp_workspace" //nolint:gosec // G101: source name, not a hardcoded credential.
	SourceDynamic      Source = "dynamic"
	SourceProvider     Source = "provider"
)

// Sources lists every source in catalog order.
var Sources = []Source{
	SourceBuiltin, SourceMCP, SourceMCPInline, SourceMCPInternal,
	SourceMCPWorkspace, SourceDynamic, SourceProvider,
}

type Disposition string

const (
	DispositionNative         Disposition = "native"
	DispositionShell          Disposition = "shell"
	DispositionWorkspaceCLI   Disposition = "workspace_cli"
	DispositionStandaloneCLI  Disposition = "standalone_cli"
	DispositionComputerAction Disposition = "computer_action"
	DispositionUnavailable    Disposition = "unavailable"
)

// Listed reports whether `coder tool list` shows tools of the disposition.
// The shell is bash itself, and the computer tool stays a provider tool.
func (d Disposition) Listed() bool {
	return d == DispositionNative || d == DispositionWorkspaceCLI || d == DispositionStandaloneCLI
}

// ToolID is the stable identity of a catalog tool. Its string form is
// `<source>:<name>` for builtin, dynamic and provider tools, and
// `<source>:<scope>/<name>` for MCP tools, where scope is the server config
// ID, or the server name for workspace MCP.
type ToolID struct {
	Source Source `json:"source"`
	Scope  string `json:"scope,omitempty"`
	Name   string `json:"name"`
}

func (id ToolID) String() string {
	if id.Scope == "" {
		return string(id.Source) + ":" + id.Name
	}
	return string(id.Source) + ":" + id.Scope + "/" + id.Name
}

// ParseToolID parses the string form of a ToolID.
func ParseToolID(s string) (ToolID, error) {
	source, rest, ok := strings.Cut(s, ":")
	if !ok || rest == "" || !slices.Contains(Sources, Source(source)) {
		return ToolID{}, xerrors.Errorf("invalid tool id %q", s)
	}
	id := ToolID{Source: Source(source), Name: rest}
	switch id.Source {
	case SourceBuiltin, SourceDynamic, SourceProvider:
		if strings.Contains(rest, "/") {
			return ToolID{}, xerrors.Errorf("tool id %q: %s ids have no scope", s, source)
		}
		return id, nil
	}
	scope, name, ok := strings.Cut(rest, "/")
	if !ok || scope == "" || name == "" {
		return ToolID{}, xerrors.Errorf("tool id %q: %s ids need <scope>/<name>", s, source)
	}
	if id.Source != SourceMCPWorkspace {
		if _, err := uuid.Parse(scope); err != nil {
			return ToolID{}, xerrors.Errorf("tool id %q: scope must be a server config id", s)
		}
	}
	id.Scope, id.Name = scope, name
	return id, nil
}

// Capability names an optional feature. Negotiate keeps only capabilities
// both sides support.
type Capability string

const (
	CapabilityStdin  Capability = "stdin"
	CapabilityAttach Capability = "attach"
	CapabilityCancel Capability = "cancel"
	CapabilityAsync  Capability = "async"
	CapabilityEvents Capability = "events"
)

// Hello is the first message of a CLI connection.
type Hello struct {
	// Versions lists the versions the CLI supports, preferred first.
	Versions     []string     `json:"versions"`
	Capabilities []Capability `json:"capabilities"`
	Client       ClientInfo   `json:"client"`
}

type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// HelloResult is the relay's answer to Hello.
type HelloResult struct {
	Version      string       `json:"version"`
	Capabilities []Capability `json:"capabilities"`
	Limits       Limits       `json:"limits"`
}

// Limits bound what a CLI may send and how long a call may run.
type Limits struct {
	MaxRequestBytes    int64 `json:"max_request_bytes"`
	MaxResultBytes     int64 `json:"max_result_bytes"`
	MaxConcurrentCalls int   `json:"max_concurrent_calls"`
	CallTimeoutMS      int64 `json:"call_timeout_ms"`
}

// Negotiate picks Version if the CLI supports it and intersects the
// capabilities in the server's order.
func Negotiate(hello Hello, server []Capability, limits Limits) (HelloResult, *Error) {
	if !slices.Contains(hello.Versions, Version) {
		return HelloResult{}, NewError(ErrorVersionMismatch,
			"the CLI supports "+strings.Join(hello.Versions, ", ")+" but the workspace needs "+Version)
	}
	result := HelloResult{Version: Version, Capabilities: []Capability{}, Limits: limits}
	for _, capability := range server {
		if slices.Contains(hello.Capabilities, capability) {
			result.Capabilities = append(result.Capabilities, capability)
		}
	}
	return result, nil
}

// Grant binds a CLI channel to one bash process of one call. Each field
// must match on every request. The grant carries no secret.
type Grant struct {
	ActorID        uuid.UUID `json:"actor_id"`
	OrganizationID uuid.UUID `json:"organization_id"`
	ChatID         uuid.UUID `json:"chat_id"`
	AgentID        uuid.UUID `json:"agent_id"`
	WorkspaceID    uuid.UUID `json:"workspace_id"`
	// ProcessID is the agent process ID of the bash command.
	ProcessID string `json:"process_id"`
	// PolicyDigest is the digest of the catalog the grant may reach, so a
	// later mode or policy change cannot widen it.
	PolicyDigest string `json:"policy_digest"`
	// ParentCallID is the provider call ID of the outer bash call.
	ParentCallID string    `json:"parent_call_id"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// Whoami is the output of `coder tool whoami`.
type Whoami struct {
	Version      string       `json:"version"`
	Grant        Grant        `json:"grant"`
	Capabilities []Capability `json:"capabilities"`
}

// ToolSummary is one line of `coder tool list`, sorted by name.
type ToolSummary struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Source      Source      `json:"source"`
	Disposition Disposition `json:"disposition"`
	Summary     string      `json:"summary"`
	// Deferred tools are listed and callable without find_tools.
	Deferred bool `json:"deferred,omitempty"`
}

type ListResult struct {
	Version string        `json:"version"`
	Tools   []ToolSummary `json:"tools"`
}

// DescribeResult is the output of `coder tool <name> --help --output json`.
// InputSchema is the schema the tool accepts, after provider adaptation.
type DescribeResult struct {
	Version     string          `json:"version"`
	Tool        ToolSummary     `json:"tool"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// CallRequest runs one tool. RequestID is assigned before the first
// dispatch and stays the same on retries, so a retry cannot change Input.
type CallRequest struct {
	Version   string    `json:"version"`
	RequestID uuid.UUID `json:"request_id"`
	// ToolID must name the tool the CLI resolved, so a catalog change
	// between list and call fails instead of reaching another tool.
	ToolID   string          `json:"tool_id"`
	Input    json.RawMessage `json:"input"`
	NoAttach bool            `json:"no_attach,omitempty"`
}

type CallStatus string

const (
	CallCompleted CallStatus = "completed"
	CallError     CallStatus = "error"
	CallDenied    CallStatus = "denied"
	CallCanceled  CallStatus = "canceled"
	CallUncertain CallStatus = "uncertain"
)

type CallResult struct {
	Version     string       `json:"version"`
	RequestID   uuid.UUID    `json:"request_id"`
	ToolID      string       `json:"tool_id"`
	Status      CallStatus   `json:"status"`
	Content     []Content    `json:"content,omitempty"`
	Attachments []Attachment `json:"attachments,omitempty"`
	Notices     []string     `json:"notices,omitempty"`
	Error       *Error       `json:"error,omitempty"`
}

// Content is one part of a tool result. Type is "text" or "json".
type Content struct {
	Type string          `json:"type"`
	Text string          `json:"text,omitempty"`
	JSON json.RawMessage `json:"json,omitempty"`
}

// Attachment is a file the call attached to the chat.
type Attachment struct {
	FileID    uuid.UUID `json:"file_id"`
	Name      string    `json:"name"`
	MediaType string    `json:"media_type"`
}

type ErrorCode string

const (
	ErrorUsage           ErrorCode = "usage"
	ErrorUnknownTool     ErrorCode = "unknown_tool"
	ErrorInvalidInput    ErrorCode = "invalid_input"
	ErrorTooLarge        ErrorCode = "too_large"
	ErrorStandalone      ErrorCode = "standalone_required"
	ErrorToolFailed      ErrorCode = "tool_failed"
	ErrorDenied          ErrorCode = "denied"
	ErrorUnavailable     ErrorCode = "unavailable"
	ErrorCanceled        ErrorCode = "canceled"
	ErrorTimeout         ErrorCode = "timeout"
	ErrorUncertain       ErrorCode = "uncertain"
	ErrorGrantExpired    ErrorCode = "grant_expired"
	ErrorVersionMismatch ErrorCode = "version_mismatch"
	ErrorBusy            ErrorCode = "busy"
	ErrorInternal        ErrorCode = "internal"
)

// ExitCode maps an error to the CLI exit code: 2 when the input was wrong,
// 1 otherwise.
func (c ErrorCode) ExitCode() int {
	switch c {
	case ErrorUsage, ErrorUnknownTool, ErrorInvalidInput, ErrorTooLarge, ErrorStandalone:
		return ExitUsage
	default:
		return ExitToolError
	}
}

// Retryable reports whether the same request may be sent again. An
// uncertain call is never retried, because its effect may have happened.
func (c ErrorCode) Retryable() bool {
	return c == ErrorBusy || c == ErrorUnavailable
}

type Error struct {
	Code      ErrorCode `json:"code"`
	Message   string    `json:"message"`
	ExitCode  int       `json:"exit_code"`
	Retryable bool      `json:"retryable"`
}

func NewError(code ErrorCode, message string) *Error {
	return &Error{Code: code, Message: message, ExitCode: code.ExitCode(), Retryable: code.Retryable()}
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

// CancelRequest asks the relay to cancel a running call.
type CancelRequest struct {
	Version   string       `json:"version"`
	RequestID uuid.UUID    `json:"request_id"`
	Reason    CancelReason `json:"reason"`
}

type CancelReason string

const (
	CancelSignal        CancelReason = "signal"
	CancelTurnInterrupt CancelReason = "turn_interrupted"
	CancelTimeout       CancelReason = "timeout"
	CancelGrantRevoked  CancelReason = "grant_revoked"
)

// CancelResult reports the call's state after the cancel. A call that
// already finished keeps its status, and a call whose effect may have
// started becomes uncertain.
type CancelResult struct {
	Version   string     `json:"version"`
	RequestID uuid.UUID  `json:"request_id"`
	Status    CallStatus `json:"status"`
}

// JournalKey identifies one nested call. Two identical calls get distinct
// RequestIDs.
type JournalKey struct {
	OrganizationID     uuid.UUID `json:"organization_id"`
	ChatID             uuid.UUID `json:"chat_id"`
	AssistantMessageID int64     `json:"assistant_message_id"`
	ProviderCallID     string    `json:"provider_call_id"`
	RequestID          uuid.UUID `json:"request_id"`
}

type EventState string

const (
	EventStarted    EventState = "started"
	EventAssociated EventState = "associated"
	EventDelivery   EventState = "delivery"
	EventCompleted  EventState = "completed"
	EventDenied     EventState = "denied"
	EventCanceled   EventState = "canceled"
	EventUncertain  EventState = "uncertain"
)

// Terminal reports whether the state is the call's outcome. Each call has
// exactly one.
func (s EventState) Terminal() bool {
	return s == EventCompleted || s == EventDenied || s == EventCanceled || s == EventUncertain
}

// ValidTransition reports whether next may follow prev for one key; prev is
// empty for the first event. A call starts once, gains associations and
// ends with one outcome. A denied call may end before it starts. Delivery
// records each hand-off of the outcome to the CLI, so a reconnect shows as
// another attempt.
func ValidTransition(prev, next EventState) bool {
	switch {
	case prev == "":
		return next == EventStarted || next == EventDenied
	case prev.Terminal() || prev == EventDelivery:
		return next == EventDelivery
	default:
		return next == EventAssociated || next.Terminal()
	}
}

// Event is one ordered journal record. Seq increases by one per key.
type Event struct {
	Version     string       `json:"version"`
	Key         JournalKey   `json:"key"`
	Seq         int64        `json:"seq"`
	State       EventState   `json:"state"`
	At          time.Time    `json:"at"`
	ToolID      string       `json:"tool_id"`
	Association *Association `json:"association,omitempty"`
	// Attempt counts deliveries of the result to the CLI, from 1.
	Attempt int `json:"attempt,omitempty"`
	// RewrittenBy names the hook that rewrote the input, if any.
	RewrittenBy string `json:"rewritten_by,omitempty"`
	Error       *Error `json:"error,omitempty"`
}

// Association links a call to what it created: a child chat, a run or a
// process.
type Association struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}
