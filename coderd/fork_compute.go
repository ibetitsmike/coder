package coderd

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ammario/tlru"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/forkcompute"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/codersdk"
)

type computeAPI struct {
	*API
	adapters        forkcompute.Registry
	gatewayCatalogs *tlru.Cache[uuid.UUID, gatewayCatalog]
}

// Gateway requests may share read-only catalog snapshots, not authorization decisions.
type gatewayCatalog struct {
	revision int64
	catalog  forkcompute.Catalog
}

func (api *API) forkComputeProtocol(next http.Handler) http.Handler {
	if !api.Experiments.Enabled(codersdk.ExperimentForkCompute) {
		return next
	}
	return forkcompute.ModuleProtocol(next)
}

func (api *API) registerForkCompute(r chi.Router, key, login func(http.Handler) http.Handler) {
	var adapters []forkcompute.Adapter
	if api.Experiments.Enabled(codersdk.ExperimentForkCompute) {
		adapters = append([]forkcompute.Adapter{forkcompute.NewGit(), forkcompute.NewModules()}, forkcompute.NewApps()...)
	}
	c := computeAPI{
		API:             api,
		adapters:        forkcompute.NewRegistry(adapters...),
		gatewayCatalogs: tlru.New[uuid.UUID](tlru.ConstantCost[gatewayCatalog], 4),
	}
	gate := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !api.Experiments.Enabled(codersdk.ExperimentForkCompute) {
				httpapi.RouteNotFound(w)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			next.ServeHTTP(w, r)
		})
	}
	r.With(gate).Post("/compute/gateway/{organization}/{binding}/*", c.gateway)
	r.Route("/organizations/{organization}/compute", func(r chi.Router) {
		r.Use(gate, func(next http.Handler) http.Handler {
			regular, redirect := key(next), login(next)
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/login") {
					redirect.ServeHTTP(w, r)
					return
				}
				regular.ServeHTTP(w, r)
			})
		}, httpmw.ExtractOrganizationParam(api.Database))
		r.Get("/", c.wrap(false, c.inventory))
		r.Post("/profiles", c.wrap(true, c.approve))
		r.Post("/instances", c.wrap(true, c.connect))
		r.Delete("/instances/{instance}", c.wrap(true, c.freeze))
		r.Post("/bindings", c.wrap(true, c.bind))
		r.Delete("/bindings/{binding}", c.wrap(true, c.revoke))
		r.Post("/probes/{instance}", c.wrap(true, c.probe))
		r.Post("/manage/{instance}", c.wrap(true, c.manage))
		r.Post("/manage/{instance}/*", c.wrap(true, c.manage))
		r.Post("/execute/{binding}", c.wrap(false, c.execute))
		r.Post("/execute/{binding}/*", c.wrap(false, c.execute))
		r.Get("/execute/{binding}/*", c.wrap(false, c.execute))
		r.Get("/templates/{version}/modules", c.wrap(true, c.modules))
	})
}

type computeSession struct {
	org, user uuid.UUID
	key       string
	admin     bool
	store     forkdb.Store
	revision  int64
	catalog   forkcompute.Catalog
}

func (c computeAPI) load(ctx context.Context, org, user uuid.UUID) (*computeSession, error) {
	store, err := forkdb.From(c.Database)
	if err != nil {
		return nil, err
	}
	s := &computeSession{org: org, user: user, store: store}
	row, err := store.GetComputeCatalog(ctx, org)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	s.revision = row.Revision
	return s, forkcompute.Decode(row.Catalog, &s.catalog)
}

func (c computeAPI) wrap(manage bool, handle func(http.ResponseWriter, *http.Request, *computeSession)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		org := httpmw.OrganizationParam(r)
		key := httpmw.APIKey(r)
		actor := httpmw.UserAuthorization(r.Context())
		member, err := actor.HasOrganizationMembership(org.ID)
		admin := c.HTTPAuth.Authorizer.Authorize(r.Context(), actor, policy.ActionUpdate, org.RBACObject()) == nil
		if err != nil || !member || !c.Authorize(r, policy.ActionRead, org) || (manage && !admin) {
			httpapi.Forbidden(w)
			return
		}
		s, err := c.load(r.Context(), org.ID, key.UserID)
		if err != nil {
			httpapi.InternalServerError(w, errors.New("compute catalog unavailable"))
			return
		}
		s.key = key.ID
		s.admin = admin
		c.Logger.Info(r.Context(), "compute request", slog.F("organization_id", org.ID), slog.F("user_id", key.UserID), slog.F("route", chi.RouteContext(r.Context()).RoutePattern()), slog.F("method", r.Method))
		handle(w, r, s)
	}
}

func (c computeAPI) save(w http.ResponseWriter, r *http.Request, s *computeSession, response any) {
	data, err := json.Marshal(s.catalog)
	if err != nil || len(data) > 8<<20 {
		http.Error(w, "invalid compute catalog", http.StatusBadRequest)
		return
	}
	rev, err := s.store.CompareAndSwapComputeCatalog(r.Context(), forkdb.CompareAndSwapComputeCatalogParams{OrganizationID: s.org, Revision: s.revision, Catalog: data})
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "catalog changed; retry", http.StatusConflict)
		return
	}
	if err != nil {
		httpapi.InternalServerError(w, errors.New("cannot save compute catalog"))
		return
	}
	c.Logger.Info(r.Context(), "compute catalog updated", slog.F("organization_id", s.org), slog.F("user_id", s.user), slog.F("revision", rev))
	if response == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	httpapi.Write(r.Context(), w, http.StatusCreated, response)
}

func computeRead(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil || forkcompute.Decode(body, v) != nil {
		http.Error(w, "invalid compute request", http.StatusBadRequest)
		return false
	}
	return true
}

func computeID(r *http.Request, param string) uuid.UUID {
	id, _ := uuid.Parse(chi.URLParam(r, param))
	return id
}

// @Summary List compute instances
// @Description List authorized external instances and native workspaces in this organization.
// @ID list-compute-instances
// @Security CoderSessionToken
// @Tags Organizations
// @Produce json
// @Param organization path string true "Organization ID or name"
// @Param limit query int false "Workspace page size, default and maximum 50"
// @Param offset query int false "Workspace offset. External instances appear at offset zero only."
// @Success 200 {object} codersdk.ForkComputeInventory
// @Router /api/v2/organizations/{organization}/compute [get]
// @x-apidocgen {"skip": true}
func (c computeAPI) inventory(w http.ResponseWriter, r *http.Request, s *computeSession) {
	page, ok := ParsePagination(w, r)
	if !ok {
		return
	}
	const maxWorkspaces = 50
	if page.Limit == 0 || page.Limit > maxWorkspaces {
		page.Limit = maxWorkspaces
	}
	items := []codersdk.ForkComputeInstance{}
	if page.Offset == 0 {
		items = s.catalog.Inventory(c.adapters, s.org, s.user, s.admin, c.check(r.Context(), s))
		if s.admin {
			if err := c.setBindingStatus(r.Context(), s, items); err != nil {
				httpapi.InternalServerError(w, errors.New("cannot list members"))
				return
			}
		}
	}
	rows, err := c.Database.GetWorkspaces(r.Context(), database.GetWorkspacesParams{
		OrganizationID: s.org, RequesterID: s.user,
		Limit: int32(page.Limit), Offset: int32(page.Offset), WithSummary: true,
	})
	if err != nil || len(rows) == 0 {
		httpapi.InternalServerError(w, errors.New("cannot list workspaces"))
		return
	}
	for _, row := range rows {
		if row.OrganizationID != s.org || row.Deleted || row.ID == uuid.Nil {
			continue
		}
		health := "unknown"
		if row.LatestBuildError.Valid && row.LatestBuildError.String != "" {
			health = "degraded"
		}
		items = append(items, codersdk.ForkComputeInstance{
			ID: row.ID, Name: row.Name, Type: "workspace/v1", Profile: row.TemplateName, Version: 1,
			Operator: "Coder", Management: "native", Owner: row.OwnerUsername, Lifetime: "workspace",
			ForkComputeObservation: forkcompute.Observation{Health: health, ObservedAt: row.LatestBuildCompletedAt.Time},
			Operations:             []string{}, Bindings: []forkcompute.Binding{},
		})
	}
	profiles, types := []codersdk.ForkComputeProfile{}, []string{}
	if s.admin {
		types = slices.Sorted(maps.Keys(c.adapters))
		for _, p := range s.catalog.Profiles {
			profiles = append(profiles, codersdk.ForkComputeProfile{
				Name: p.Name, Version: p.Version, Type: p.Type, Operator: p.Operator, Limits: p.Limits,
			})
		}
	}
	httpapi.Write(r.Context(), w, http.StatusOK, codersdk.ForkComputeInventory{
		CanManage: s.admin, Instances: items, WorkspaceCount: rows[0].Count,
		Profiles: profiles, Types: types,
	})
}

// @Summary Approve compute profile
// @Description Add an immutable adapter profile version without changing existing instances.
// @ID approve-compute-profile
// @Security CoderSessionToken
// @Tags Organizations
// @Accept json
// @Param organization path string true "Organization ID or name"
// @Param request body codersdk.ForkComputeProfileRequest true "Profile"
// @Success 204
// @Router /api/v2/organizations/{organization}/compute/profiles [post]
// @x-apidocgen {"skip": true}
func (c computeAPI) approve(w http.ResponseWriter, r *http.Request, s *computeSession) {
	var req codersdk.ForkComputeProfileRequest
	if !computeRead(w, r, &req) {
		return
	}
	p := forkcompute.Profile{
		OrganizationID: s.org, Name: req.Name, Version: req.Version, Type: req.Type,
		Operator: req.Operator, Limits: req.Limits, Settings: req.Settings,
	}
	if s.catalog.Approve(c.adapters, p) != nil {
		http.Error(w, "invalid or duplicate profile", 400)
		return
	}
	c.save(w, r, s, nil)
}

// @Summary Connect compute instance
// @Description Connect an external instance or reattach a disconnected ID to a newer approved profile.
// @ID connect-compute-instance
// @Security CoderSessionToken
// @Tags Organizations
// @Accept json
// @Produce json
// @Param organization path string true "Organization ID or name"
// @Param request body codersdk.ForkComputeInstanceRequest true "Instance"
// @Success 201 {object} map[string]string
// @Router /api/v2/organizations/{organization}/compute/instances [post]
// @x-apidocgen {"skip": true}
func (c computeAPI) connect(w http.ResponseWriter, r *http.Request, s *computeSession) {
	var req codersdk.ForkComputeInstanceRequest
	if !computeRead(w, r, &req) {
		return
	}
	i := forkcompute.Instance{
		ID: req.ID, OrganizationID: s.org, Name: req.Name,
		Profile: req.Profile, Version: req.Version, Settings: req.Settings,
	}
	if i.ID == uuid.Nil {
		i.ID = uuid.New()
	} else if !s.catalog.Frozen[i.ID] {
		http.Error(w, "instance is not disconnected", 400)
		return
	}
	if s.catalog.Connect(c.adapters, i) != nil {
		http.Error(w, "invalid instance or profile", 400)
		return
	}
	c.save(w, r, s, map[string]string{"id": i.ID.String()})
}

// @Summary Disconnect compute instance
// @Description Freeze access and revoke every binding without uninstalling or purging data.
// @ID disconnect-compute-instance
// @Security CoderSessionToken
// @Tags Organizations
// @Param organization path string true "Organization ID or name"
// @Param instance path string true "Instance ID" format(uuid)
// @Success 204
// @Router /api/v2/organizations/{organization}/compute/instances/{instance} [delete]
// @x-apidocgen {"skip": true}
func (c computeAPI) freeze(w http.ResponseWriter, r *http.Request, s *computeSession) {
	if s.catalog.Freeze(s.org, computeID(r, "instance")) != nil {
		httpapi.RouteNotFound(w)
		return
	}
	c.save(w, r, s, nil)
}

// @Summary Revoke compute binding
// @Description Prevent renewal of one compute permission.
// @ID revoke-compute-binding
// @Security CoderSessionToken
// @Tags Organizations
// @Param organization path string true "Organization ID or name"
// @Param binding path string true "Binding ID" format(uuid)
// @Success 204
// @Router /api/v2/organizations/{organization}/compute/bindings/{binding} [delete]
// @x-apidocgen {"skip": true}
func (c computeAPI) revoke(w http.ResponseWriter, r *http.Request, s *computeSession) {
	if s.catalog.Revoke(computeID(r, "binding")) != nil {
		httpapi.RouteNotFound(w)
		return
	}
	c.save(w, r, s, nil)
}

// @Summary Probe compute instance
// @Description Refresh the observation without deleting an unreachable instance.
// @ID probe-compute-instance
// @Security CoderSessionToken
// @Tags Organizations
// @Param organization path string true "Organization ID or name"
// @Param instance path string true "Instance ID" format(uuid)
// @Success 204
// @Router /api/v2/organizations/{organization}/compute/probes/{instance} [post]
// @x-apidocgen {"skip": true}
func (c computeAPI) probe(w http.ResponseWriter, r *http.Request, s *computeSession) {
	id := computeID(r, "instance")
	a, g, err := s.catalog.Target(c.adapters, s.org, id)
	if err != nil {
		httpapi.RouteNotFound(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	obs, err := a.Probe(ctx, g.Profile, g.Instance)
	if err != nil {
		obs = forkcompute.Observation{Health: "degraded"}
	}
	obs.ObservedAt = time.Now().UTC()
	if s.catalog.Observations == nil {
		s.catalog.Observations = make(map[uuid.UUID]forkcompute.Observation)
	}
	s.catalog.Observations[id] = obs
	c.save(w, r, s, nil)
}

func (c computeAPI) membership(ctx context.Context, org, user uuid.UUID) (string, bool) {
	if user == uuid.Nil {
		return "", false
	}
	rows, err := c.Database.OrganizationMembers(ctx, database.OrganizationMembersParams{OrganizationID: org, UserID: user})
	if err != nil || len(rows) != 1 || rows[0].Status != database.UserStatusActive {
		return "", false
	}
	m := rows[0].OrganizationMember
	if m.OrganizationID != org || m.UserID != user {
		return "", false
	}
	return membershipStamp(rows[0]), rows[0].IsServiceAccount
}

// Restoring the same roles restores the stamp. Removing and adding the member
// again does not.
func membershipStamp(row database.OrganizationMembersRow) string {
	m := row.OrganizationMember
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprint(m.CreatedAt.UnixMicro(), m.UpdatedAt.UnixMicro(), m.Roles, row.GlobalRoles))))
}

// setBindingStatus tells administrators which of the listed bindings still work.
func (c computeAPI) setBindingStatus(ctx context.Context, s *computeSession, items []codersdk.ForkComputeInstance) error {
	if len(s.catalog.Bindings) == 0 {
		return nil
	}
	rows, err := c.Database.OrganizationMembers(ctx, database.OrganizationMembersParams{OrganizationID: s.org})
	if err != nil {
		return err
	}
	stamps := make(map[string]string, len(rows))
	for _, row := range rows {
		if row.Status == database.UserStatusActive {
			stamps[row.OrganizationMember.UserID.String()] = membershipStamp(row)
		}
	}
	turns := make(map[uuid.UUID]string)
	statuses := make(map[uuid.UUID]codersdk.ForkComputeBindingStatus, len(s.catalog.Bindings))
	for _, d := range s.catalog.Bindings {
		switch {
		case !d.ExpiresAt.After(time.Now()):
			statuses[d.ID] = codersdk.ForkComputeBindingExpired
			continue
		case stamps[d.Consumer] != d.Membership:
			statuses[d.ID] = codersdk.ForkComputeBindingMembershipChanged
			continue
		case d.TaskID != uuid.Nil:
			turn, ok := turns[d.TaskID]
			if !ok {
				turn = c.turn(ctx, s.org, d.TaskID)
				turns[d.TaskID] = turn
			}
			if turn != d.Turn {
				statuses[d.ID] = codersdk.ForkComputeBindingTurnEnded
				continue
			}
		}
		statuses[d.ID] = codersdk.ForkComputeBindingActive
	}
	for _, item := range items {
		for n := range item.Bindings {
			item.Bindings[n].Status = statuses[item.Bindings[n].ID]
		}
	}
	return nil
}

// A task grant is valid only for the chat turn pinned at delegation. One runner
// can process several turns, and another runner can restart a turn, so a turn is
// identified by both its runner and the user message that started it.
func (c computeAPI) turn(ctx context.Context, org, task uuid.UUID) string {
	//nolint:gocritic // Resolve only the execution's identity, before assuming its owner.
	chat, err := c.Database.GetChatByID(dbauthz.AsSystemRestricted(ctx), task)
	if err != nil || chat.OrganizationID != org || chat.Archived || chat.Status != database.ChatStatusRunning || !chat.WorkerID.Valid || !chat.RunnerID.Valid {
		return ""
	}
	//nolint:gocritic // The delegated user's read access to this chat is checked below.
	start, err := c.Database.GetChatTurnStartID(dbauthz.AsSystemRestricted(ctx), database.GetChatTurnStartIDParams{ChatID: task, MessageID: math.MaxInt64})
	if err != nil {
		return ""
	}
	actor, status, err := httpmw.UserRBACSubject(ctx, c.Database, chat.OwnerID, rbac.ScopeAll)
	if err != nil || status != database.UserStatusActive || c.HTTPAuth.Authorizer.Authorize(ctx, actor, policy.ActionRead, (database.Organization{ID: org}).RBACObject()) != nil || c.HTTPAuth.Authorizer.Authorize(ctx, actor, policy.ActionRead, chat.RBACObject()) != nil {
		return ""
	}
	//nolint:gocritic // Re-check active membership as the delegated user, not the runner.
	stamp, _ := c.membership(dbauthz.As(ctx, actor), org, chat.OwnerID)
	if stamp == "" {
		return ""
	}
	return fmt.Sprintf("%s:%s:%d:%s", chat.OwnerID, chat.RunnerID.UUID, start, stamp)
}

func (c computeAPI) check(ctx context.Context, s *computeSession) func(forkcompute.Delegation) bool {
	stamp, runner := c.membership(ctx, s.org, s.user)
	turns := make(map[uuid.UUID]string)
	return func(d forkcompute.Delegation) bool {
		if stamp == "" || stamp != d.Membership {
			return false
		}
		if d.TaskID == uuid.Nil {
			return d.RunnerKeyID == ""
		}
		if !runner || s.key == "" || s.key != d.RunnerKeyID || d.Turn == "" {
			return false
		}
		turn, ok := turns[d.TaskID]
		if !ok {
			turn = c.turn(ctx, s.org, d.TaskID)
			turns[d.TaskID] = turn
		}
		return turn == d.Turn
	}
}

// @Summary Create compute binding
// @Description Delegate one operation to a current member or an isolated task runner.
// @ID create-compute-binding
// @Security CoderSessionToken
// @Tags Organizations
// @Accept json
// @Produce json
// @Param organization path string true "Organization ID or name"
// @Param request body codersdk.ForkComputeBindingRequest true "Grant"
// @Success 201 {object} codersdk.ForkComputeBinding
// @Router /api/v2/organizations/{organization}/compute/bindings [post]
// @x-apidocgen {"skip": true}
func (c computeAPI) bind(w http.ResponseWriter, r *http.Request, s *computeSession) {
	var req codersdk.ForkComputeBindingRequest
	if !computeRead(w, r, &req) {
		return
	}
	user, err := uuid.Parse(req.Consumer)
	if err != nil || user == uuid.Nil {
		http.Error(w, "invalid consumer", 400)
		return
	}
	stamp, service := c.membership(r.Context(), s.org, user)
	d := forkcompute.Delegation{
		Binding: forkcompute.Binding{
			ID: uuid.New(), InstanceID: req.InstanceID, Consumer: user.String(),
			Operation: req.Operation, Scope: req.Scope, ExpiresAt: req.ExpiresAt,
		},
		Membership: stamp, TaskID: req.TaskID, RunnerKeyID: req.RunnerKeyID,
	}
	if d.TaskID != uuid.Nil {
		if !service || d.RunnerKeyID == "" {
			httpapi.Forbidden(w)
			return
		}
		//nolint:gocritic // Verify only the public key ID for the selected organization service account.
		key, err := c.Database.GetAPIKeyByID(dbauthz.AsSystemRestricted(r.Context()), d.RunnerKeyID)
		if err != nil || key.UserID != user || key.LoginType != database.LoginTypeToken || !computeExecutionKey(key) || key.ExpiresAt.Before(d.ExpiresAt) {
			httpapi.Forbidden(w)
			return
		}
		d.Turn = c.turn(r.Context(), s.org, d.TaskID)
	} else if d.RunnerKeyID != "" {
		httpapi.Forbidden(w)
		return
	}
	if s.catalog.Bind(c.adapters, s.org, d) != nil {
		http.Error(w, "invalid binding", 400)
		return
	}
	c.save(w, r, s, d.Binding)
}

// Organization read access must not let a restricted token mint external credentials.
func computeExecutionKey(key database.APIKey) bool {
	return key.Scopes.Has(database.ApiKeyScopeCoderAll) && slices.Contains(key.AllowList, rbac.AllowListAll())
}

// @Summary Execute compute operation
// @Description Deliver only the operation and scope authorized by the current binding.
// @ID execute-compute-operation
// @Security CoderSessionToken
// @Tags Organizations
// @Accept json
// @Produce json
// @Param organization path string true "Organization ID or name"
// @Param binding path string true "Binding ID" format(uuid)
// @Param request body object true "Adapter request"
// @Success 200 {object} map[string]interface{}
// @Router /api/v2/organizations/{organization}/compute/execute/{binding} [post]
// @x-apidocgen {"skip": true}
func (c computeAPI) execute(w http.ResponseWriter, r *http.Request, s *computeSession) {
	if !computeExecutionKey(httpmw.APIKey(r)) {
		httpapi.Forbidden(w)
		return
	}
	a, g, err := s.catalog.Authorize(c.adapters, s.org, computeID(r, "binding"), s.user, c.check(r.Context(), s))
	if err != nil {
		httpapi.Forbidden(w)
		return
	}
	g.Path = chi.URLParam(r, "*")
	c.Logger.Info(r.Context(), "compute grant authorized", slog.F("organization_id", s.org), slog.F("user_id", s.user), slog.F("instance_id", g.Instance.ID), slog.F("binding_id", g.Binding.ID), slog.F("operation", g.Binding.Operation))
	a.Execute(w, r, g)
}

// @Summary Manage compute instance
// @Description Invoke an administrator operation on the approved implementation.
// @ID manage-compute-instance
// @Security CoderSessionToken
// @Tags Organizations
// @Accept json
// @Produce json
// @Param organization path string true "Organization ID or name"
// @Param instance path string true "Instance ID" format(uuid)
// @Param request body object true "Adapter request"
// @Success 200 {object} map[string]interface{}
// @Router /api/v2/organizations/{organization}/compute/manage/{instance} [post]
// @x-apidocgen {"skip": true}
func (c computeAPI) manage(w http.ResponseWriter, r *http.Request, s *computeSession) {
	a, g, err := s.catalog.Target(c.adapters, s.org, computeID(r, "instance"))
	if err != nil {
		httpapi.RouteNotFound(w)
		return
	}
	g.Admin = true
	g.UserID = s.user
	g.Path = chi.URLParam(r, "*")
	a.Execute(w, r, g)
}

func (c computeAPI) gatewayCatalog(ctx context.Context, org uuid.UUID) (forkcompute.Catalog, error) {
	if snapshot, _, ok := c.gatewayCatalogs.Get(org); ok {
		store, err := forkdb.From(c.Database)
		if err != nil {
			return forkcompute.Catalog{}, err
		}
		revision, err := store.GetComputeCatalogRevision(ctx, org)
		if err != nil {
			return forkcompute.Catalog{}, err
		}
		if revision == snapshot.revision {
			return snapshot.catalog, nil
		}
	}
	s, err := c.load(ctx, org, uuid.Nil)
	if err != nil {
		return forkcompute.Catalog{}, err
	}
	if s.revision > 0 {
		c.gatewayCatalogs.Set(org, gatewayCatalog{s.revision, s.catalog}, time.Minute)
	}
	return s.catalog, nil
}

func (c computeAPI) gateway(w http.ResponseWriter, r *http.Request) {
	org, binding := computeID(r, "organization"), computeID(r, "binding")
	if org == uuid.Nil || binding == uuid.Nil {
		httpapi.Forbidden(w)
		return
	}
	forkcompute.AppGateway(w, r, org, binding, chi.URLParam(r, "*"), func(user uuid.UUID) (forkcompute.Grant, error) {
		actor, status, err := httpmw.UserRBACSubject(r.Context(), c.Database, user, rbac.ScopeAll)
		if err != nil || status != database.UserStatusActive || c.HTTPAuth.Authorizer.Authorize(r.Context(), actor, policy.ActionRead, (database.Organization{ID: org}).RBACObject()) != nil {
			return forkcompute.Grant{}, forkcompute.ErrInvalid
		}
		//nolint:gocritic // Resolve the app session as the user authenticated by the one-time code.
		ctx := dbauthz.As(r.Context(), actor)
		catalog, err := c.gatewayCatalog(ctx, org)
		if err != nil {
			return forkcompute.Grant{}, err
		}
		_, g, err := catalog.Authorize(c.adapters, org, binding, user, c.check(ctx, &computeSession{org: org, user: user}))
		return g, err
	})
}

// @Summary Preview compute module sources
// @Description Suggest source changes for the next template import without granting publication or changing the current version.
// @ID preview-compute-module-sources
// @Security CoderSessionToken
// @Tags Organizations
// @Produce json
// @Param organization path string true "Organization ID or name"
// @Param version path string true "Template version ID" format(uuid)
// @Param host query string true "Registry hostname"
// @Success 200 {array} map[string]string
// @Router /api/v2/organizations/{organization}/compute/templates/{version}/modules [get]
// @x-apidocgen {"skip": true}
func (c computeAPI) modules(w http.ResponseWriter, r *http.Request, s *computeSession) {
	v, err := c.Database.GetTemplateVersionByID(r.Context(), computeID(r, "version"))
	if err != nil || v.OrganizationID != s.org {
		httpapi.RouteNotFound(w)
		return
	}
	//nolint:gocritic // Module metadata is system-only; the template version was authorized above.
	mods, err := c.Database.GetWorkspaceModulesByJobID(dbauthz.AsSystemRestricted(r.Context()), v.JobID)
	if err != nil {
		httpapi.InternalServerError(w, errors.New("cannot read module metadata"))
		return
	}
	suggestions := []map[string]string{}
	for _, m := range mods {
		source, err := forkcompute.ScanModuleSource(m.Source, m.Version, r.URL.Query().Get("host"))
		item := map[string]string{"key": m.Key, "version": m.Version}
		if err != nil || strings.Contains(m.Key, ".") {
			item["status"] = "unsupported"
		} else {
			item["source"] = m.Source
			item["suggestion"] = source
		}
		suggestions = append(suggestions, item)
	}
	httpapi.Write(r.Context(), w, http.StatusOK, suggestions)
}
