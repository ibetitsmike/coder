package codersdk

import (
	"time"

	"github.com/google/uuid"
)

// ForkComputeBinding delegates one operation to a specific identity.
type ForkComputeBinding struct {
	ID         uuid.UUID `json:"id" format:"uuid"`
	InstanceID uuid.UUID `json:"instance_id" format:"uuid"`
	Consumer   string    `json:"consumer"`
	Operation  string    `json:"operation"`
	Scope      string    `json:"scope"`
	ExpiresAt  time.Time `json:"expires_at" format:"date-time"`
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

// ForkComputeInventory includes external instances only on the first page.
type ForkComputeInventory struct {
	CanManage      bool                  `json:"can_manage"`
	Instances      []ForkComputeInstance `json:"instances"`
	WorkspaceCount int64                 `json:"workspace_count"`
}
