package codersdk

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// ForkComputeBindingStatus says whether a binding can be used now.
type ForkComputeBindingStatus string

const (
	ForkComputeBindingActive  ForkComputeBindingStatus = "active"
	ForkComputeBindingExpired ForkComputeBindingStatus = "expired"
	// ForkComputeBindingMembershipChanged means that the consumer is no longer an
	// active member with the roles held when the binding was created.
	ForkComputeBindingMembershipChanged ForkComputeBindingStatus = "membership_changed"
	// ForkComputeBindingTurnEnded means that the chat turn of a task grant is over.
	ForkComputeBindingTurnEnded ForkComputeBindingStatus = "turn_ended"
)

// ForkComputeBinding delegates one operation to a specific identity.
type ForkComputeBinding struct {
	ID         uuid.UUID `json:"id" format:"uuid"`
	InstanceID uuid.UUID `json:"instance_id" format:"uuid"`
	Consumer   string    `json:"consumer"`
	Operation  string    `json:"operation"`
	Scope      string    `json:"scope"`
	ExpiresAt  time.Time `json:"expires_at" format:"date-time"`
	// Status is set only in an administrator's inventory.
	Status ForkComputeBindingStatus `json:"status,omitempty"`
}

// ForkComputeObservation reflects the latest build for a workspace or the
// latest probe attempt for an external instance, including a failed probe.
type ForkComputeObservation struct {
	Health     string    `json:"health"`
	ObservedAt time.Time `json:"observed_at,omitempty,omitzero" format:"date-time"`
	// Usage is measured in bytes. An omitted value means unreported usage.
	Usage *int64 `json:"usage,omitempty"`
	// Cost is measured in millionths of a US dollar. Omitted cost is unknown.
	Cost *int64 `json:"cost,omitempty"`
}

// ForkComputeInstance excludes adapter settings and execution proofs.
type ForkComputeInstance struct {
	ID         uuid.UUID `json:"id" format:"uuid"`
	Name       string    `json:"name"`
	Type       string    `json:"type"`
	Profile    string    `json:"profile"`
	Version    int64     `json:"version"`
	Operator   string    `json:"operator"`
	Limits     string    `json:"limits"`
	Owner      string    `json:"owner"`
	Management string    `json:"management"`
	Lifetime   string    `json:"lifetime"`
	ForkComputeObservation
	Operations []string             `json:"operations"`
	Bindings   []ForkComputeBinding `json:"bindings"`
}

// ForkComputeProfile is an approved, immutable adapter configuration version.
// Its settings are not returned.
type ForkComputeProfile struct {
	Name     string `json:"name"`
	Version  int64  `json:"version"`
	Type     string `json:"type"`
	Operator string `json:"operator"`
	Limits   string `json:"limits"`
}

// ForkComputeProfileRequest approves a profile version. Settings depend on the
// type and must not contain credentials.
type ForkComputeProfileRequest struct {
	ForkComputeProfile
	Settings json.RawMessage `json:"settings"`
}

// ForkComputeInstanceRequest connects an instance to an approved profile
// version. ID reconnects a disconnected instance and is otherwise omitted.
type ForkComputeInstanceRequest struct {
	ID       uuid.UUID       `json:"id,omitempty,omitzero" format:"uuid"`
	Name     string          `json:"name"`
	Profile  string          `json:"profile"`
	Version  int64           `json:"version"`
	Settings json.RawMessage `json:"settings"`
}

// ForkComputeBindingRequest grants one operation to an organization member.
// TaskID and RunnerKeyID limit the grant to the current turn of a chat.
type ForkComputeBindingRequest struct {
	InstanceID  uuid.UUID `json:"instance_id" format:"uuid"`
	Consumer    string    `json:"consumer"`
	Operation   string    `json:"operation"`
	Scope       string    `json:"scope"`
	ExpiresAt   time.Time `json:"expires_at" format:"date-time"`
	TaskID      uuid.UUID `json:"task_id,omitempty,omitzero" format:"uuid"`
	RunnerKeyID string    `json:"runner_key_id,omitempty"`
}

// ForkComputeInventory includes external instances only on the first page.
type ForkComputeInventory struct {
	CanManage      bool                  `json:"can_manage"`
	Instances      []ForkComputeInstance `json:"instances"`
	WorkspaceCount int64                 `json:"workspace_count"`
	// Profiles and Types are empty unless the caller can manage compute.
	Profiles []ForkComputeProfile `json:"profiles"`
	Types    []string             `json:"types"`
}
