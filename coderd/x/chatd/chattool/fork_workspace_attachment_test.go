package chattool_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/testutil"
)

type attachmentResult struct {
	Status               string `json:"status"`
	ConfirmationRequired bool   `json:"confirmation_required"`
	Async                bool   `json:"async"`
	NextStep             string `json:"next_step"`
	Workspace            struct {
		ID            string `json:"id"`
		Name          string `json:"name"`
		OwnerUsername string `json:"owner_username"`
		TemplateName  string `json:"template_name"`
		Status        string `json:"status"`
	} `json:"workspace"`
	// Error is the text of an error result.
	Error string `json:"-"`
}

// attachmentFixture is one chat that may request workspace attachments.
type attachmentFixture struct {
	workspaceReuseFixture
	owner database.User
	chat  database.Chat
	reuse chattool.WorkspaceReuse
	// guard, when set, is the create_workspace guard request passes on.
	guard   *chattool.WorkspaceAttachmentGuard
	updated []database.Chat
	// delivered holds each outcome the chat was told, in order.
	delivered []forkdb.ChatWorkspaceAttachmentRequest
}

func newAttachmentFixture(t *testing.T, load chattool.TemplatePolicyFn) *attachmentFixture {
	t.Helper()
	f := &attachmentFixture{workspaceReuseFixture: newWorkspaceReuseFixture(t)}
	f.owner = f.user(t, f.org)
	f.chat = f.workspaceReuseFixture.chat(t, f.owner, uuid.NullUUID{})
	f.reuse = f.workspaceReuseFixture.reuse(f.owner, load)
	return f
}

func (f *attachmentFixture) request(ctx context.Context, t *testing.T, callID string, workspaceID uuid.UUID, workspace string) attachmentResult {
	t.Helper()
	options := chattool.RequestWorkspaceAttachmentOptions{
		ChatID:        f.chat.ID,
		Reuse:         f.reuse,
		Guard:         f.guard,
		OnChatUpdated: func(chat database.Chat) { f.updated = append(f.updated, chat) },
	}
	if f.guard != nil {
		options.WorkspaceMu = f.guard.WorkspaceMu
	}
	tool := chattool.RequestWorkspaceAttachment(options)
	input, err := json.Marshal(map[string]string{"workspace_id": workspaceID.String(), "workspace": workspace})
	require.NoError(t, err)
	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: callID, Name: chattool.RequestWorkspaceAttachmentToolName, Input: string(input)})
	require.NoError(t, err)
	if resp.IsError {
		return attachmentResult{Error: resp.Content}
	}
	var result attachmentResult
	require.NoError(t, json.Unmarshal([]byte(resp.Content), &result))
	return result
}

// decide answers callID for the workspace the request names, as the user
// who was shown it would.
func (f *attachmentFixture) decide(ctx context.Context, callID string, approve bool) (chattool.WorkspaceAttachmentDecision, error) {
	workspaceID := uuid.New()
	if fdb, err := forkdb.From(f.db); err == nil {
		row, err := fdb.GetChatWorkspaceAttachmentRequest(ctx, forkdb.GetChatWorkspaceAttachmentRequestParams{
			OrganizationID: f.org.ID, ChatID: f.chat.ID, ToolCallID: callID,
		})
		if err == nil {
			workspaceID = row.WorkspaceID
		}
	}
	return f.answer(ctx, chattool.WorkspaceAttachmentAnswer{ToolCallID: callID, WorkspaceID: workspaceID, Approve: approve})
}

func (f *attachmentFixture) answer(ctx context.Context, answer chattool.WorkspaceAttachmentAnswer) (chattool.WorkspaceAttachmentDecision, error) {
	return chattool.DecideWorkspaceAttachment(ctx, f.reuse, f.chat.ID, answer, func(_ database.Store, row forkdb.ChatWorkspaceAttachmentRequest) error {
		f.delivered = append(f.delivered, row)
		return nil
	})
}

func (f *attachmentFixture) fdb(t *testing.T) forkdb.Store {
	t.Helper()
	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	return fdb
}

func (f *attachmentFixture) requests(ctx context.Context, t *testing.T) map[string]forkdb.ChatWorkspaceAttachmentStatus {
	t.Helper()
	rows, err := f.fdb(t).ListChatWorkspaceAttachmentRequests(ctx, forkdb.ListChatWorkspaceAttachmentRequestsParams{
		OrganizationID: f.org.ID, ChatID: f.chat.ID,
	})
	require.NoError(t, err)
	out := map[string]forkdb.ChatWorkspaceAttachmentStatus{}
	for _, row := range rows {
		out[row.ToolCallID] = row.Status
	}
	return out
}

func (f *attachmentFixture) boundTo(ctx context.Context, t *testing.T) uuid.NullUUID {
	t.Helper()
	chat, err := f.db.GetChatByID(ctx, f.chat.ID)
	require.NoError(t, err)
	return chat.WorkspaceID
}

func (f *attachmentFixture) skipConfirmation(ctx context.Context, t *testing.T, skip bool) {
	t.Helper()
	_, err := f.fdb(t).UpsertChatMemberWorkspaceReusePreference(ctx, forkdb.UpsertChatMemberWorkspaceReusePreferenceParams{
		OrganizationID: f.org.ID, UserID: f.owner.ID, SkipConfirmation: skip,
	})
	require.NoError(t, err)
}

func (f *attachmentFixture) mandate(ctx context.Context, t *testing.T, required bool) {
	t.Helper()
	_, err := f.fdb(t).UpsertChatOrganizationWorkspaceReusePolicy(ctx, forkdb.UpsertChatOrganizationWorkspaceReusePolicyParams{
		OrganizationID: f.org.ID, RequireConfirmation: required,
	})
	require.NoError(t, err)
}

func (f *attachmentFixture) userMessage(t *testing.T) {
	t.Helper()
	dbgen.ChatMessage(t, f.db, database.ChatMessage{
		ChatID:    f.chat.ID,
		Role:      database.ChatMessageRoleUser,
		CreatedBy: uuid.NullUUID{UUID: f.owner.ID, Valid: true},
	})
}

func ownerName(owner database.User, w database.WorkspaceTable) string {
	return owner.Username + "/" + w.Name
}

func TestRequestWorkspaceAttachmentConfirmed(t *testing.T) {
	t.Parallel()
	f := newAttachmentFixture(t, nil)
	ctx := testutil.Context(t, testutil.WaitLong)
	api := f.workspace(t, f.owner, f.base, "api", database.WorkspaceTable{})
	f.userMessage(t)

	// Confirmation is the default: the request waits, and nothing binds.
	result := f.request(ctx, t, "call-1", api.ID, ownerName(f.owner, api))
	require.Empty(t, result.Error)
	require.Equal(t, "pending", result.Status)
	require.True(t, result.ConfirmationRequired)
	require.True(t, result.Async)
	require.Contains(t, result.NextStep, chattool.WorkspaceAttachmentResultPrefix+"call-1:")
	require.Equal(t, api.ID.String(), result.Workspace.ID)
	require.Equal(t, f.owner.Username, result.Workspace.OwnerUsername)
	require.Equal(t, "api", result.Workspace.Name)
	require.Equal(t, "base", result.Workspace.TemplateName)
	require.Equal(t, "running", result.Workspace.Status)
	require.False(t, f.boundTo(ctx, t).Valid)
	require.Empty(t, f.updated)

	// A replayed call returns the stored request and stores nothing new.
	replay := f.request(ctx, t, "call-1", api.ID, ownerName(f.owner, api))
	require.Equal(t, "pending", replay.Status)
	require.Equal(t, map[string]forkdb.ChatWorkspaceAttachmentStatus{"call-1": forkdb.ChatWorkspaceAttachmentStatusPending}, f.requests(ctx, t))

	_, err := f.decide(ctx, "missing", true)
	require.ErrorIs(t, err, sql.ErrNoRows)

	decision, err := f.decide(ctx, "call-1", true)
	require.NoError(t, err)
	require.True(t, decision.Changed)
	require.Equal(t, forkdb.ChatWorkspaceAttachmentStatusAttached, decision.Request.Status)
	require.True(t, decision.Request.DecidedAt.Valid)
	require.NotNil(t, decision.Chat)
	require.Equal(t, api.ID, decision.Chat.WorkspaceID.UUID)
	require.Equal(t, uuid.NullUUID{UUID: api.ID, Valid: true}, f.boundTo(ctx, t))
	require.Len(t, f.delivered, 1)
	require.Equal(t, forkdb.ChatWorkspaceAttachmentStatusAttached, f.delivered[0].Status)

	outcome := chattool.WorkspaceAttachmentOutcome(decision.Request)
	require.True(t, strings.HasPrefix(outcome, chattool.WorkspaceAttachmentResultPrefix+"call-1:\n"), outcome)
	require.Contains(t, outcome, ownerName(f.owner, api))
	require.Contains(t, outcome, chattool.NextStepAttachmentAttached)

	// The same answer again changes nothing and tells the chat nothing.
	again, err := f.decide(ctx, "call-1", true)
	require.NoError(t, err)
	require.False(t, again.Changed)
	require.Nil(t, again.Chat)
	require.Equal(t, forkdb.ChatWorkspaceAttachmentStatusAttached, again.Request.Status)
	require.Len(t, f.delivered, 1)
	// Another answer is stale.
	_, err = f.decide(ctx, "call-1", false)
	require.ErrorIs(t, err, chattool.ErrWorkspaceAttachmentNotPending)

	// A replayed call reports the outcome.
	replay = f.request(ctx, t, "call-1", api.ID, ownerName(f.owner, api))
	require.Equal(t, "attached", replay.Status)
	require.Equal(t, chattool.NextStepAttachmentAttached, replay.NextStep)
}

func TestRequestWorkspaceAttachmentDenied(t *testing.T) {
	t.Parallel()
	f := newAttachmentFixture(t, nil)
	ctx := testutil.Context(t, testutil.WaitLong)
	api := f.workspace(t, f.owner, f.base, "api", database.WorkspaceTable{})

	require.Equal(t, "pending", f.request(ctx, t, "call-1", api.ID, ownerName(f.owner, api)).Status)
	decision, err := f.decide(ctx, "call-1", false)
	require.NoError(t, err)
	require.True(t, decision.Changed)
	require.Nil(t, decision.Chat)
	require.Equal(t, forkdb.ChatWorkspaceAttachmentStatusDenied, decision.Request.Status)
	require.Contains(t, chattool.WorkspaceAttachmentOutcome(decision.Request), chattool.NextStepAttachmentDenied)
	require.False(t, f.boundTo(ctx, t).Valid)

	again, err := f.decide(ctx, "call-1", false)
	require.NoError(t, err)
	require.False(t, again.Changed)
	_, err = f.decide(ctx, "call-1", true)
	require.ErrorIs(t, err, chattool.ErrWorkspaceAttachmentNotPending)
	require.False(t, f.boundTo(ctx, t).Valid)
}

// TestDecideWorkspaceAttachmentRechecks covers changes between the request
// and the approval. Each one refuses the approval and leaves the chat as it
// was.
func TestDecideWorkspaceAttachmentRechecks(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// change runs after the request. It returns the workspace the
		// chat is bound to afterwards, if any.
		change func(ctx context.Context, t *testing.T, f *attachmentFixture, target database.WorkspaceTable, usable *atomic.Bool) uuid.NullUUID
		// shared makes the target a workspace another member shares.
		shared bool
	}{
		{
			name:   "SSHRevoked",
			shared: true,
			change: func(ctx context.Context, t *testing.T, f *attachmentFixture, target database.WorkspaceTable, _ *atomic.Bool) uuid.NullUUID {
				f.setACL(ctx, t, target, database.WorkspaceACL{f.owner.ID.String(): {Permissions: []policy.Action{policy.ActionRead}}})
				return uuid.NullUUID{}
			},
		},
		{
			name:   "ShareRemoved",
			shared: true,
			change: func(ctx context.Context, t *testing.T, f *attachmentFixture, target database.WorkspaceTable, _ *atomic.Bool) uuid.NullUUID {
				f.setACL(ctx, t, target, database.WorkspaceACL{})
				return uuid.NullUUID{}
			},
		},
		{
			name: "ProjectPolicyChanged",
			change: func(_ context.Context, _ *testing.T, _ *attachmentFixture, _ database.WorkspaceTable, usable *atomic.Bool) uuid.NullUUID {
				usable.Store(false)
				return uuid.NullUUID{}
			},
		},
		{
			name: "Renamed",
			change: func(ctx context.Context, t *testing.T, f *attachmentFixture, target database.WorkspaceTable, _ *atomic.Bool) uuid.NullUUID {
				_, err := f.db.UpdateWorkspace(ctx, database.UpdateWorkspaceParams{ID: target.ID, Name: "api-renamed"})
				require.NoError(t, err)
				return uuid.NullUUID{}
			},
		},
		{
			// The old workspace is gone and a new one has its name. It is
			// eligible, but it is not the workspace the user approved.
			name: "ReplacedSameName",
			change: func(ctx context.Context, t *testing.T, f *attachmentFixture, target database.WorkspaceTable, _ *atomic.Bool) uuid.NullUUID {
				require.NoError(t, f.db.UpdateWorkspaceDeletedByID(ctx, database.UpdateWorkspaceDeletedByIDParams{ID: target.ID, Deleted: true}))
				f.workspace(t, f.owner, f.base, target.Name, database.WorkspaceTable{})
				return uuid.NullUUID{}
			},
		},
		{
			// A chat's workspace is never swapped.
			name: "ChatBoundMeanwhile",
			change: func(ctx context.Context, t *testing.T, f *attachmentFixture, _ database.WorkspaceTable, _ *atomic.Bool) uuid.NullUUID {
				other := f.workspace(t, f.owner, f.base, "other", database.WorkspaceTable{})
				bound := uuid.NullUUID{UUID: other.ID, Valid: true}
				_, err := f.db.UpdateChatWorkspaceBinding(ctx, database.UpdateChatWorkspaceBindingParams{ID: f.chat.ID, WorkspaceID: bound})
				require.NoError(t, err)
				return bound
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var usable atomic.Bool
			usable.Store(true)
			load := func(context.Context) (chattool.TemplatePolicy, error) {
				if !usable.Load() {
					return chattool.UnusableTemplatePolicy(database.ChatProject{LimitTemplates: true}), nil
				}
				return chattool.TemplatePolicy{}, nil
			}
			f := newAttachmentFixture(t, load)
			ctx := testutil.Context(t, testutil.WaitLong)
			targetOwner := f.owner
			seed := database.WorkspaceTable{}
			if tc.shared {
				targetOwner = f.user(t, f.org)
				seed.UserACL = database.WorkspaceACL{f.owner.ID.String(): useWorkspace}
			}
			target := f.workspace(t, targetOwner, f.base, "api", seed)

			require.Equal(t, "pending", f.request(ctx, t, "call-1", target.ID, ownerName(targetOwner, target)).Status)
			bound := tc.change(ctx, t, f, target, &usable)

			decision, err := f.decide(ctx, "call-1", true)
			require.NoError(t, err)
			require.True(t, decision.Changed)
			require.Nil(t, decision.Chat)
			require.Equal(t, forkdb.ChatWorkspaceAttachmentStatusRefused, decision.Request.Status)
			require.Equal(t, bound, f.boundTo(ctx, t))
			outcome := chattool.WorkspaceAttachmentOutcome(decision.Request)
			require.Contains(t, outcome, chattool.NextStepAttachmentRefused)
			// The refusal does not say why, so it tells nothing about a
			// workspace the chat cannot use.
			require.NotContains(t, outcome, "ssh")
			require.NotContains(t, outcome, "project")

			again, err := f.decide(ctx, "call-1", true)
			require.NoError(t, err)
			require.False(t, again.Changed)
			require.Equal(t, bound, f.boundTo(ctx, t))
		})
	}
}

func TestRequestWorkspaceAttachmentSkipConfirmation(t *testing.T) {
	t.Parallel()

	t.Run("BindsAfterChecks", func(t *testing.T) {
		t.Parallel()
		f := newAttachmentFixture(t, nil)
		ctx := testutil.Context(t, testutil.WaitLong)
		f.skipConfirmation(ctx, t, true)
		api := f.workspace(t, f.owner, f.base, "api", database.WorkspaceTable{})
		sharer := f.user(t, f.org)
		revoked := f.workspace(t, sharer, f.base, "revoked", database.WorkspaceTable{
			UserACL: database.WorkspaceACL{f.owner.ID.String(): useWorkspace},
		})
		f.setACL(ctx, t, revoked, database.WorkspaceACL{f.owner.ID.String(): {Permissions: []policy.Action{policy.ActionRead}}})

		// The direct bind checks eligibility as an approval does, and its
		// refusal reads like any other.
		result := f.request(ctx, t, "call-0", revoked.ID, ownerName(sharer, revoked))
		require.Equal(t, chattool.ErrWorkspaceNotEligible.Error(), result.Error)
		require.Empty(t, f.requests(ctx, t))
		require.False(t, f.boundTo(ctx, t).Valid)

		// So does the identity check.
		result = f.request(ctx, t, "call-0", api.ID, f.owner.Username+"/not-api")
		require.Equal(t, chattool.ErrWorkspaceAttachmentTargetChanged.Error(), result.Error)
		require.False(t, f.boundTo(ctx, t).Valid)

		result = f.request(ctx, t, "call-1", api.ID, ownerName(f.owner, api))
		require.Empty(t, result.Error)
		require.Equal(t, "attached", result.Status)
		require.False(t, result.ConfirmationRequired)
		require.False(t, result.Async)
		require.Equal(t, chattool.NextStepAttachmentAttached, result.NextStep)
		require.Equal(t, uuid.NullUUID{UUID: api.ID, Valid: true}, f.boundTo(ctx, t))
		require.Len(t, f.updated, 1)
		require.Equal(t, api.ID, f.updated[0].WorkspaceID.UUID)

		// A bound chat asks for nothing more.
		other := f.workspace(t, f.owner, f.base, "other", database.WorkspaceTable{})
		result = f.request(ctx, t, "call-2", other.ID, ownerName(f.owner, other))
		require.Equal(t, chattool.ErrChatWorkspaceBound.Error(), result.Error)
		require.Equal(t, uuid.NullUUID{UUID: api.ID, Valid: true}, f.boundTo(ctx, t))
	})

	t.Run("MandateOverrides", func(t *testing.T) {
		t.Parallel()
		f := newAttachmentFixture(t, nil)
		ctx := testutil.Context(t, testutil.WaitLong)
		f.skipConfirmation(ctx, t, true)
		f.mandate(ctx, t, true)
		api := f.workspace(t, f.owner, f.base, "api", database.WorkspaceTable{})

		result := f.request(ctx, t, "call-1", api.ID, ownerName(f.owner, api))
		require.Equal(t, "pending", result.Status)
		require.True(t, result.ConfirmationRequired)
		require.False(t, f.boundTo(ctx, t).Valid)

		// The policy is read on each request.
		f.mandate(ctx, t, false)
		other := f.workspace(t, f.owner, f.base, "other", database.WorkspaceTable{})
		result = f.request(ctx, t, "call-2", other.ID, ownerName(f.owner, other))
		require.Equal(t, "attached", result.Status)
	})

	t.Run("AmbiguousNameConfirmed", func(t *testing.T) {
		t.Parallel()
		f := newAttachmentFixture(t, nil)
		ctx := testutil.Context(t, testutil.WaitLong)
		f.skipConfirmation(ctx, t, true)
		sharer := f.user(t, f.org)
		mine := f.workspace(t, f.owner, f.base, "api", database.WorkspaceTable{})
		theirs := f.workspace(t, sharer, f.gpu, "api", database.WorkspaceTable{
			UserACL: database.WorkspaceACL{f.owner.ID.String(): useWorkspace},
		})

		// The bare name names two workspaces, so the user confirms which
		// one even though they skip confirmation.
		for i, target := range []struct {
			w     database.WorkspaceTable
			owner database.User
		}{{theirs, sharer}, {mine, f.owner}} {
			callID := []string{"call-theirs", "call-mine"}[i]
			result := f.request(ctx, t, callID, target.w.ID, ownerName(target.owner, target.w))
			require.Equal(t, "pending", result.Status, callID)
			require.True(t, result.ConfirmationRequired, callID)
			require.Equal(t, target.w.ID.String(), result.Workspace.ID, callID)
			require.Equal(t, target.owner.Username, result.Workspace.OwnerUsername, callID)
			require.False(t, f.boundTo(ctx, t).Valid, callID)
		}
		// The second request replaced the first.
		require.Equal(t, map[string]forkdb.ChatWorkspaceAttachmentStatus{
			"call-theirs": forkdb.ChatWorkspaceAttachmentStatusSuperseded,
			"call-mine":   forkdb.ChatWorkspaceAttachmentStatusPending,
		}, f.requests(ctx, t))
		_, err := f.decide(ctx, "call-theirs", true)
		require.ErrorIs(t, err, chattool.ErrWorkspaceAttachmentNotPending)
		require.False(t, f.boundTo(ctx, t).Valid)

		decision, err := f.decide(ctx, "call-mine", true)
		require.NoError(t, err)
		require.Equal(t, mine.ID, decision.Chat.WorkspaceID.UUID)
	})

	t.Run("ProjectDefaultIsNoConsent", func(t *testing.T) {
		t.Parallel()
		f := newAttachmentFixture(t, nil)
		ctx := testutil.Context(t, testutil.WaitLong)
		project := dbgen.ChatProject(t, f.db, database.ChatProject{
			OrganizationID:    f.org.ID,
			OwnerID:           f.owner.ID,
			LimitTemplates:    true,
			DefaultTemplateID: uuid.NullUUID{UUID: f.base.ID, Valid: true},
		})
		dbgen.ChatProjectTemplate(t, f.db, database.ChatProjectTemplate{ProjectID: project.ID, TemplateID: f.base.ID, CreatedBy: f.owner.ID})
		f.reuse.TemplatePolicy = func(ctx context.Context, db database.Store) (chattool.TemplatePolicy, error) {
			return chattool.LoadTemplatePolicy(ctx, db, project, f.owner.ID)
		}
		api := f.workspace(t, f.owner, f.base, "api", database.WorkspaceTable{})

		// A workspace on the project's default template still needs the
		// user's confirmation.
		result := f.request(ctx, t, "call-1", api.ID, ownerName(f.owner, api))
		require.Equal(t, "pending", result.Status)
		require.True(t, result.ConfirmationRequired)
		require.False(t, f.boundTo(ctx, t).Valid)
	})
}

func TestRequestWorkspaceAttachmentInvalid(t *testing.T) {
	t.Parallel()
	f := newAttachmentFixture(t, nil)
	ctx := testutil.Context(t, testutil.WaitLong)
	api := f.workspace(t, f.owner, f.base, "api", database.WorkspaceTable{})
	sharer := f.user(t, f.org)
	notShared := f.workspace(t, sharer, f.base, "not-shared", database.WorkspaceTable{})

	for _, tc := range []struct {
		name, id, workspace, want string
	}{
		{"BadID", "not-a-uuid", ownerName(f.owner, api), "workspace_id must be the id"},
		{"BareName", api.ID.String(), "api", "workspace must be owner_username/name"},
		{"WrongOwner", api.ID.String(), sharer.Username + "/api", chattool.ErrWorkspaceAttachmentTargetChanged.Error()},
		{"WrongName", api.ID.String(), f.owner.Username + "/web", chattool.ErrWorkspaceAttachmentTargetChanged.Error()},
		{"NotEligible", notShared.ID.String(), ownerName(sharer, notShared), chattool.ErrWorkspaceNotEligible.Error()},
		{"Unknown", uuid.NewString(), ownerName(f.owner, api), chattool.ErrWorkspaceNotEligible.Error()},
	} {
		tool := chattool.RequestWorkspaceAttachment(chattool.RequestWorkspaceAttachmentOptions{ChatID: f.chat.ID, Reuse: f.reuse})
		input, err := json.Marshal(map[string]string{"workspace_id": tc.id, "workspace": tc.workspace})
		require.NoError(t, err)
		resp, err := tool.Run(ctx, fantasy.ToolCall{ID: tc.name, Name: chattool.RequestWorkspaceAttachmentToolName, Input: string(input)})
		require.NoError(t, err)
		require.True(t, resp.IsError, tc.name)
		require.Contains(t, resp.Content, tc.want, tc.name)
		require.NotContains(t, resp.Content, "not-shared", tc.name)
	}
	require.Empty(t, f.requests(ctx, t))
	require.False(t, f.boundTo(ctx, t).Valid)
}

// TestDecideWorkspaceAttachmentStale covers a request the user wrote a
// message after: the user answered in their own words, so the request can
// no longer be approved.
func TestDecideWorkspaceAttachmentStale(t *testing.T) {
	t.Parallel()
	f := newAttachmentFixture(t, nil)
	ctx := testutil.Context(t, testutil.WaitLong)
	api := f.workspace(t, f.owner, f.base, "api", database.WorkspaceTable{})
	f.userMessage(t)

	require.Equal(t, "pending", f.request(ctx, t, "call-1", api.ID, ownerName(f.owner, api)).Status)
	f.userMessage(t)
	_, err := f.decide(ctx, "call-1", true)
	require.ErrorIs(t, err, chattool.ErrWorkspaceAttachmentNotPending)
	require.Equal(t, map[string]forkdb.ChatWorkspaceAttachmentStatus{"call-1": forkdb.ChatWorkspaceAttachmentStatusSuperseded}, f.requests(ctx, t))
	require.False(t, f.boundTo(ctx, t).Valid)

	replay := f.request(ctx, t, "call-1", api.ID, ownerName(f.owner, api))
	require.Equal(t, "superseded", replay.Status)
	require.Equal(t, chattool.NextStepAttachmentSuperseded, replay.NextStep)
}

func TestWorkspaceAttachmentGuard(t *testing.T) {
	t.Parallel()
	f := newAttachmentFixture(t, nil)
	ctx := testutil.Context(t, testutil.WaitLong)
	api := f.workspace(t, f.owner, f.base, "api", database.WorkspaceTable{})

	var created atomic.Int32
	create := fantasy.NewAgentTool("create_workspace", "Create a workspace.",
		func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			created.Add(1)
			return fantasy.NewTextResponse("created"), nil
		})
	guarded := chattool.WithWorkspaceReuseHint(create, &chattool.WorkspaceAttachmentGuard{ChatID: f.chat.ID, Reuse: f.reuse})
	run := func() fantasy.ToolResponse {
		resp, err := guarded.Run(ctx, fantasy.ToolCall{ID: uuid.NewString(), Name: "create_workspace", Input: "{}"})
		require.NoError(t, err)
		return resp
	}

	f.userMessage(t)
	require.Equal(t, "pending", f.request(ctx, t, "call-1", api.ID, ownerName(f.owner, api)).Status)

	// While the user has not answered, the chat cannot create a workspace
	// in place of the one it asked for.
	resp := run()
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, chattool.ErrWorkspaceAttachmentPending.Error())
	require.Zero(t, created.Load())

	// A message from the user replaces the request.
	f.userMessage(t)
	resp = run()
	require.False(t, resp.IsError, resp.Content)
	require.Equal(t, int32(1), created.Load())
	require.Equal(t, map[string]forkdb.ChatWorkspaceAttachmentStatus{"call-1": forkdb.ChatWorkspaceAttachmentStatusSuperseded}, f.requests(ctx, t))

	// A declined request does not hold creation back.
	require.Equal(t, "pending", f.request(ctx, t, "call-2", api.ID, ownerName(f.owner, api)).Status)
	_, err := f.decide(ctx, "call-2", false)
	require.NoError(t, err)
	require.False(t, run().IsError)
	require.Equal(t, int32(2), created.Load())
}

// TestWorkspaceAttachmentGuardCreationRunning covers a request made in the
// same tool batch as create_workspace, after the guard let the creation
// through. The request fails instead of waiting next to a new workspace.
func TestWorkspaceAttachmentGuardCreationRunning(t *testing.T) {
	t.Parallel()
	f := newAttachmentFixture(t, nil)
	ctx := testutil.Context(t, testutil.WaitLong)
	api := f.workspace(t, f.owner, f.base, "api", database.WorkspaceTable{})
	f.guard = &chattool.WorkspaceAttachmentGuard{ChatID: f.chat.ID, Reuse: f.reuse, WorkspaceMu: &sync.Mutex{}}

	started := make(chan struct{})
	release := make(chan struct{})
	create := fantasy.NewAgentTool("create_workspace", "Create a workspace.",
		func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return fantasy.NewTextResponse("created"), nil
		})
	created := make(chan fantasy.ToolResponse, 1)
	go func() {
		resp, _ := chattool.WithWorkspaceReuseHint(create, f.guard).Run(ctx, fantasy.ToolCall{ID: "create", Name: "create_workspace", Input: "{}"})
		created <- resp
	}()
	testutil.TryReceive(ctx, t, started)

	result := f.request(ctx, t, "call-1", api.ID, ownerName(f.owner, api))
	require.Equal(t, chattool.ErrWorkspaceCreationInProgress.Error(), result.Error)
	require.Empty(t, f.requests(ctx, t))
	require.False(t, f.boundTo(ctx, t).Valid)

	close(release)
	require.False(t, testutil.TryReceive(ctx, t, created).IsError)

	// Once the creation ends, the chat may ask again.
	require.Equal(t, "pending", f.request(ctx, t, "call-2", api.ID, ownerName(f.owner, api)).Status)
}

// TestDecideWorkspaceAttachmentMismatch covers an answer for another
// workspace than the request names. It changes nothing.
func TestDecideWorkspaceAttachmentMismatch(t *testing.T) {
	t.Parallel()
	f := newAttachmentFixture(t, nil)
	ctx := testutil.Context(t, testutil.WaitLong)
	api := f.workspace(t, f.owner, f.base, "api", database.WorkspaceTable{})
	other := f.workspace(t, f.owner, f.base, "other", database.WorkspaceTable{})

	require.Equal(t, "pending", f.request(ctx, t, "call-1", api.ID, ownerName(f.owner, api)).Status)
	for _, approve := range []bool{true, false} {
		_, err := f.answer(ctx, chattool.WorkspaceAttachmentAnswer{ToolCallID: "call-1", WorkspaceID: other.ID, Approve: approve})
		require.ErrorIs(t, err, chattool.ErrWorkspaceAttachmentMismatch)
	}
	require.Equal(t, map[string]forkdb.ChatWorkspaceAttachmentStatus{"call-1": forkdb.ChatWorkspaceAttachmentStatusPending}, f.requests(ctx, t))
	require.False(t, f.boundTo(ctx, t).Valid)
	require.Empty(t, f.delivered)

	// The answer for the displayed workspace still works.
	decision, err := f.decide(ctx, "call-1", true)
	require.NoError(t, err)
	require.Equal(t, api.ID, decision.Chat.WorkspaceID.UUID)
}

// TestDecideWorkspaceAttachmentDeliverFails covers a chat that cannot be
// told the answer. The answer and the binding roll back with it.
func TestDecideWorkspaceAttachmentDeliverFails(t *testing.T) {
	t.Parallel()
	f := newAttachmentFixture(t, nil)
	ctx := testutil.Context(t, testutil.WaitLong)
	api := f.workspace(t, f.owner, f.base, "api", database.WorkspaceTable{})

	require.Equal(t, "pending", f.request(ctx, t, "call-1", api.ID, ownerName(f.owner, api)).Status)
	failed := xerrors.New("chat busy")
	decision, err := chattool.DecideWorkspaceAttachment(ctx, f.reuse, f.chat.ID, chattool.WorkspaceAttachmentAnswer{
		ToolCallID: "call-1", WorkspaceID: api.ID, Approve: true,
	}, func(database.Store, forkdb.ChatWorkspaceAttachmentRequest) error { return failed })
	require.ErrorIs(t, err, failed)
	require.False(t, decision.Changed)
	require.Nil(t, decision.Chat)
	require.Equal(t, map[string]forkdb.ChatWorkspaceAttachmentStatus{"call-1": forkdb.ChatWorkspaceAttachmentStatusPending}, f.requests(ctx, t))
	require.False(t, f.boundTo(ctx, t).Valid)

	// The request can be answered once the chat can be told.
	decision, err = f.decide(ctx, "call-1", true)
	require.NoError(t, err)
	require.True(t, decision.Changed)
	require.Len(t, f.delivered, 1)
}

// TestDecideWorkspaceAttachmentUnauthoredMessage covers a user-role message
// nobody typed, such as an earlier outcome. It does not make a request
// stale.
func TestDecideWorkspaceAttachmentUnauthoredMessage(t *testing.T) {
	t.Parallel()
	f := newAttachmentFixture(t, nil)
	ctx := testutil.Context(t, testutil.WaitLong)
	api := f.workspace(t, f.owner, f.base, "api", database.WorkspaceTable{})
	f.userMessage(t)

	require.Equal(t, "pending", f.request(ctx, t, "call-1", api.ID, ownerName(f.owner, api)).Status)
	msg := dbgen.ChatMessage(t, f.db, database.ChatMessage{ChatID: f.chat.ID, Role: database.ChatMessageRoleUser})
	require.False(t, msg.CreatedBy.Valid)

	decision, err := f.decide(ctx, "call-1", true)
	require.NoError(t, err)
	require.Equal(t, forkdb.ChatWorkspaceAttachmentStatusAttached, decision.Request.Status)
}

// TestRequestWorkspaceAttachmentAutoAttachSupersedes covers a user who
// stops confirming while a request waits. The direct bind replaces the
// waiting request, so it cannot be answered and does not block creation.
func TestRequestWorkspaceAttachmentAutoAttachSupersedes(t *testing.T) {
	t.Parallel()
	f := newAttachmentFixture(t, nil)
	ctx := testutil.Context(t, testutil.WaitLong)
	api := f.workspace(t, f.owner, f.base, "api", database.WorkspaceTable{})
	other := f.workspace(t, f.owner, f.base, "other", database.WorkspaceTable{})

	require.Equal(t, "pending", f.request(ctx, t, "call-1", api.ID, ownerName(f.owner, api)).Status)
	f.skipConfirmation(ctx, t, true)
	require.Equal(t, "attached", f.request(ctx, t, "call-2", other.ID, ownerName(f.owner, other)).Status)
	require.Equal(t, uuid.NullUUID{UUID: other.ID, Valid: true}, f.boundTo(ctx, t))

	rows := f.requests(ctx, t)
	require.Equal(t, forkdb.ChatWorkspaceAttachmentStatusSuperseded, rows["call-1"])
	_, err := f.decide(ctx, "call-1", true)
	require.ErrorIs(t, err, chattool.ErrWorkspaceAttachmentNotPending)
	require.Equal(t, uuid.NullUUID{UUID: other.ID, Valid: true}, f.boundTo(ctx, t))
	require.Empty(t, f.delivered)

	guard := &chattool.WorkspaceAttachmentGuard{ChatID: f.chat.ID, Reuse: f.reuse}
	create := fantasy.NewAgentTool("create_workspace", "Create a workspace.",
		func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextResponse("created"), nil
		})
	resp, err := chattool.WithWorkspaceReuseHint(create, guard).Run(ctx, fantasy.ToolCall{ID: "create", Name: "create_workspace", Input: "{}"})
	require.NoError(t, err)
	require.NotContains(t, resp.Content, chattool.ErrWorkspaceAttachmentPending.Error())
}
