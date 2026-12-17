package codersdk

import (
	"time"

	"github.com/google/uuid"
)

// ForkComputeBinding delegates one operation to a specific identity.
type ForkComputeBinding struct {
	ID         uuid.UUID `json:"id"`
	InstanceID uuid.UUID `json:"instance_id"`
	Consumer   string    `json:"consumer"`
	Operation  string    `json:"operation"`
	Scope      string    `json:"scope"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// ForkComputeObservation records the last attempted probe, not the last successful one.
type ForkComputeObservation struct {
	Health     string    `json:"health"`
	ObservedAt time.Time `json:"observed_at,omitempty,omitzero"`
	Usage      *int64    `json:"usage,omitempty"`
	Cost       *int64    `json:"cost,omitempty"`
}

// ForkComputeInstance excludes adapter settings and execution proofs.
type ForkComputeInstance struct {
	ID         uuid.UUID `json:"id"`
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
