// Package forkcompute authorizes operations against versioned, built-in compute adapters.
package forkcompute

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// Adapter implements one version of a protocol. Execute receives only an
// authorized request. Only the adapter may deliver credentials to a consumer.
type Adapter interface {
	Type() string
	Operations() []string
	ValidateProfile(Profile) error
	ValidateInstance(Profile, Instance) error
	ValidateBinding(Profile, Instance, Delegation) error
	Probe(context.Context, Profile, Instance) (Observation, error)
	Execute(http.ResponseWriter, *http.Request, Grant)
}

// Profile is immutable and contains only non-secret configuration.
type Profile struct {
	OrganizationID uuid.UUID       `json:"organization_id"`
	Name           string          `json:"name"`
	Version        int64           `json:"version"`
	Type           string          `json:"type"`
	Operator       string          `json:"operator"`
	Limits         string          `json:"limits"`
	Settings       json.RawMessage `json:"settings"`
}

// Instance pins a single approved profile revision.
type Instance struct {
	ID             uuid.UUID       `json:"id"`
	OrganizationID uuid.UUID       `json:"organization_id"`
	Name           string          `json:"name"`
	Profile        string          `json:"profile"`
	Version        int64           `json:"version"`
	Settings       json.RawMessage `json:"settings"`
}

// Binding delegates one operation to a specific identity.
type Binding struct {
	ID         uuid.UUID `json:"id"`
	InstanceID uuid.UUID `json:"instance_id"`
	Consumer   string    `json:"consumer"`
	Operation  string    `json:"operation"`
	Scope      string    `json:"scope"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// Observation records the last attempted probe, not the last successful one.
type Observation struct {
	Health     string    `json:"health"`
	ObservedAt time.Time `json:"observed_at,omitzero"`
	Usage      *int64    `json:"usage,omitempty"`
	Cost       *int64    `json:"cost,omitempty"`
}

// Grant is resolved server-side on every request.
type Grant struct {
	Profile  Profile
	Instance Instance
	Binding  Binding
	Admin    bool
	UserID   uuid.UUID
	Path     string
}
