package coderd

// This file is fork code: it serves the organization staged file policy of
// the fork-staged-attachments experiment.

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/util/ptr"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
)

// Upper bounds of the staged file policy. The file limit is bounded by
// chatd.StagedFileCeilingBytes.
const (
	forkMaxStagedChatBytes         = 1 << 30
	forkMaxStagedChatFiles         = 1000
	forkMaxStagedOrganizationBytes = 100 << 30
	forkMinStagedRetentionSeconds  = 60 * 60
	forkMaxStagedRetentionSeconds  = 7 * 24 * 60 * 60
	forkMaxStagedMediaTypes        = 64
)

// forkStagedMediaTypePattern matches a lowercase "type/subtype" or
// "type/*", with the restricted name characters of RFC 6838.
var forkStagedMediaTypePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/(\*|[a-z0-9][a-z0-9!#$&^_.+-]{0,126})$`)

// @Summary Get organization staged file policy
// @ID get-organization-staged-file-policy
// @Description Returns the limits and media types that apply to chat attachments the server holds until the chat has a workspace.
// @Security CoderSessionToken
// @Tags Chats
// @Produce json
// @Param organization path string true "Organization ID" format(uuid)
// @Success 200 {object} codersdk.ForkOrganizationStagedFilePolicyResponse
// @Router /api/v2/chats/fork/organizations/{organization}/staged-file-policy [get]
func (api *API) forkOrganizationStagedFilePolicy(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	organization := httpmw.OrganizationParam(r)
	if !api.Authorize(r, policy.ActionRead, rbac.ResourceChatModelConfig.InOrg(organization.ID)) {
		httpapi.ResourceNotFound(rw)
		return
	}
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	row, err := fdb.GetChatOrganizationStagedFilePolicy(ctx, organization.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error fetching organization staged file policy.",
			Detail:  err.Error(),
		})
		return
	}
	httpapi.Write(ctx, rw, http.StatusOK, forkOrganizationStagedFilePolicyResponse(row))
}

// @Summary Update organization staged file policy
// @ID update-organization-staged-file-policy
// @Description Replaces the limits and media types that apply to chat attachments the server holds until the chat has a workspace. An omitted limit uses the built-in default.
// @Security CoderSessionToken
// @Tags Chats
// @Accept json
// @Produce json
// @Param organization path string true "Organization ID" format(uuid)
// @Param request body codersdk.ForkOrganizationStagedFilePolicy true "Request body"
// @Success 200 {object} codersdk.ForkOrganizationStagedFilePolicyResponse
// @Router /api/v2/chats/fork/organizations/{organization}/staged-file-policy [put]
func (api *API) updateForkOrganizationStagedFilePolicy(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	organization := httpmw.OrganizationParam(r)
	object := rbac.ResourceChatModelConfig.InOrg(organization.ID)
	if !api.Authorize(r, policy.ActionUpdate, object) {
		if api.Authorize(r, policy.ActionRead, object) {
			httpapi.Forbidden(rw)
		} else {
			httpapi.ResourceNotFound(rw)
		}
		return
	}

	var req codersdk.ForkOrganizationStagedFilePolicy
	if !httpapi.Read(ctx, rw, r, &req) {
		return
	}
	allowed, allowedErr := normalizeForkStagedMediaTypes(req.AllowedMediaTypes)
	blocked, blockedErr := normalizeForkStagedMediaTypes(req.BlockedMediaTypes)
	validations := validateForkOrganizationStagedFilePolicy(req)
	if allowedErr != "" {
		validations = append(validations, codersdk.ValidationError{Field: "allowed_media_types", Detail: allowedErr})
	}
	if blockedErr != "" {
		validations = append(validations, codersdk.ValidationError{Field: "blocked_media_types", Detail: blockedErr})
	}
	if len(validations) > 0 {
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message:     "Invalid staged file policy.",
			Validations: validations,
		})
		return
	}

	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	row, err := fdb.UpsertChatOrganizationStagedFilePolicy(ctx, forkdb.UpsertChatOrganizationStagedFilePolicyParams{
		OrganizationID:       organization.ID,
		MaxFileBytes:         forkNullInt64(req.MaxFileBytes),
		MaxChatBytes:         forkNullInt64(req.MaxChatBytes),
		MaxChatFiles:         forkNullInt32(req.MaxChatFiles),
		MaxOrganizationBytes: forkNullInt64(req.MaxOrganizationBytes),
		RetentionSeconds:     forkNullInt32(req.RetentionSeconds),
		AllowedMediaTypes:    allowed,
		BlockedMediaTypes:    blocked,
	})
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error updating organization staged file policy.",
			Detail:  err.Error(),
		})
		return
	}
	httpapi.Write(ctx, rw, http.StatusOK, forkOrganizationStagedFilePolicyResponse(row))
}

func validateForkOrganizationStagedFilePolicy(req codersdk.ForkOrganizationStagedFilePolicy) []codersdk.ValidationError {
	var validations []codersdk.ValidationError
	for _, limit := range []struct {
		field    string
		set      bool
		value    int64
		min, max int64
	}{
		{"max_file_bytes", req.MaxFileBytes != nil, ptr.NilToEmpty(req.MaxFileBytes), 1, chatd.StagedFileCeilingBytes},
		{"max_chat_bytes", req.MaxChatBytes != nil, ptr.NilToEmpty(req.MaxChatBytes), 1, forkMaxStagedChatBytes},
		{"max_chat_files", req.MaxChatFiles != nil, int64(ptr.NilToEmpty(req.MaxChatFiles)), 1, forkMaxStagedChatFiles},
		{"max_organization_bytes", req.MaxOrganizationBytes != nil, ptr.NilToEmpty(req.MaxOrganizationBytes), 1, forkMaxStagedOrganizationBytes},
		{"retention_seconds", req.RetentionSeconds != nil, int64(ptr.NilToEmpty(req.RetentionSeconds)), forkMinStagedRetentionSeconds, forkMaxStagedRetentionSeconds},
	} {
		if limit.set && (limit.value < limit.min || limit.value > limit.max) {
			validations = append(validations, codersdk.ValidationError{
				Field:  limit.field,
				Detail: fmt.Sprintf("Must be between %d and %d.", limit.min, limit.max),
			})
		}
	}
	return validations
}

// normalizeForkStagedMediaTypes lowercases, checks and deduplicates media
// type patterns. It returns a validation detail when one is invalid.
func normalizeForkStagedMediaTypes(patterns []string) ([]string, string) {
	if len(patterns) > forkMaxStagedMediaTypes {
		return nil, fmt.Sprintf("Must hold at most %d media types.", forkMaxStagedMediaTypes)
	}
	out := []string{}
	for _, p := range patterns {
		p = strings.ToLower(strings.TrimSpace(p))
		if !forkStagedMediaTypePattern.MatchString(p) {
			return nil, fmt.Sprintf("%q is not a media type like \"text/plain\" or \"image/*\".", p)
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, ""
}

func forkOrganizationStagedFilePolicyResponse(row forkdb.ChatOrganizationStagedFilePolicy) codersdk.ForkOrganizationStagedFilePolicyResponse {
	return codersdk.ForkOrganizationStagedFilePolicyResponse{
		Organization: codersdk.ForkOrganizationStagedFilePolicy{
			MaxFileBytes:         forkInt64Ptr(row.MaxFileBytes),
			MaxChatBytes:         forkInt64Ptr(row.MaxChatBytes),
			MaxChatFiles:         forkInt32Ptr(row.MaxChatFiles),
			MaxOrganizationBytes: forkInt64Ptr(row.MaxOrganizationBytes),
			RetentionSeconds:     forkInt32Ptr(row.RetentionSeconds),
			AllowedMediaTypes:    append([]string{}, row.AllowedMediaTypes...),
			BlockedMediaTypes:    append([]string{}, row.BlockedMediaTypes...),
		},
		Default:   chatd.EffectiveStagedFilePolicy(forkdb.ChatOrganizationStagedFilePolicy{}),
		Effective: chatd.EffectiveStagedFilePolicy(row),
	}
}
