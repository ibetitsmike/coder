package forkcompute

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
)

// Registry contains only built-in protocol versions. A missing entry never
// falls back to another version, including when reading an old catalog.
type Registry map[string]Adapter

// NewRegistry rejects ambiguous protocol versions at startup.
func NewRegistry(adapters ...Adapter) Registry {
	r := make(Registry, len(adapters))
	for _, a := range adapters {
		if r[a.Type()] != nil || a.Type() == "" {
			panic("invalid compute adapter registration")
		}
		r[a.Type()] = a
	}
	return r
}

// Decode rejects unknown adapter settings instead of silently weakening policy.
func Decode(data json.RawMessage, v any) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || (data[0] != '{' && data[0] != '[') || !json.Valid(data) {
		return ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

// ErrInvalid deliberately does not disclose any submitted settings.
var (
	ErrInvalid = errors.New("invalid compute configuration or grant")
	label      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)
)

// Catalog is updated by organization-scoped compare-and-swap. Bindings are
// removed, never resurrected, when the target or trust policy changes.
type Catalog struct {
	Profiles     []Profile                 `json:"profiles"`
	Instances    []Instance                `json:"instances"`
	Bindings     []Delegation              `json:"bindings"`
	Observations map[uuid.UUID]Observation `json:"observations"`
	Frozen       map[uuid.UUID]bool        `json:"frozen"`
}

// Delegation pins membership and, for isolated task execution, the authenticated
// runner's key ID and the delegated user's active turn. No key material is stored.
type Delegation struct {
	Binding
	Membership  string    `json:"membership"`
	TaskID      uuid.UUID `json:"task_id,omitempty"`
	RunnerKeyID string    `json:"runner_key_id,omitempty"`
	Turn        string    `json:"turn,omitempty"`
}

// Approve records a new immutable revision without moving existing instances.
func (c *Catalog) Approve(r Registry, p Profile) error {
	a := r[p.Type]
	if p.OrganizationID == uuid.Nil || !label.MatchString(p.Name) || !label.MatchString(p.Operator) || len(p.Limits) > 128 || p.Version < 1 || a == nil || a.ValidateProfile(p) != nil {
		return ErrInvalid
	}
	for _, v := range c.Profiles {
		if v.Name == p.Name && (v.Version >= p.Version || v.Type != p.Type) {
			return ErrInvalid
		}
	}
	c.Profiles = append(c.Profiles, p)
	return nil
}

func (c Catalog) resolve(r Registry, i Instance) (Adapter, Profile, error) {
	for _, p := range c.Profiles {
		if p.OrganizationID != i.OrganizationID || p.Name != i.Profile || p.Version != i.Version {
			continue
		}
		if a := p.adapter(r, i); a != nil {
			return a, p, nil
		}
		break
	}
	return nil, Profile{}, ErrInvalid
}

func (p Profile) adapter(r Registry, i Instance) Adapter {
	a := r[p.Type]
	if a == nil || a.ValidateProfile(p) != nil || a.ValidateInstance(p, i) != nil {
		return nil
	}
	return a
}

// Connect attaches an external instance or completes a frozen handover. The
// operator, not coderd, must first back up, copy, verify and invalidate keys.
func (c *Catalog) Connect(r Registry, i Instance) error {
	if i.ID == uuid.Nil || !label.MatchString(i.Name) {
		return ErrInvalid
	}
	_, profile, err := c.resolve(r, i)
	if err != nil {
		return err
	}
	for n, v := range c.Instances {
		if v.ID == i.ID {
			if !c.Frozen[i.ID] || v.OrganizationID != i.OrganizationID || v.Name != i.Name || v.Profile != profile.Name || i.Version <= v.Version {
				return ErrInvalid
			}
			c.Instances[n] = i
			delete(c.Frozen, i.ID)
			delete(c.Observations, i.ID)
			return nil
		}
		if v.Name == i.Name {
			return ErrInvalid
		}
	}
	c.Instances = append(c.Instances, i)
	return nil
}

// Freeze disconnects without deleting operator data. This must work even if
// a particular adapter or its credentials are no longer installed.
func (c *Catalog) Freeze(org, id uuid.UUID) error {
	for _, i := range c.Instances {
		if i.ID == id && i.OrganizationID == org {
			if c.Frozen == nil {
				c.Frozen = make(map[uuid.UUID]bool)
			}
			c.Frozen[id] = true
			c.Bindings = slices.DeleteFunc(c.Bindings, func(d Delegation) bool { return d.InstanceID == id })
			return nil
		}
	}
	return ErrInvalid
}

// Target returns the approved version for a live instance.
func (c Catalog) Target(r Registry, org, id uuid.UUID) (Adapter, Grant, error) {
	for _, i := range c.Instances {
		if i.ID != id || i.OrganizationID != org || c.Frozen[id] {
			continue
		}
		a, p, err := c.resolve(r, i)
		if err != nil {
			break
		}
		return a, Grant{Profile: p, Instance: i}, nil
	}
	return nil, Grant{}, ErrInvalid
}

// Bind authorizes only the requested operation, never an entire adapter.
func (c *Catalog) Bind(r Registry, org uuid.UUID, d Delegation) error {
	if d.ID == uuid.Nil || d.Membership == "" || !d.ExpiresAt.After(time.Now()) || len(d.Scope) > 512 || d.Scope == "" {
		return ErrInvalid
	}
	if _, err := uuid.Parse(d.Consumer); err != nil {
		return ErrInvalid
	}
	if d.TaskID != uuid.Nil && (d.RunnerKeyID == "" || d.Turn == "") {
		return ErrInvalid
	}
	a, g, err := c.Target(r, org, d.InstanceID)
	if err != nil || !slices.Contains(a.Operations(), d.Operation) || a.ValidateBinding(g.Profile, g.Instance, d) != nil {
		return ErrInvalid
	}
	c.Bindings = append(c.Bindings, d)
	return nil
}

// Revoke removes a binding, including one for an unsupported version.
func (c *Catalog) Revoke(id uuid.UUID) error {
	n := len(c.Bindings)
	c.Bindings = slices.DeleteFunc(c.Bindings, func(d Delegation) bool { return d.ID == id })
	if n == len(c.Bindings) {
		return ErrInvalid
	}
	return nil
}

// Authorize resolves identity and policy again for every use, including renewal.
func (c Catalog) Authorize(r Registry, org, id, user uuid.UUID, check func(Delegation) bool) (Adapter, Grant, error) {
	for _, d := range c.Bindings {
		if d.ID != id {
			continue
		}
		a, g, err := c.Target(r, org, d.InstanceID)
		if err != nil || !d.authorized(a, g.Profile, g.Instance, user, check) {
			break
		}
		g.Binding = d.Binding
		g.UserID = user
		return a, g, nil
	}
	return nil, Grant{}, ErrInvalid
}

func (d Delegation) authorized(a Adapter, p Profile, i Instance, user uuid.UUID, check func(Delegation) bool) bool {
	return d.Consumer == user.String() && d.ExpiresAt.After(time.Now()) &&
		slices.Contains(a.Operations(), d.Operation) && a.ValidateBinding(p, i, d) == nil && check(d)
}

// Item is the safe inventory projection. Never serialize adapter settings,
// execution proofs or private operator configuration into it.
type Item struct {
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
	Observation
	Operations []string  `json:"operations"`
	Bindings   []Binding `json:"bindings"`
}

// Inventory shows members their currently authorized grants. Administrators
// see all stored bindings so they can revoke even expired or broken grants.
func (c Catalog) Inventory(r Registry, org, user uuid.UUID, admin bool, check func(Delegation) bool) []Item {
	type revision struct {
		name    string
		version int64
	}
	profiles := make(map[revision]Profile)
	for _, p := range c.Profiles {
		if p.OrganizationID == org {
			profiles[revision{p.Name, p.Version}] = p
		}
	}
	bindings := make(map[uuid.UUID][]Delegation)
	for _, d := range c.Bindings {
		if admin || d.Consumer == user.String() {
			bindings[d.InstanceID] = append(bindings[d.InstanceID], d)
		}
	}
	items := []Item{}
	for _, i := range c.Instances {
		if i.OrganizationID != org || (!admin && len(bindings[i.ID]) == 0) {
			continue
		}
		p, found := profiles[revision{i.Profile, i.Version}]
		var a Adapter
		if found && !c.Frozen[i.ID] {
			a = p.adapter(r, i)
		}
		item := Item{
			ID: i.ID, Name: i.Name, Owner: org.String(), Profile: i.Profile, Version: i.Version,
			Type: "unknown", Management: "external", Lifetime: "until retirement",
			Observation: c.Observations[i.ID], Operations: []string{}, Bindings: []Binding{},
		}
		if a == nil || item.Health == "" || item.ObservedAt.After(time.Now()) || time.Since(item.ObservedAt) > 5*time.Minute {
			item.Health = "unknown"
		}
		if c.Frozen[i.ID] {
			item.Health = "disconnected"
		}
		if a != nil || (found && c.Frozen[i.ID]) {
			item.Type = p.Type
			item.Operator = p.Operator
			item.Limits = p.Limits
			if admin && a != nil {
				item.Operations = a.Operations()
			}
		}
		for _, d := range bindings[i.ID] {
			if !admin {
				if a == nil || !d.authorized(a, p, i, user, check) {
					continue
				}
				if !slices.Contains(item.Operations, d.Operation) {
					item.Operations = append(item.Operations, d.Operation)
				}
			}
			item.Bindings = append(item.Bindings, d.Binding)
		}
		if admin || len(item.Bindings) > 0 {
			items = append(items, item)
		}
	}
	return items
}
