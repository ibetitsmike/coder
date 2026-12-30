package dbauthz

// This file is fork code: it authorizes the fork queries of package forkdb
// like the methods of querier authorize upstream's queries. See
// ../migrations/chatdmig/README.md#fork-queries.

import (
	"context"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/rbac/policy"
)

var _ forkdb.Wrapper = (*querier)(nil)

func (q *querier) ForkUnwrap() database.Store {
	return q.db
}

func (q *querier) ForkWrap(s forkdb.Store) forkdb.Store {
	return &forkQuerier{q: q, db: s}
}

// forkQuerier authorizes each fork query. It does not embed forkdb.Store, so
// a new fork query does not compile until it is authorized here.
type forkQuerier struct {
	q  *querier
	db forkdb.Store
}

var _ forkdb.Store = (*forkQuerier)(nil)

func (f *forkQuerier) AcquirePluginLeases(ctx context.Context, arg forkdb.AcquirePluginLeasesParams) ([]forkdb.Plugin, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceSystem); err != nil {
		return nil, err
	}
	return f.db.AcquirePluginLeases(ctx, arg)
}

// AcquireSharedLock serializes chat capacity accounting, which reads chats
// across every owner, so it needs site-wide chat read like
// GetSubagentCapacityCounts.
func (f *forkQuerier) AcquireSharedLock(ctx context.Context, lockID int64) error {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChat); err != nil {
		return err
	}
	return f.db.AcquireSharedLock(ctx, lockID)
}

// GetChatCreationLimitHit reads when the owner's chats were created.
func (f *forkQuerier) GetChatCreationLimitHit(ctx context.Context, arg forkdb.GetChatCreationLimitHitParams) (forkdb.GetChatCreationLimitHitRow, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChat.WithOwner(arg.OwnerID.String()).InOrg(arg.OrganizationID)); err != nil {
		return forkdb.GetChatCreationLimitHitRow{}, err
	}
	return f.db.GetChatCreationLimitHit(ctx, arg)
}

// GetChatWorkspaceCreationLimitHit reads when the owner's chats created
// workspaces.
func (f *forkQuerier) GetChatWorkspaceCreationLimitHit(ctx context.Context, arg forkdb.GetChatWorkspaceCreationLimitHitParams) (forkdb.GetChatWorkspaceCreationLimitHitRow, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChat.WithOwner(arg.OwnerID.String()).InOrg(arg.OrganizationID)); err != nil {
		return forkdb.GetChatWorkspaceCreationLimitHitRow{}, err
	}
	return f.db.GetChatWorkspaceCreationLimitHit(ctx, arg)
}

// InsertChatWorkspaceCreation records what a chat of the owner did, like the
// workspace binding of the chat.
func (f *forkQuerier) InsertChatWorkspaceCreation(ctx context.Context, arg forkdb.InsertChatWorkspaceCreationParams) error {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceChat.WithOwner(arg.OwnerID.String()).InOrg(arg.OrganizationID)); err != nil {
		return err
	}
	return f.db.InsertChatWorkspaceCreation(ctx, arg)
}

func (f *forkQuerier) InsertChatSafetyPause(ctx context.Context, arg forkdb.InsertChatSafetyPauseParams) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return err
	}
	return f.db.InsertChatSafetyPause(ctx, arg)
}

func (f *forkQuerier) EndChatSafetyPause(ctx context.Context, arg forkdb.EndChatSafetyPauseParams) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return err
	}
	return f.db.EndChatSafetyPause(ctx, arg)
}

func (f *forkQuerier) CancelChatWakeupsByChatID(ctx context.Context, arg forkdb.CancelChatWakeupsByChatIDParams) ([]forkdb.ChatWakeup, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return nil, err
	}
	return f.db.CancelChatWakeupsByChatID(ctx, arg)
}

func (f *forkQuerier) ConsumePluginLinkCode(ctx context.Context, arg forkdb.ConsumePluginLinkCodeParams) (forkdb.PluginLinkCode, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionDelete, rbac.ResourceSystem); err != nil {
		return forkdb.PluginLinkCode{}, err
	}
	return f.db.ConsumePluginLinkCode(ctx, arg)
}

// CountChatFamilyMessagesSince authorizes as a read of the sender chat.
func (f *forkQuerier) CountChatFamilyMessagesSince(ctx context.Context, arg forkdb.CountChatFamilyMessagesSinceParams) (int64, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.SenderChatID); err != nil {
		return 0, err
	}
	return f.db.CountChatFamilyMessagesSince(ctx, arg)
}

// GetChatReportMessages authorizes as a read of the chat, like upstream's
// GetChatMessagesByChatID.
func (f *forkQuerier) GetChatReportMessages(ctx context.Context, arg forkdb.GetChatReportMessagesParams) ([]forkdb.GetChatReportMessagesRow, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.ChatID); err != nil {
		return nil, err
	}
	return f.db.GetChatReportMessages(ctx, arg)
}

// DeleteChatFamilyMessagesBefore authorizes as an update of the sender chat.
func (f *forkQuerier) DeleteChatFamilyMessagesBefore(ctx context.Context, arg forkdb.DeleteChatFamilyMessagesBeforeParams) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.SenderChatID); err != nil {
		return err
	}
	return f.db.DeleteChatFamilyMessagesBefore(ctx, arg)
}

// GetChatFamilyMessageRecipient authorizes as a read of the sender chat.
func (f *forkQuerier) GetChatFamilyMessageRecipient(ctx context.Context, arg forkdb.GetChatFamilyMessageRecipientParams) (uuid.UUID, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.SenderChatID); err != nil {
		return uuid.Nil, err
	}
	return f.db.GetChatFamilyMessageRecipient(ctx, arg)
}

// CountChatUserNotificationsSince counts the notify_user sends of a chat.
// The notifier enqueues them, so it reads them as notification messages.
func (f *forkQuerier) CountChatUserNotificationsSince(ctx context.Context, arg forkdb.CountChatUserNotificationsSinceParams) (int64, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceNotificationMessage); err != nil {
		return 0, err
	}
	return f.db.CountChatUserNotificationsSince(ctx, arg)
}

// InsertChatUserNotification records a notify_user send, which the notifier
// enqueues as a notification message.
func (f *forkQuerier) InsertChatUserNotification(ctx context.Context, arg forkdb.InsertChatUserNotificationParams) error {
	if err := f.q.authorizeContext(ctx, policy.ActionCreate, rbac.ResourceNotificationMessage); err != nil {
		return err
	}
	return f.db.InsertChatUserNotification(ctx, arg)
}

// GetChatUserNotificationByToolCallID reads the record of a notify_user call,
// which the notifier enqueued as a notification message.
func (f *forkQuerier) GetChatUserNotificationByToolCallID(ctx context.Context, toolCallID uuid.UUID) (forkdb.ChatUserNotification, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceNotificationMessage); err != nil {
		return forkdb.ChatUserNotification{}, err
	}
	return f.db.GetChatUserNotificationByToolCallID(ctx, toolCallID)
}

// InsertChatUserNotificationForToolCall records a notify_user call under its
// tool-call ID, which the notifier enqueues as a notification message.
func (f *forkQuerier) InsertChatUserNotificationForToolCall(ctx context.Context, arg forkdb.InsertChatUserNotificationForToolCallParams) (int64, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionCreate, rbac.ResourceNotificationMessage); err != nil {
		return 0, err
	}
	return f.db.InsertChatUserNotificationForToolCall(ctx, arg)
}

// MarkChatUserNotificationSent marks a notify_user call as enqueued.
func (f *forkQuerier) MarkChatUserNotificationSent(ctx context.Context, arg forkdb.MarkChatUserNotificationSentParams) error {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceNotificationMessage); err != nil {
		return err
	}
	return f.db.MarkChatUserNotificationSent(ctx, arg)
}

func (f *forkQuerier) DeleteOldChatUserNotifications(ctx context.Context, limitCount int32) (int64, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionDelete, rbac.ResourceSystem); err != nil {
		return 0, err
	}
	return f.db.DeleteOldChatUserNotifications(ctx, limitCount)
}

// CountLiveSubagentsInFamily authorizes through the family's root chat.
func (f *forkQuerier) CountLiveSubagentsInFamily(ctx context.Context, rootChatID uuid.UUID) (int64, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, rootChatID); err != nil {
		return 0, err
	}
	return f.db.CountLiveSubagentsInFamily(ctx, rootChatID)
}

// DeleteChatPinnedSkills authorizes as an update of the owning chat.
func (f *forkQuerier) DeleteChatPinnedSkills(ctx context.Context, chatID uuid.UUID) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, chatID); err != nil {
		return err
	}
	return f.db.DeleteChatPinnedSkills(ctx, chatID)
}

// DeleteChatExcludedPluginPack authorizes as an update of the owning chat.
func (f *forkQuerier) DeleteChatExcludedPluginPack(ctx context.Context, arg forkdb.DeleteChatExcludedPluginPackParams) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return err
	}
	return f.db.DeleteChatExcludedPluginPack(ctx, arg)
}

// DeleteChatSecretAnswer authorizes as an update of the owning chat.
func (f *forkQuerier) DeleteChatPluginPack(ctx context.Context, arg forkdb.DeleteChatPluginPackParams) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return err
	}
	return f.db.DeleteChatPluginPack(ctx, arg)
}

func (f *forkQuerier) DeleteChatSecretAnswer(ctx context.Context, arg forkdb.DeleteChatSecretAnswerParams) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return err
	}
	return f.db.DeleteChatSecretAnswer(ctx, arg)
}

func (f *forkQuerier) DeleteOldChatSecretAnswers(ctx context.Context, limitCount int32) (int64, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionDelete, rbac.ResourceSystem); err != nil {
		return 0, err
	}
	return f.db.DeleteOldChatSecretAnswers(ctx, limitCount)
}

func (f *forkQuerier) DeleteOldChatWakeupRunCounts(ctx context.Context) (int64, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionDelete, rbac.ResourceSystem); err != nil {
		return 0, err
	}
	return f.db.DeleteOldChatWakeupRunCounts(ctx)
}

func (f *forkQuerier) DeleteOldChatWakeups(ctx context.Context, limitCount int32) (int64, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionDelete, rbac.ResourceSystem); err != nil {
		return 0, err
	}
	return f.db.DeleteOldChatWakeups(ctx, limitCount)
}

func (f *forkQuerier) DeleteOldWorkflowRuns(ctx context.Context, limitCount int32) (int64, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionDelete, rbac.ResourceSystem); err != nil {
		return 0, err
	}
	return f.db.DeleteOldWorkflowRuns(ctx, limitCount)
}

func (f *forkQuerier) DeleteExpiredPluginLinkCodes(ctx context.Context, limitCount int32) (int64, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionDelete, rbac.ResourceSystem); err != nil {
		return 0, err
	}
	return f.db.DeleteExpiredPluginLinkCodes(ctx, limitCount)
}

func (f *forkQuerier) DeleteOrganizationAgentDefinitionByName(ctx context.Context, arg forkdb.DeleteOrganizationAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	fetch := func(ctx context.Context, arg forkdb.DeleteOrganizationAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
		return f.db.GetOrganizationAgentDefinitionByName(ctx, forkdb.GetOrganizationAgentDefinitionByNameParams(arg))
	}
	return fetchAndQuery(f.q.log, f.q.auth, policy.ActionDelete, fetch, f.db.DeleteOrganizationAgentDefinitionByName)(ctx, arg)
}

func (f *forkQuerier) DeletePluginByID(ctx context.Context, id uuid.UUID) error {
	return deleteQ(f.q.log, f.q.auth, f.db.GetPluginByID, f.db.DeletePluginByID)(ctx, id)
}

func (f *forkQuerier) DeletePluginLinkCodesByUser(ctx context.Context, arg forkdb.DeletePluginLinkCodesByUserParams) error {
	if err := f.q.authorizeContext(ctx, policy.ActionDelete, rbac.ResourceSystem); err != nil {
		return err
	}
	return f.db.DeletePluginLinkCodesByUser(ctx, arg)
}

func (f *forkQuerier) DeletePluginPackByID(ctx context.Context, id uuid.UUID) error {
	return deleteQ(f.q.log, f.q.auth, f.db.GetPluginPackByID, f.db.DeletePluginPackByID)(ctx, id)
}

func (f *forkQuerier) DeletePluginPackResources(ctx context.Context, packID uuid.UUID) error {
	if err := f.authorizePluginPackUpdate(ctx, packID); err != nil {
		return err
	}
	return f.db.DeletePluginPackResources(ctx, packID)
}

func (f *forkQuerier) DeletePluginPackProject(ctx context.Context, arg forkdb.DeletePluginPackProjectParams) error {
	if err := f.q.authorizeChatProjectConfig(ctx, policy.ActionUpdate, arg.ProjectID); err != nil {
		return err
	}
	return f.db.DeletePluginPackProject(ctx, arg)
}

func (f *forkQuerier) DeletePluginUserLink(ctx context.Context, arg forkdb.DeletePluginUserLinkParams) error {
	if err := f.q.authorizeContext(ctx, policy.ActionDelete, rbac.ResourceSystem); err != nil {
		return err
	}
	return f.db.DeletePluginUserLink(ctx, arg)
}

func (f *forkQuerier) DeleteProjectAgentDefinitionByName(ctx context.Context, arg forkdb.DeleteProjectAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	if err := f.q.authorizeChatProjectConfig(ctx, policy.ActionUpdate, arg.ProjectID); err != nil {
		return forkdb.AgentDefinition{}, err
	}
	return f.db.DeleteProjectAgentDefinitionByName(ctx, arg)
}

func (f *forkQuerier) DeleteUserAgentDefinitionByName(ctx context.Context, arg forkdb.DeleteUserAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	if err := f.authorizeUserAgentDefinition(ctx, policy.ActionDelete, arg.OrganizationID, arg.UserID); err != nil {
		return forkdb.AgentDefinition{}, err
	}
	return f.db.DeleteUserAgentDefinitionByName(ctx, arg)
}

func (f *forkQuerier) EnsurePluginChatBinding(ctx context.Context, arg forkdb.EnsurePluginChatBindingParams) error {
	if err := f.q.authorizeContext(ctx, policy.ActionCreate, rbac.ResourceSystem); err != nil {
		return err
	}
	return f.db.EnsurePluginChatBinding(ctx, arg)
}

func (f *forkQuerier) EnsurePluginChatBindings(ctx context.Context, pluginID uuid.UUID) error {
	if err := f.q.authorizeContext(ctx, policy.ActionCreate, rbac.ResourceSystem); err != nil {
		return err
	}
	return f.db.EnsurePluginChatBindings(ctx, pluginID)
}

func (f *forkQuerier) GetChatOrganizationRunawaySettings(ctx context.Context, organizationID uuid.UUID) (forkdb.ChatOrganizationRunawaySetting, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChatModelConfig.InOrg(organizationID)); err != nil {
		return forkdb.ChatOrganizationRunawaySetting{}, err
	}
	return f.db.GetChatOrganizationRunawaySettings(ctx, organizationID)
}

func (f *forkQuerier) GetChatOrganizationSubagentLimits(ctx context.Context, organizationID uuid.UUID) (forkdb.ChatOrganizationSubagentLimit, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChatModelConfig.InOrg(organizationID)); err != nil {
		return forkdb.ChatOrganizationSubagentLimit{}, err
	}
	return f.db.GetChatOrganizationSubagentLimits(ctx, organizationID)
}

func (f *forkQuerier) GetChatOrganizationTokenBudget(ctx context.Context, organizationID uuid.UUID) (forkdb.ChatOrganizationTokenBudget, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChatModelConfig.InOrg(organizationID)); err != nil {
		return forkdb.ChatOrganizationTokenBudget{}, err
	}
	return f.db.GetChatOrganizationTokenBudget(ctx, organizationID)
}

func (f *forkQuerier) GetChatOrganizationWakeupCaps(ctx context.Context, organizationID uuid.UUID) (forkdb.ChatOrganizationWakeupCap, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChatModelConfig.InOrg(organizationID)); err != nil {
		return forkdb.ChatOrganizationWakeupCap{}, err
	}
	return f.db.GetChatOrganizationWakeupCaps(ctx, organizationID)
}

// GetChatSubagentByChatID authorizes through the owning chat.
func (f *forkQuerier) GetChatSubagentByChatID(ctx context.Context, chatID uuid.UUID) (forkdb.ChatSubagent, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, chatID); err != nil {
		return forkdb.ChatSubagent{}, err
	}
	return f.db.GetChatSubagentByChatID(ctx, chatID)
}

// GetChatSubagentMessageRecipient authorizes as a read of the sender chat.
func (f *forkQuerier) GetChatSubagentMessageRecipient(ctx context.Context, arg forkdb.GetChatSubagentMessageRecipientParams) (uuid.UUID, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.SenderChatID); err != nil {
		return uuid.Nil, err
	}
	return f.db.GetChatSubagentMessageRecipient(ctx, arg)
}

// DeleteChatSubagentMessagesBefore authorizes as an update of the sender chat.
func (f *forkQuerier) DeleteChatSubagentMessagesBefore(ctx context.Context, arg forkdb.DeleteChatSubagentMessagesBeforeParams) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.SenderChatID); err != nil {
		return err
	}
	return f.db.DeleteChatSubagentMessagesBefore(ctx, arg)
}

// GetChatSubagentTypesByChatIDs is system-only: it reads many chats at once,
// so callers must already have read the chats they pass.
func (f *forkQuerier) GetChatSubagentTypesByChatIDs(ctx context.Context, chatIDs []uuid.UUID) ([]forkdb.GetChatSubagentTypesByChatIDsRow, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceSystem); err != nil {
		return nil, err
	}
	return f.db.GetChatSubagentTypesByChatIDs(ctx, chatIDs)
}

// GetChatActivityByChatIDs is system-only, like GetChatSubagentTypesByChatIDs:
// callers must already have read the chats they pass.
func (f *forkQuerier) GetChatActivityByChatIDs(ctx context.Context, chatIDs []uuid.UUID) ([]forkdb.GetChatActivityByChatIDsRow, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceSystem); err != nil {
		return nil, err
	}
	return f.db.GetChatActivityByChatIDs(ctx, chatIDs)
}

// GetChatFamilyActivity is system-only: its result goes to the owner of the
// chat, and it holds only chats of that owner.
func (f *forkQuerier) GetChatFamilyActivity(ctx context.Context, chatID uuid.UUID) ([]forkdb.GetChatFamilyActivityRow, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceSystem); err != nil {
		return nil, err
	}
	return f.db.GetChatFamilyActivity(ctx, chatID)
}

// GetChatSubagentsByParentChatID authorizes through the parent chat.
func (f *forkQuerier) GetChatSubagentsByParentChatID(ctx context.Context, parentChatID uuid.UUID) ([]forkdb.ChatSubagent, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, parentChatID); err != nil {
		return nil, err
	}
	return f.db.GetChatSubagentsByParentChatID(ctx, parentChatID)
}

// GetChatIDsByMCPServerConfigID is system-only: it reads the chats of every
// user that selected the config.
func (f *forkQuerier) GetChatIDsByMCPServerConfigID(ctx context.Context, mcpServerConfigID uuid.UUID) ([]uuid.UUID, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceSystem); err != nil {
		return nil, err
	}
	return f.db.GetChatIDsByMCPServerConfigID(ctx, mcpServerConfigID)
}

// GetChatSubtreeIDs authorizes through the subtree's root chat.
func (f *forkQuerier) GetChatSubtreeIDs(ctx context.Context, rootID uuid.UUID) ([]forkdb.GetChatSubtreeIDsRow, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, rootID); err != nil {
		return nil, err
	}
	return f.db.GetChatSubtreeIDs(ctx, rootID)
}

// GetDescendantChatsByRootIDs authorizes each descendant independently,
// like upstream's GetChildChatsByParentIDs.
func (f *forkQuerier) GetDescendantChatsByRootIDs(ctx context.Context, arg forkdb.GetDescendantChatsByRootIDsParams) ([]forkdb.GetDescendantChatsByRootIDsRow, error) {
	return fetchWithPostFilter(f.q.auth, policy.ActionRead, f.db.GetDescendantChatsByRootIDs)(ctx, arg)
}

// DeleteChatNote authorizes as an update of the owning chat.
func (f *forkQuerier) DeleteChatNote(ctx context.Context, arg forkdb.DeleteChatNoteParams) (int64, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return 0, err
	}
	return f.db.DeleteChatNote(ctx, arg)
}

// GetChatNote authorizes through the owning chat.
func (f *forkQuerier) GetChatNote(ctx context.Context, arg forkdb.GetChatNoteParams) (forkdb.ChatNote, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.ChatID); err != nil {
		return forkdb.ChatNote{}, err
	}
	return f.db.GetChatNote(ctx, arg)
}

// GetChatNoteCall authorizes through the owning chat.
func (f *forkQuerier) GetChatNoteCall(ctx context.Context, arg forkdb.GetChatNoteCallParams) (forkdb.ChatNoteCall, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.ChatID); err != nil {
		return forkdb.ChatNoteCall{}, err
	}
	return f.db.GetChatNoteCall(ctx, arg)
}

// AppendChatNestedCallEvent authorizes as an update of the owning chat.
func (f *forkQuerier) AppendChatNestedCallEvent(ctx context.Context, arg forkdb.AppendChatNestedCallEventParams) (forkdb.ChatNestedCallEvent, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.ChatNestedCallEvent{}, err
	}
	return f.db.AppendChatNestedCallEvent(ctx, arg)
}

// GetChatNestedCall authorizes through the owning chat.
func (f *forkQuerier) GetChatNestedCall(ctx context.Context, arg forkdb.GetChatNestedCallParams) (forkdb.ChatNestedCall, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.ChatID); err != nil {
		return forkdb.ChatNestedCall{}, err
	}
	return f.db.GetChatNestedCall(ctx, arg)
}

// GetChatNestedCallCursor authorizes through the owning chat.
func (f *forkQuerier) GetChatNestedCallCursor(ctx context.Context, chatID uuid.UUID) (int64, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, chatID); err != nil {
		return 0, err
	}
	return f.db.GetChatNestedCallCursor(ctx, chatID)
}

// GetChatNestedCallForUpdate locks the call for a write, so it authorizes as
// an update of the owning chat.
func (f *forkQuerier) GetChatNestedCallForUpdate(ctx context.Context, arg forkdb.GetChatNestedCallForUpdateParams) (forkdb.ChatNestedCall, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.ChatNestedCall{}, err
	}
	return f.db.GetChatNestedCallForUpdate(ctx, arg)
}

// InsertChatNestedCall authorizes as an update of the owning chat.
func (f *forkQuerier) InsertChatNestedCall(ctx context.Context, arg forkdb.InsertChatNestedCallParams) (forkdb.ChatNestedCall, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.ChatNestedCall{}, err
	}
	return f.db.InsertChatNestedCall(ctx, arg)
}

// ListChatNestedCallEvents authorizes through the owning chat.
func (f *forkQuerier) ListChatNestedCallEvents(ctx context.Context, arg forkdb.ListChatNestedCallEventsParams) ([]forkdb.ChatNestedCallEvent, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.ChatID); err != nil {
		return nil, err
	}
	return f.db.ListChatNestedCallEvents(ctx, arg)
}

// ListChatNestedCalls authorizes through the owning chat.
func (f *forkQuerier) ListChatNestedCalls(ctx context.Context, arg forkdb.ListChatNestedCallsParams) ([]forkdb.ChatNestedCall, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.ChatID); err != nil {
		return nil, err
	}
	return f.db.ListChatNestedCalls(ctx, arg)
}

// ListChatNestedCallTouchedPaths authorizes through the owning chat.
func (f *forkQuerier) ListChatNestedCallTouchedPaths(ctx context.Context, arg forkdb.ListChatNestedCallTouchedPathsParams) ([][]string, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.ChatID); err != nil {
		return nil, err
	}
	return f.db.ListChatNestedCallTouchedPaths(ctx, arg)
}

// ListChatNestedCallsLeaseExpired spans chats, so it needs site-wide chat
// access, like chatd's.
func (f *forkQuerier) ListChatNestedCallsLeaseExpired(ctx context.Context, arg forkdb.ListChatNestedCallsLeaseExpiredParams) ([]forkdb.ChatNestedCall, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChat); err != nil {
		return nil, err
	}
	return f.db.ListChatNestedCallsLeaseExpired(ctx, arg)
}

func (f *forkQuerier) PurgeChatNestedCallPayloads(ctx context.Context, arg forkdb.PurgeChatNestedCallPayloadsParams) (int64, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionDelete, rbac.ResourceSystem); err != nil {
		return 0, err
	}
	return f.db.PurgeChatNestedCallPayloads(ctx, arg)
}

// ClearChatNestedCallRewrite authorizes as an update of the owning chat.
func (f *forkQuerier) ClearChatNestedCallRewrite(ctx context.Context, arg forkdb.ClearChatNestedCallRewriteParams) (int64, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return 0, err
	}
	return f.db.ClearChatNestedCallRewrite(ctx, arg)
}

// GetChatNestedCallEffectiveInput returns the exact input a hook rewrote,
// which the transcript does not show, so like GetChatClientPendingCall it
// requires update access to the owning chat, not read access.
func (f *forkQuerier) GetChatNestedCallEffectiveInput(ctx context.Context, arg forkdb.GetChatNestedCallEffectiveInputParams) (forkdb.ChatNestedCallEffectiveInput, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.ChatNestedCallEffectiveInput{}, err
	}
	return f.db.GetChatNestedCallEffectiveInput(ctx, arg)
}

// RecordChatNestedCallAdmission authorizes as an update of the owning chat.
func (f *forkQuerier) RecordChatNestedCallAdmission(ctx context.Context, arg forkdb.RecordChatNestedCallAdmissionParams) (forkdb.RecordChatNestedCallAdmissionRow, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.RecordChatNestedCallAdmissionRow{}, err
	}
	return f.db.RecordChatNestedCallAdmission(ctx, arg)
}

// UpdateChatNestedCall authorizes as an update of the owning chat.
func (f *forkQuerier) UpdateChatNestedCall(ctx context.Context, arg forkdb.UpdateChatNestedCallParams) (forkdb.ChatNestedCall, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.ChatNestedCall{}, err
	}
	return f.db.UpdateChatNestedCall(ctx, arg)
}

// DeleteChatClientPendingCall authorizes as an update of the owning chat.
func (f *forkQuerier) DeleteChatClientPendingCall(ctx context.Context, arg forkdb.DeleteChatClientPendingCallParams) (int64, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return 0, err
	}
	return f.db.DeleteChatClientPendingCall(ctx, arg)
}

// DeleteChatClientPendingCalls authorizes as an update of the owning chat.
func (f *forkQuerier) DeleteChatClientPendingCalls(ctx context.Context, chatID uuid.UUID) (int64, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, chatID); err != nil {
		return 0, err
	}
	return f.db.DeleteChatClientPendingCalls(ctx, chatID)
}

// GetChatClientPendingCall returns the private effective input that the
// hooks produced, which the transcript does not show, so like secret answers
// it requires update access to the owning chat, not read access.
func (f *forkQuerier) GetChatClientPendingCall(ctx context.Context, arg forkdb.GetChatClientPendingCallParams) (forkdb.ChatClientPendingCall, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.ChatClientPendingCall{}, err
	}
	return f.db.GetChatClientPendingCall(ctx, arg)
}

// InsertChatClientPendingCall authorizes as an update of the owning chat.
func (f *forkQuerier) InsertChatClientPendingCall(ctx context.Context, arg forkdb.InsertChatClientPendingCallParams) (forkdb.ChatClientPendingCall, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.ChatClientPendingCall{}, err
	}
	return f.db.InsertChatClientPendingCall(ctx, arg)
}

// ClaimChatClientPendingMarkerPost authorizes as an update of the owning
// chat, like the marker it claims.
func (f *forkQuerier) ClaimChatClientPendingMarkerPost(ctx context.Context, arg forkdb.ClaimChatClientPendingMarkerPostParams) (forkdb.ChatClientPendingMarker, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.ChatClientPendingMarker{}, err
	}
	return f.db.ClaimChatClientPendingMarkerPost(ctx, arg)
}

// DeleteChatClientPendingMarker authorizes as an update of the owning chat.
func (f *forkQuerier) DeleteChatClientPendingMarker(ctx context.Context, arg forkdb.DeleteChatClientPendingMarkerParams) (int64, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return 0, err
	}
	return f.db.DeleteChatClientPendingMarker(ctx, arg)
}

// DeleteChatClientPendingMarkers authorizes as an update of the owning chat.
func (f *forkQuerier) DeleteChatClientPendingMarkers(ctx context.Context, chatID uuid.UUID) (int64, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, chatID); err != nil {
		return 0, err
	}
	return f.db.DeleteChatClientPendingMarkers(ctx, chatID)
}

// GetChatClientPendingMarker requires update access to the owning chat, like
// the pending row it marks, because only the chat state transitions read it.
func (f *forkQuerier) GetChatClientPendingMarker(ctx context.Context, arg forkdb.GetChatClientPendingMarkerParams) (forkdb.ChatClientPendingMarker, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.ChatClientPendingMarker{}, err
	}
	return f.db.GetChatClientPendingMarker(ctx, arg)
}

// InsertChatClientPendingMarker authorizes as an update of the owning chat.
func (f *forkQuerier) InsertChatClientPendingMarker(ctx context.Context, arg forkdb.InsertChatClientPendingMarkerParams) (forkdb.ChatClientPendingMarker, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.ChatClientPendingMarker{}, err
	}
	return f.db.InsertChatClientPendingMarker(ctx, arg)
}

// GetChatTodosByChatID authorizes through the owning chat.
func (f *forkQuerier) GetChatTodosByChatID(ctx context.Context, chatID uuid.UUID) (forkdb.ChatTodo, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, chatID); err != nil {
		return forkdb.ChatTodo{}, err
	}
	return f.db.GetChatTodosByChatID(ctx, chatID)
}

// GetPendingChatDescendantQuestion authorizes through the owning chat.
func (f *forkQuerier) GetPendingChatDescendantQuestion(ctx context.Context, chatID uuid.UUID) (forkdb.ChatDescendantQuestion, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, chatID); err != nil {
		return forkdb.ChatDescendantQuestion{}, err
	}
	return f.db.GetPendingChatDescendantQuestion(ctx, chatID)
}

// GetChatPinnedSkillsByChatID authorizes through the owning chat.
func (f *forkQuerier) GetChatPinnedSkillsByChatID(ctx context.Context, chatID uuid.UUID) ([]forkdb.ChatPinnedSkill, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, chatID); err != nil {
		return nil, err
	}
	return f.db.GetChatPinnedSkillsByChatID(ctx, chatID)
}

// GetChatSecretAnswersByChatID returns secret values, so it requires update
// access to the owning chat, not read access.
func (f *forkQuerier) GetChatSecretAnswersByChatID(ctx context.Context, chatID uuid.UUID) ([]forkdb.ChatSecretAnswer, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, chatID); err != nil {
		return nil, err
	}
	return f.db.GetChatSecretAnswersByChatID(ctx, chatID)
}

func (f *forkQuerier) GetChatWakeupByID(ctx context.Context, id uuid.UUID) (forkdb.ChatWakeup, error) {
	return f.authorizeChatWakeup(ctx, policy.ActionRead, id)
}

func (f *forkQuerier) GetChatWakeupByIDForUpdate(ctx context.Context, id uuid.UUID) (forkdb.ChatWakeup, error) {
	if err := f.authorizeChatWakeupID(ctx, policy.ActionUpdate, id); err != nil {
		return forkdb.ChatWakeup{}, err
	}
	return f.db.GetChatWakeupByIDForUpdate(ctx, id)
}

// GetSubagentCapacityCounts counts chats across every owner, so it needs
// site-wide chat read, like CountChatCapacityActiveByPool.
func (f *forkQuerier) GetSubagentCapacityCounts(ctx context.Context, arg forkdb.GetSubagentCapacityCountsParams) ([]forkdb.GetSubagentCapacityCountsRow, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChat); err != nil {
		return nil, err
	}
	return f.db.GetSubagentCapacityCounts(ctx, arg)
}

// GetWorkflowRun authorizes through the run's chat. A caller with site-wide
// chat permission skips the read of the chat, which no longer contributes to
// the decision (fork issue #292).
func (f *forkQuerier) GetWorkflowRun(ctx context.Context, id uuid.UUID) (forkdb.WorkflowRun, error) {
	run, err := f.db.GetWorkflowRun(ctx, id)
	if err != nil {
		return forkdb.WorkflowRun{}, err
	}
	if !f.actsOnAllChats(ctx) {
		if err := f.authorizeChat(ctx, policy.ActionRead, run.ChatID); err != nil {
			return forkdb.WorkflowRun{}, err
		}
	}
	return run, nil
}

// GetWorkflowStepsByRun authorizes through the run's chat. A caller with
// site-wide chat permission skips the reads, which no longer contribute to
// the decision (fork issue #292).
func (f *forkQuerier) GetWorkflowStepsByRun(ctx context.Context, runID uuid.UUID) ([]forkdb.WorkflowStep, error) {
	if f.actsOnAllChats(ctx) {
		return f.db.GetWorkflowStepsByRun(ctx, runID)
	}
	run, err := f.db.GetWorkflowRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if err := f.authorizeChat(ctx, policy.ActionRead, run.ChatID); err != nil {
		return nil, err
	}
	return f.db.GetWorkflowStepsByRun(ctx, runID)
}

// GetWorkflowStep authorizes through the step's run's chat. A caller with
// site-wide chat permission skips the reads of the run and the chat, which no
// longer contribute to the decision (fork issue #292).
func (f *forkQuerier) GetWorkflowStep(ctx context.Context, id uuid.UUID) (forkdb.WorkflowStep, error) {
	step, err := f.db.GetWorkflowStep(ctx, id)
	if err != nil {
		return forkdb.WorkflowStep{}, err
	}
	if !f.actsOnAllChats(ctx) {
		run, err := f.db.GetWorkflowRun(ctx, step.RunID)
		if err != nil {
			return forkdb.WorkflowStep{}, err
		}
		if err := f.authorizeChat(ctx, policy.ActionRead, run.ChatID); err != nil {
			return forkdb.WorkflowStep{}, err
		}
	}
	return step, nil
}

func (f *forkQuerier) GetOrganizationAgentDefinitionByName(ctx context.Context, arg forkdb.GetOrganizationAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	return fetch(f.q.log, f.q.auth, f.db.GetOrganizationAgentDefinitionByName)(ctx, arg)
}

func (f *forkQuerier) GetOrganizationAgentDefinitionByNameForUpdate(ctx context.Context, arg forkdb.GetOrganizationAgentDefinitionByNameForUpdateParams) (forkdb.AgentDefinition, error) {
	return fetch(f.q.log, f.q.auth, f.db.GetOrganizationAgentDefinitionByNameForUpdate)(ctx, arg)
}

func (f *forkQuerier) GetLinkablePluginsByUserID(ctx context.Context, userID uuid.UUID) ([]forkdb.GetLinkablePluginsByUserIDRow, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceSystem); err != nil {
		return nil, err
	}
	return f.db.GetLinkablePluginsByUserID(ctx, userID)
}

func (f *forkQuerier) GetPluginByID(ctx context.Context, id uuid.UUID) (forkdb.Plugin, error) {
	return fetch(f.q.log, f.q.auth, f.db.GetPluginByID)(ctx, id)
}

func (f *forkQuerier) GetPluginChatBindingsDue(ctx context.Context, arg forkdb.GetPluginChatBindingsDueParams) ([]forkdb.GetPluginChatBindingsDueRow, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceSystem); err != nil {
		return nil, err
	}
	return f.db.GetPluginChatBindingsDue(ctx, arg)
}

func (f *forkQuerier) GetPluginLeaseSummary(ctx context.Context, runnerID uuid.UUID) (forkdb.GetPluginLeaseSummaryRow, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceSystem); err != nil {
		return forkdb.GetPluginLeaseSummaryRow{}, err
	}
	return f.db.GetPluginLeaseSummary(ctx, runnerID)
}

func (f *forkQuerier) GetPluginPackByID(ctx context.Context, id uuid.UUID) (forkdb.PluginPack, error) {
	return fetch(f.q.log, f.q.auth, f.db.GetPluginPackByID)(ctx, id)
}

func (f *forkQuerier) GetPluginPackCommitPaths(ctx context.Context, packID uuid.UUID) ([]forkdb.GetPluginPackCommitPathsRow, error) {
	if _, err := f.GetPluginPackByID(ctx, packID); err != nil {
		return nil, err
	}
	return f.db.GetPluginPackCommitPaths(ctx, packID)
}

func (f *forkQuerier) GetPluginPackResources(ctx context.Context, packID uuid.UUID) ([]forkdb.PluginPackResource, error) {
	if _, err := f.GetPluginPackByID(ctx, packID); err != nil {
		return nil, err
	}
	return f.db.GetPluginPackResources(ctx, packID)
}

func (f *forkQuerier) GetPluginPackSources(ctx context.Context, organizationID uuid.UUID) (forkdb.PluginPackSource, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceOrganizationSkill.InOrg(organizationID)); err != nil {
		return forkdb.PluginPackSource{}, err
	}
	return f.db.GetPluginPackSources(ctx, organizationID)
}

// GetExcludedPluginPacksByChatID authorizes through the owning chat, like
// GetPluginPacksByChatID.
func (f *forkQuerier) GetExcludedPluginPacksByChatID(ctx context.Context, chatID uuid.UUID) ([]forkdb.GetExcludedPluginPacksByChatIDRow, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, chatID); err != nil {
		return nil, err
	}
	return f.db.GetExcludedPluginPacksByChatID(ctx, chatID)
}

// GetPluginPacksByChatID authorizes through the owning chat. It returns only
// the names and commits of packs, which members of the chat may see even
// though they cannot read the packs.
func (f *forkQuerier) GetPluginPacksByChatID(ctx context.Context, chatID uuid.UUID) ([]forkdb.GetPluginPacksByChatIDRow, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, chatID); err != nil {
		return nil, err
	}
	return f.db.GetPluginPacksByChatID(ctx, chatID)
}

func (f *forkQuerier) GetPluginPacksByOrganizationID(ctx context.Context, organizationID uuid.UUID) ([]forkdb.PluginPack, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceOrganizationSkill.InOrg(organizationID)); err != nil {
		return nil, err
	}
	return f.db.GetPluginPacksByOrganizationID(ctx, organizationID)
}

// GetPluginPacksByProjectID authorizes through the project, like
// GetPluginPacksByChatID.
func (f *forkQuerier) GetPluginPacksByProjectID(ctx context.Context, projectID uuid.UUID) ([]forkdb.GetPluginPacksByProjectIDRow, error) {
	if err := f.q.authorizeChatProjectConfig(ctx, policy.ActionRead, projectID); err != nil {
		return nil, err
	}
	return f.db.GetPluginPacksByProjectID(ctx, projectID)
}

func (f *forkQuerier) GetPluginUserLink(ctx context.Context, arg forkdb.GetPluginUserLinkParams) (forkdb.PluginUserLink, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceSystem); err != nil {
		return forkdb.PluginUserLink{}, err
	}
	return f.db.GetPluginUserLink(ctx, arg)
}

func (f *forkQuerier) GetPluginUserLinksByPluginAndUser(ctx context.Context, arg forkdb.GetPluginUserLinksByPluginAndUserParams) ([]forkdb.PluginUserLink, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceSystem); err != nil {
		return nil, err
	}
	return f.db.GetPluginUserLinksByPluginAndUser(ctx, arg)
}

func (f *forkQuerier) GetPluginUserLinksByPluginID(ctx context.Context, pluginID uuid.UUID) ([]forkdb.PluginUserLink, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceSystem); err != nil {
		return nil, err
	}
	return f.db.GetPluginUserLinksByPluginID(ctx, pluginID)
}

func (f *forkQuerier) GetPluginUserLinksByUserID(ctx context.Context, userID uuid.UUID) ([]forkdb.PluginUserLink, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceSystem); err != nil {
		return nil, err
	}
	return f.db.GetPluginUserLinksByUserID(ctx, userID)
}

func (f *forkQuerier) GetPluginsByOrganizationID(ctx context.Context, organizationID uuid.UUID) ([]forkdb.Plugin, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourcePlugin.InOrg(organizationID)); err != nil {
		return nil, err
	}
	return f.db.GetPluginsByOrganizationID(ctx, organizationID)
}

func (f *forkQuerier) GetProjectAgentDefinitionByName(ctx context.Context, arg forkdb.GetProjectAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	if err := f.q.authorizeChatProjectConfig(ctx, policy.ActionRead, arg.ProjectID); err != nil {
		return forkdb.AgentDefinition{}, err
	}
	return f.db.GetProjectAgentDefinitionByName(ctx, arg)
}

func (f *forkQuerier) GetUserAgentDefinitionByName(ctx context.Context, arg forkdb.GetUserAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	if err := f.authorizeUserAgentDefinition(ctx, policy.ActionRead, arg.OrganizationID, arg.UserID); err != nil {
		return forkdb.AgentDefinition{}, err
	}
	return f.db.GetUserAgentDefinitionByName(ctx, arg)
}

// InsertChatFamilyMessage authorizes as an update of the recipient chat, which
// the message is sent to.
func (f *forkQuerier) InsertChatFamilyMessage(ctx context.Context, arg forkdb.InsertChatFamilyMessageParams) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.RecipientChatID); err != nil {
		return err
	}
	return f.db.InsertChatFamilyMessage(ctx, arg)
}

// GetChatFileInfo authorizes like upstream's GetChatFileByID: a read of the
// file, or of a chat that the file is linked to.
func (f *forkQuerier) GetChatFileInfo(ctx context.Context, id uuid.UUID) (forkdb.GetChatFileInfoRow, error) {
	info, err := f.db.GetChatFileInfo(ctx, id)
	if err != nil {
		return forkdb.GetChatFileInfoRow{}, err
	}
	fileErr := f.q.authorizeContext(ctx, policy.ActionRead, info)
	if fileErr == nil {
		return info, nil
	}
	prepared, err := prepareSQLFilter(ctx, f.q.auth, policy.ActionRead, rbac.ResourceChat.Type)
	if err != nil {
		return forkdb.GetChatFileInfoRow{}, xerrors.Errorf("(dev error) prepare sql filter: %w", err)
	}
	chats, err := f.q.db.GetAuthorizedChatsByChatFileID(ctx, id, prepared)
	if err != nil {
		return forkdb.GetChatFileInfoRow{}, err
	}
	if len(chats) == 0 {
		return forkdb.GetChatFileInfoRow{}, fileErr
	}
	return info, nil
}

// GetChatFilePiece authorizes like GetChatFileInfo, before it reads content.
func (f *forkQuerier) GetChatFilePiece(ctx context.Context, arg forkdb.GetChatFilePieceParams) ([]byte, error) {
	if _, err := f.GetChatFileInfo(ctx, arg.ID); err != nil {
		return nil, err
	}
	return f.db.GetChatFilePiece(ctx, arg)
}

// InsertChatFileIfAbsent authorizes as a create of a chat of the file owner
// in the file organization, like upstream's InsertChatFile.
func (f *forkQuerier) InsertChatFileIfAbsent(ctx context.Context, arg forkdb.InsertChatFileIfAbsentParams) (int64, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionCreate, rbac.ResourceChat.WithOwner(arg.OwnerID.String()).InOrg(arg.OrganizationID)); err != nil {
		return 0, err
	}
	return f.db.InsertChatFileIfAbsent(ctx, arg)
}

// InsertChatSecretAnswer authorizes as an update of the owning chat.
// InsertChatPinnedSkills authorizes as an update of the owning chat.
func (f *forkQuerier) InsertChatPinnedSkills(ctx context.Context, arg forkdb.InsertChatPinnedSkillsParams) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return err
	}
	return f.db.InsertChatPinnedSkills(ctx, arg)
}

// InsertChatExcludedPluginPack authorizes as an update of the chat, like
// InsertChatPluginPack.
func (f *forkQuerier) InsertChatExcludedPluginPack(ctx context.Context, arg forkdb.InsertChatExcludedPluginPackParams) (forkdb.ChatExcludedPluginPack, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.ChatExcludedPluginPack{}, err
	}
	return f.db.InsertChatExcludedPluginPack(ctx, arg)
}

// InsertChatPluginPack authorizes as an update of the chat and not as a read
// of the pack: enabling a pack mirrors enabling a skill, and the query only
// accepts a pack of the chat's organization.
func (f *forkQuerier) InsertChatPluginPack(ctx context.Context, arg forkdb.InsertChatPluginPackParams) (forkdb.ChatPluginPack, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.ChatPluginPack{}, err
	}
	return f.db.InsertChatPluginPack(ctx, arg)
}

func (f *forkQuerier) InsertChatSecretAnswer(ctx context.Context, arg forkdb.InsertChatSecretAnswerParams) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return err
	}
	return f.db.InsertChatSecretAnswer(ctx, arg)
}

// InsertChatSubagentMessage authorizes as an update of the recipient chat,
// which the message is sent to.
func (f *forkQuerier) InsertChatSubagentMessage(ctx context.Context, arg forkdb.InsertChatSubagentMessageParams) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.RecipientChatID); err != nil {
		return err
	}
	return f.db.InsertChatSubagentMessage(ctx, arg)
}

// InsertChatSubagent authorizes as an update of the owning chat, like
// InsertChatDebugRun.
func (f *forkQuerier) InsertChatSubagent(ctx context.Context, arg forkdb.InsertChatSubagentParams) (forkdb.ChatSubagent, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.ChatSubagent{}, err
	}
	return f.db.InsertChatSubagent(ctx, arg)
}

func (f *forkQuerier) InsertChatWakeup(ctx context.Context, arg forkdb.InsertChatWakeupParams) (forkdb.ChatWakeup, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.ChatWakeup{}, err
	}
	return f.db.InsertChatWakeup(ctx, arg)
}

func (f *forkQuerier) InsertChatWakeupRun(ctx context.Context, arg forkdb.InsertChatWakeupRunParams) (forkdb.ChatWakeupRun, error) {
	if err := f.authorizeChatWakeupID(ctx, policy.ActionUpdate, arg.WakeupID); err != nil {
		return forkdb.ChatWakeupRun{}, err
	}
	return f.db.InsertChatWakeupRun(ctx, arg)
}

func (f *forkQuerier) InsertChatWakeupWatch(ctx context.Context, arg forkdb.InsertChatWakeupWatchParams) (forkdb.ChatWakeupWatch, error) {
	if err := f.authorizeChatWakeupID(ctx, policy.ActionUpdate, arg.WakeupID); err != nil {
		return forkdb.ChatWakeupWatch{}, err
	}
	return f.db.InsertChatWakeupWatch(ctx, arg)
}

// InsertWorkflowRun authorizes as an update of the owning chat, like
// InsertChatSubagent.
func (f *forkQuerier) InsertWorkflowRun(ctx context.Context, arg forkdb.InsertWorkflowRunParams) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return err
	}
	return f.db.InsertWorkflowRun(ctx, arg)
}

// InsertWorkflowStep authorizes as an update of the run's chat. A caller
// with site-wide chat permission skips the read of the run, which no longer
// contributes to the decision (fork issue #292).
func (f *forkQuerier) InsertWorkflowStep(ctx context.Context, arg forkdb.InsertWorkflowStepParams) (int64, error) {
	if !f.actsOnAllChats(ctx) {
		run, err := f.db.GetWorkflowRun(ctx, arg.RunID)
		if err != nil {
			return 0, err
		}
		if err := f.authorizeChat(ctx, policy.ActionUpdate, run.ChatID); err != nil {
			return 0, err
		}
	}
	return f.db.InsertWorkflowStep(ctx, arg)
}

func (f *forkQuerier) InsertOrganizationAgentDefinition(ctx context.Context, arg forkdb.InsertOrganizationAgentDefinitionParams) (forkdb.AgentDefinition, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionCreate, rbac.ResourceOrganizationSkill.InOrg(arg.OrganizationID)); err != nil {
		return forkdb.AgentDefinition{}, err
	}
	return f.db.InsertOrganizationAgentDefinition(ctx, arg)
}

func (f *forkQuerier) InsertPlugin(ctx context.Context, arg forkdb.InsertPluginParams) (forkdb.Plugin, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionCreate, rbac.ResourcePlugin.InOrg(arg.OrganizationID)); err != nil {
		return forkdb.Plugin{}, err
	}
	return f.db.InsertPlugin(ctx, arg)
}

func (f *forkQuerier) InsertPluginLinkCode(ctx context.Context, arg forkdb.InsertPluginLinkCodeParams) error {
	if err := f.q.authorizeContext(ctx, policy.ActionCreate, rbac.ResourceSystem); err != nil {
		return err
	}
	return f.db.InsertPluginLinkCode(ctx, arg)
}

func (f *forkQuerier) InsertPluginPack(ctx context.Context, arg forkdb.InsertPluginPackParams) (forkdb.PluginPack, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionCreate, rbac.ResourceOrganizationSkill.InOrg(arg.OrganizationID)); err != nil {
		return forkdb.PluginPack{}, err
	}
	return f.db.InsertPluginPack(ctx, arg)
}

func (f *forkQuerier) InsertPluginPackResources(ctx context.Context, arg forkdb.InsertPluginPackResourcesParams) error {
	if err := f.authorizePluginPackUpdate(ctx, arg.PackID); err != nil {
		return err
	}
	return f.db.InsertPluginPackResources(ctx, arg)
}

// InsertPluginPackProject authorizes as an update of the project, like
// InsertChatPluginPack.
func (f *forkQuerier) InsertPluginPackProject(ctx context.Context, arg forkdb.InsertPluginPackProjectParams) (forkdb.PluginPackProject, error) {
	if err := f.q.authorizeChatProjectConfig(ctx, policy.ActionUpdate, arg.ProjectID); err != nil {
		return forkdb.PluginPackProject{}, err
	}
	return f.db.InsertPluginPackProject(ctx, arg)
}

func (f *forkQuerier) InsertProjectAgentDefinition(ctx context.Context, arg forkdb.InsertProjectAgentDefinitionParams) (forkdb.AgentDefinition, error) {
	if err := f.q.authorizeChatProjectConfig(ctx, policy.ActionUpdate, arg.ProjectID); err != nil {
		return forkdb.AgentDefinition{}, err
	}
	return f.db.InsertProjectAgentDefinition(ctx, arg)
}

func (f *forkQuerier) InsertUserAgentDefinition(ctx context.Context, arg forkdb.InsertUserAgentDefinitionParams) (forkdb.AgentDefinition, error) {
	if err := f.authorizeUserAgentDefinition(ctx, policy.ActionCreate, arg.OrganizationID, arg.UserID); err != nil {
		return forkdb.AgentDefinition{}, err
	}
	return f.db.InsertUserAgentDefinition(ctx, arg)
}

// ListChatFamilyMembers authorizes as a read of the root chat.
func (f *forkQuerier) ListChatFamilyMembers(ctx context.Context, arg forkdb.ListChatFamilyMembersParams) ([]forkdb.ListChatFamilyMembersRow, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.RootID); err != nil {
		return nil, err
	}
	return f.db.ListChatFamilyMembers(ctx, arg)
}

// ChatHistoryResultRowsToOmit authorizes through the owning chat.
func (f *forkQuerier) ChatHistoryResultRowsToOmit(ctx context.Context, arg forkdb.ChatHistoryResultRowsToOmitParams) ([]int64, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.ChatID); err != nil {
		return nil, err
	}
	return f.db.ChatHistoryResultRowsToOmit(ctx, arg)
}

// ListChatHistoryRows authorizes through the chat, like
// GetChatMessagesByChatID.
func (f *forkQuerier) ListChatHistoryRows(ctx context.Context, chatID uuid.UUID) ([]forkdb.ListChatHistoryRowsRow, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, chatID); err != nil {
		return nil, err
	}
	return f.db.ListChatHistoryRows(ctx, chatID)
}

// ListChatNotes authorizes through the owning chat.
func (f *forkQuerier) ListChatNotes(ctx context.Context, chatID uuid.UUID) ([]forkdb.ListChatNotesRow, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, chatID); err != nil {
		return nil, err
	}
	return f.db.ListChatNotes(ctx, chatID)
}

func (f *forkQuerier) ListChatWakeupWatchesByChatID(ctx context.Context, arg forkdb.ListChatWakeupWatchesByChatIDParams) ([]forkdb.ChatWakeupWatch, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.ChatID); err != nil {
		return nil, err
	}
	return f.db.ListChatWakeupWatchesByChatID(ctx, arg)
}

func (f *forkQuerier) ListChatWakeupWatchesByWakeupID(ctx context.Context, wakeupID uuid.UUID) ([]forkdb.ChatWakeupWatch, error) {
	if err := f.authorizeChatWakeupID(ctx, policy.ActionRead, wakeupID); err != nil {
		return nil, err
	}
	return f.db.ListChatWakeupWatchesByWakeupID(ctx, wakeupID)
}

func (f *forkQuerier) ListChatWakeupsByChatID(ctx context.Context, arg forkdb.ListChatWakeupsByChatIDParams) ([]forkdb.ChatWakeup, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.ChatID); err != nil {
		return nil, err
	}
	return f.db.ListChatWakeupsByChatID(ctx, arg)
}

func (f *forkQuerier) ListChildChatIDsWithOpenWakeupWatches(ctx context.Context, parentChatID uuid.UUID) ([]uuid.UUID, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, parentChatID); err != nil {
		return nil, err
	}
	return f.db.ListChildChatIDsWithOpenWakeupWatches(ctx, parentChatID)
}

// ListDueChatWakeups spans chats unless it names a chat, so it then needs
// site-wide chat access, like chatd's.
func (f *forkQuerier) ListDueChatWakeups(ctx context.Context, arg forkdb.ListDueChatWakeupsParams) ([]forkdb.ListDueChatWakeupsRow, error) {
	var err error
	if arg.ChatID.Valid {
		err = f.authorizeChat(ctx, policy.ActionRead, arg.ChatID.UUID)
	} else {
		err = f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChat)
	}
	if err != nil {
		return nil, err
	}
	return f.db.ListDueChatWakeups(ctx, arg)
}

// ListPausedChatWakeupsByReasons spans chats, so it needs site-wide chat
// access, like chatd's.
func (f *forkQuerier) ListPausedChatWakeupsByReasons(ctx context.Context, arg forkdb.ListPausedChatWakeupsByReasonsParams) ([]forkdb.ChatWakeup, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChat); err != nil {
		return nil, err
	}
	return f.db.ListPausedChatWakeupsByReasons(ctx, arg)
}

func (f *forkQuerier) ListOpenChatWakeupWatchesByChatID(ctx context.Context, chatID uuid.UUID) ([]forkdb.ListOpenChatWakeupWatchesByChatIDRow, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, chatID); err != nil {
		return nil, err
	}
	return f.db.ListOpenChatWakeupWatchesByChatID(ctx, chatID)
}

// ListReadyChatWakeupWatches spans chats unless it names a chat or a
// wake-up, so it then needs site-wide chat access, like chatd's.
func (f *forkQuerier) ListReadyChatWakeupWatches(ctx context.Context, arg forkdb.ListReadyChatWakeupWatchesParams) ([]forkdb.ChatWakeupWatch, error) {
	var err error
	switch {
	case arg.ChatID.Valid:
		err = f.authorizeChat(ctx, policy.ActionRead, arg.ChatID.UUID)
	case arg.WakeupID.Valid:
		err = f.authorizeChatWakeupID(ctx, policy.ActionRead, arg.WakeupID.UUID)
	default:
		err = f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChat)
	}
	if err != nil {
		return nil, err
	}
	return f.db.ListReadyChatWakeupWatches(ctx, arg)
}

func (f *forkQuerier) ListOrganizationAgentDefinitionMetadata(ctx context.Context, organizationID uuid.UUID) ([]forkdb.ListOrganizationAgentDefinitionMetadataRow, error) {
	return fetchWithPostFilter(f.q.auth, policy.ActionRead, f.db.ListOrganizationAgentDefinitionMetadata)(ctx, organizationID)
}

// ListPendingChatDescendantQuestionsByRoot authorizes through the family's
// root chat.
func (f *forkQuerier) ListPendingChatDescendantQuestionsByRoot(ctx context.Context, rootChatID uuid.UUID) ([]forkdb.ListPendingChatDescendantQuestionsByRootRow, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, rootChatID); err != nil {
		return nil, err
	}
	return f.db.ListPendingChatDescendantQuestionsByRoot(ctx, rootChatID)
}

func (f *forkQuerier) ListProjectAgentDefinitionMetadata(ctx context.Context, projectID uuid.UUID) ([]forkdb.ListProjectAgentDefinitionMetadataRow, error) {
	if err := f.q.authorizeChatProjectConfig(ctx, policy.ActionRead, projectID); err != nil {
		return nil, err
	}
	return f.db.ListProjectAgentDefinitionMetadata(ctx, projectID)
}

func (f *forkQuerier) ListUserAgentDefinitionMetadata(ctx context.Context, arg forkdb.ListUserAgentDefinitionMetadataParams) ([]forkdb.ListUserAgentDefinitionMetadataRow, error) {
	if err := f.authorizeUserAgentDefinition(ctx, policy.ActionRead, arg.OrganizationID, arg.UserID); err != nil {
		return nil, err
	}
	return f.db.ListUserAgentDefinitionMetadata(ctx, arg)
}

func (f *forkQuerier) MarkChatWakeupWatchDelivered(ctx context.Context, arg forkdb.MarkChatWakeupWatchDeliveredParams) (forkdb.ChatWakeupWatch, error) {
	if err := f.authorizeChatWakeupID(ctx, policy.ActionUpdate, arg.WakeupID); err != nil {
		return forkdb.ChatWakeupWatch{}, err
	}
	return f.db.MarkChatWakeupWatchDelivered(ctx, arg)
}

func (f *forkQuerier) MarkChatWakeupWatchFailed(ctx context.Context, arg forkdb.MarkChatWakeupWatchFailedParams) error {
	if err := f.authorizeChatWakeupID(ctx, policy.ActionUpdate, arg.WakeupID); err != nil {
		return err
	}
	return f.db.MarkChatWakeupWatchFailed(ctx, arg)
}

// ClaimDuePullRequestWatches spans chats, so it needs site-wide chat access,
// like chatd's.
func (f *forkQuerier) ClaimDuePullRequestWatches(ctx context.Context, arg forkdb.ClaimDuePullRequestWatchesParams) ([]forkdb.ClaimDuePullRequestWatchesRow, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceChat); err != nil {
		return nil, err
	}
	return f.db.ClaimDuePullRequestWatches(ctx, arg)
}

// ClaimChatProcessWatchRechecks spans chats, so it needs site-wide chat
// access, like chatd's.
func (f *forkQuerier) ClaimChatProcessWatchRechecks(ctx context.Context, arg forkdb.ClaimChatProcessWatchRechecksParams) ([]forkdb.ChatWakeupWatch, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceChat); err != nil {
		return nil, err
	}
	return f.db.ClaimChatProcessWatchRechecks(ctx, arg)
}

// FireChatProcessWatches spans the wake-ups of chats on one agent, so it
// needs site-wide chat access, like chatd's.
func (f *forkQuerier) FireChatProcessWatches(ctx context.Context, arg forkdb.FireChatProcessWatchesParams) ([]uuid.UUID, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceChat); err != nil {
		return nil, err
	}
	return f.db.FireChatProcessWatches(ctx, arg)
}

// ChatProcessWatchTakesLines spans the wake-ups of a chat on one agent, so
// it needs site-wide chat access, like chatd's.
func (f *forkQuerier) ChatProcessWatchTakesLines(ctx context.Context, arg forkdb.ChatProcessWatchTakesLinesParams) (bool, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChat); err != nil {
		return false, err
	}
	return f.db.ChatProcessWatchTakesLines(ctx, arg)
}

// MarkChatProcessWatchesReported spans the wake-ups of chats on one agent,
// so it needs site-wide chat access, like chatd's.
func (f *forkQuerier) MarkChatProcessWatchesReported(ctx context.Context, arg forkdb.MarkChatProcessWatchesReportedParams) (int64, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceChat); err != nil {
		return 0, err
	}
	return f.db.MarkChatProcessWatchesReported(ctx, arg)
}

// MarkLostChatProcessWatches spans chats, so it needs site-wide chat access,
// like chatd's.
func (f *forkQuerier) MarkLostChatProcessWatches(ctx context.Context, arg forkdb.MarkLostChatProcessWatchesParams) ([]uuid.UUID, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceChat); err != nil {
		return nil, err
	}
	return f.db.MarkLostChatProcessWatches(ctx, arg)
}

func (f *forkQuerier) RecordPullRequestWatchPoll(ctx context.Context, arg forkdb.RecordPullRequestWatchPollParams) (int64, error) {
	if err := f.authorizeChatWakeupID(ctx, policy.ActionUpdate, arg.WakeupID); err != nil {
		return 0, err
	}
	return f.db.RecordPullRequestWatchPoll(ctx, arg)
}

// MarkStaleWorkflowRunsInterrupted runs at chatd startup and on every
// heartbeat tick, as the system.
func (f *forkQuerier) MarkStaleWorkflowRunsInterrupted(ctx context.Context, arg forkdb.MarkStaleWorkflowRunsInterruptedParams) (int64, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceSystem); err != nil {
		return 0, err
	}
	return f.db.MarkStaleWorkflowRunsInterrupted(ctx, arg)
}

// HeartbeatWorkflowRuns spans the runs of many chats, as the system, like
// MarkStaleWorkflowRunsInterrupted.
func (f *forkQuerier) HeartbeatWorkflowRuns(ctx context.Context, arg forkdb.HeartbeatWorkflowRunsParams) ([]uuid.UUID, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceSystem); err != nil {
		return nil, err
	}
	return f.db.HeartbeatWorkflowRuns(ctx, arg)
}

// ReleaseWorkflowRuns runs once when chatd closes, as the system, like
// MarkStaleWorkflowRunsInterrupted.
func (f *forkQuerier) ReleaseWorkflowRuns(ctx context.Context, arg forkdb.ReleaseWorkflowRunsParams) (int64, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceSystem); err != nil {
		return 0, err
	}
	return f.db.ReleaseWorkflowRuns(ctx, arg)
}

// ClaimWorkflowRun authorizes as an update of the run's chat, like
// UpdateWorkflowRunStatus.
func (f *forkQuerier) ClaimWorkflowRun(ctx context.Context, arg forkdb.ClaimWorkflowRunParams) (forkdb.WorkflowRun, error) {
	if !f.actsOnAllChats(ctx) {
		run, err := f.db.GetWorkflowRun(ctx, arg.ID)
		if err != nil {
			return forkdb.WorkflowRun{}, err
		}
		if err := f.authorizeChat(ctx, policy.ActionUpdate, run.ChatID); err != nil {
			return forkdb.WorkflowRun{}, err
		}
	}
	return f.db.ClaimWorkflowRun(ctx, arg)
}

// LockChatForNoKeyUpdate authorizes as an update of the chat, like
// InsertChatSubagent.
func (f *forkQuerier) LockChatForNoKeyUpdate(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, id); err != nil {
		return uuid.Nil, err
	}
	return f.db.LockChatForNoKeyUpdate(ctx, id)
}

func (f *forkQuerier) LockActiveChatWakeup(ctx context.Context, id uuid.UUID) (forkdb.ChatWakeup, error) {
	if err := f.authorizeChatWakeupID(ctx, policy.ActionUpdate, id); err != nil {
		return forkdb.ChatWakeup{}, err
	}
	return f.db.LockActiveChatWakeup(ctx, id)
}

func (f *forkQuerier) ReleasePluginLeases(ctx context.Context, runnerID uuid.UUID) error {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceSystem); err != nil {
		return err
	}
	return f.db.ReleasePluginLeases(ctx, runnerID)
}

func (f *forkQuerier) RenewPluginLeases(ctx context.Context, arg forkdb.RenewPluginLeasesParams) ([]forkdb.RenewPluginLeasesRow, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceSystem); err != nil {
		return nil, err
	}
	return f.db.RenewPluginLeases(ctx, arg)
}

// RetireChatDescendantQuestion authorizes as an update of the owning chat.
func (f *forkQuerier) RetireChatDescendantQuestion(ctx context.Context, arg forkdb.RetireChatDescendantQuestionParams) (int64, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return 0, err
	}
	return f.db.RetireChatDescendantQuestion(ctx, arg)
}

func (f *forkQuerier) SetPluginUserLinkActiveChat(ctx context.Context, arg forkdb.SetPluginUserLinkActiveChatParams) error {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceSystem); err != nil {
		return err
	}
	return f.db.SetPluginUserLinkActiveChat(ctx, arg)
}

func (f *forkQuerier) SumChatCostMicrosSince(ctx context.Context, arg forkdb.SumChatCostMicrosSinceParams) (int64, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.ChatID); err != nil {
		return 0, err
	}
	return f.db.SumChatCostMicrosSince(ctx, arg)
}

// SumChatWakeupRunCountsSince spans the chats of an organization, so it needs
// site-wide chat access, like chatd's.
func (f *forkQuerier) SumChatWakeupRunCountsSince(ctx context.Context, arg forkdb.SumChatWakeupRunCountsSinceParams) (forkdb.SumChatWakeupRunCountsSinceRow, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChat); err != nil {
		return forkdb.SumChatWakeupRunCountsSinceRow{}, err
	}
	return f.db.SumChatWakeupRunCountsSince(ctx, arg)
}

// SumOrganizationWakeupChatCostMicrosSince spans chats, so it needs site-wide chat access, like chatd's.
func (f *forkQuerier) SumOrganizationWakeupChatCostMicrosSince(ctx context.Context, arg forkdb.SumOrganizationWakeupChatCostMicrosSinceParams) (int64, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChat); err != nil {
		return 0, err
	}
	return f.db.SumOrganizationWakeupChatCostMicrosSince(ctx, arg)
}

// UpdateChatSubagentWorkspaceID authorizes as an update of the owning chat,
// like InsertChatSubagent.
func (f *forkQuerier) UpdateChatSubagentWorkspaceID(ctx context.Context, arg forkdb.UpdateChatSubagentWorkspaceIDParams) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return err
	}
	return f.db.UpdateChatSubagentWorkspaceID(ctx, arg)
}

func (f *forkQuerier) UpdateChatWakeupRun(ctx context.Context, arg forkdb.UpdateChatWakeupRunParams) (forkdb.ChatWakeup, error) {
	if err := f.authorizeChatWakeupID(ctx, policy.ActionUpdate, arg.ID); err != nil {
		return forkdb.ChatWakeup{}, err
	}
	return f.db.UpdateChatWakeupRun(ctx, arg)
}

func (f *forkQuerier) UpdateChatWakeupStatus(ctx context.Context, arg forkdb.UpdateChatWakeupStatusParams) (forkdb.ChatWakeup, error) {
	if err := f.authorizeChatWakeupID(ctx, policy.ActionUpdate, arg.ID); err != nil {
		return forkdb.ChatWakeup{}, err
	}
	return f.db.UpdateChatWakeupStatus(ctx, arg)
}

func (f *forkQuerier) UpdateOrganizationAgentDefinitionACLByName(ctx context.Context, arg forkdb.UpdateOrganizationAgentDefinitionACLByNameParams) (forkdb.AgentDefinition, error) {
	fetch := func(ctx context.Context, arg forkdb.UpdateOrganizationAgentDefinitionACLByNameParams) (forkdb.AgentDefinition, error) {
		return f.db.GetOrganizationAgentDefinitionByName(ctx, forkdb.GetOrganizationAgentDefinitionByNameParams{
			OrganizationID: arg.OrganizationID,
			Name:           arg.Name,
		})
	}
	return fetchAndQuery(f.q.log, f.q.auth, policy.ActionShare, fetch, f.db.UpdateOrganizationAgentDefinitionACLByName)(ctx, arg)
}

func (f *forkQuerier) UpdateOrganizationAgentDefinitionByName(ctx context.Context, arg forkdb.UpdateOrganizationAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	fetch := func(ctx context.Context, arg forkdb.UpdateOrganizationAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
		return f.db.GetOrganizationAgentDefinitionByName(ctx, forkdb.GetOrganizationAgentDefinitionByNameParams{
			OrganizationID: arg.OrganizationID,
			Name:           arg.Name,
		})
	}
	return updateWithReturn(f.q.log, f.q.auth, fetch, f.db.UpdateOrganizationAgentDefinitionByName)(ctx, arg)
}

func (f *forkQuerier) UpdatePluginChatBindingDelivered(ctx context.Context, arg forkdb.UpdatePluginChatBindingDeliveredParams) error {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceSystem); err != nil {
		return err
	}
	return f.db.UpdatePluginChatBindingDelivered(ctx, arg)
}

func (f *forkQuerier) UpdatePluginChatBindingFailed(ctx context.Context, arg forkdb.UpdatePluginChatBindingFailedParams) error {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceSystem); err != nil {
		return err
	}
	return f.db.UpdatePluginChatBindingFailed(ctx, arg)
}

func (f *forkQuerier) UpdatePluginConfig(ctx context.Context, arg forkdb.UpdatePluginConfigParams) (forkdb.Plugin, error) {
	fetch := func(ctx context.Context, arg forkdb.UpdatePluginConfigParams) (forkdb.Plugin, error) {
		return f.db.GetPluginByID(ctx, arg.ID)
	}
	return updateWithReturn(f.q.log, f.q.auth, fetch, f.db.UpdatePluginConfig)(ctx, arg)
}

func (f *forkQuerier) UpdatePluginEnabled(ctx context.Context, arg forkdb.UpdatePluginEnabledParams) (forkdb.Plugin, error) {
	fetch := func(ctx context.Context, arg forkdb.UpdatePluginEnabledParams) (forkdb.Plugin, error) {
		return f.db.GetPluginByID(ctx, arg.ID)
	}
	return updateWithReturn(f.q.log, f.q.auth, fetch, f.db.UpdatePluginEnabled)(ctx, arg)
}

func (f *forkQuerier) UpdatePluginLastError(ctx context.Context, arg forkdb.UpdatePluginLastErrorParams) error {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceSystem); err != nil {
		return err
	}
	return f.db.UpdatePluginLastError(ctx, arg)
}

func (f *forkQuerier) UpdatePluginPackCommit(ctx context.Context, arg forkdb.UpdatePluginPackCommitParams) (forkdb.PluginPack, error) {
	fetch := func(ctx context.Context, arg forkdb.UpdatePluginPackCommitParams) (forkdb.PluginPack, error) {
		return f.db.GetPluginPackByID(ctx, arg.ID)
	}
	return updateWithReturn(f.q.log, f.q.auth, fetch, f.db.UpdatePluginPackCommit)(ctx, arg)
}

func (f *forkQuerier) UpdateProjectAgentDefinitionByName(ctx context.Context, arg forkdb.UpdateProjectAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	if err := f.q.authorizeChatProjectConfig(ctx, policy.ActionUpdate, arg.ProjectID); err != nil {
		return forkdb.AgentDefinition{}, err
	}
	return f.db.UpdateProjectAgentDefinitionByName(ctx, arg)
}

func (f *forkQuerier) UpdateUserAgentDefinitionByName(ctx context.Context, arg forkdb.UpdateUserAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	if err := f.authorizeUserAgentDefinition(ctx, policy.ActionUpdate, arg.OrganizationID, arg.UserID); err != nil {
		return forkdb.AgentDefinition{}, err
	}
	return f.db.UpdateUserAgentDefinitionByName(ctx, arg)
}

// UpdateWorkflowRunPhases authorizes as an update of the run's chat, like
// UpdateWorkflowRunStatus.
func (f *forkQuerier) UpdateWorkflowRunPhases(ctx context.Context, arg forkdb.UpdateWorkflowRunPhasesParams) error {
	if !f.actsOnAllChats(ctx) {
		run, err := f.db.GetWorkflowRun(ctx, arg.ID)
		if err != nil {
			return err
		}
		if err := f.authorizeChat(ctx, policy.ActionUpdate, run.ChatID); err != nil {
			return err
		}
	}
	return f.db.UpdateWorkflowRunPhases(ctx, arg)
}

// UpdateWorkflowRunStatus authorizes as an update of the run's chat. A caller
// with site-wide chat permission skips the read, which no longer contributes
// to the decision (fork issue #292).
func (f *forkQuerier) UpdateWorkflowRunStatus(ctx context.Context, arg forkdb.UpdateWorkflowRunStatusParams) (int64, error) {
	if !f.actsOnAllChats(ctx) {
		run, err := f.db.GetWorkflowRun(ctx, arg.ID)
		if err != nil {
			return 0, err
		}
		if err := f.authorizeChat(ctx, policy.ActionUpdate, run.ChatID); err != nil {
			return 0, err
		}
	}
	return f.db.UpdateWorkflowRunStatus(ctx, arg)
}

// MarkWorkflowStepReused authorizes as an update of the step run's chat, like
// UpdateWorkflowStep.
func (f *forkQuerier) MarkWorkflowStepReused(ctx context.Context, id uuid.UUID) error {
	step, err := f.db.GetWorkflowStep(ctx, id)
	if err != nil {
		return err
	}
	if !f.actsOnAllChats(ctx) {
		run, err := f.db.GetWorkflowRun(ctx, step.RunID)
		if err != nil {
			return err
		}
		if err := f.authorizeChat(ctx, policy.ActionUpdate, run.ChatID); err != nil {
			return err
		}
	}
	return f.db.MarkWorkflowStepReused(ctx, id)
}

// MarkWorkflowStepsReusedByRun authorizes as an update of the run's chat, like
// UpdateWorkflowRunStatus.
func (f *forkQuerier) MarkWorkflowStepsReusedByRun(ctx context.Context, runID uuid.UUID) error {
	if !f.actsOnAllChats(ctx) {
		run, err := f.db.GetWorkflowRun(ctx, runID)
		if err != nil {
			return err
		}
		if err := f.authorizeChat(ctx, policy.ActionUpdate, run.ChatID); err != nil {
			return err
		}
	}
	return f.db.MarkWorkflowStepsReusedByRun(ctx, runID)
}

// SetWorkflowRunLogs authorizes as an update of the run's chat, like
// UpdateWorkflowRunStatus.
func (f *forkQuerier) SetWorkflowRunLogs(ctx context.Context, arg forkdb.SetWorkflowRunLogsParams) error {
	if !f.actsOnAllChats(ctx) {
		run, err := f.db.GetWorkflowRun(ctx, arg.ID)
		if err != nil {
			return err
		}
		if err := f.authorizeChat(ctx, policy.ActionUpdate, run.ChatID); err != nil {
			return err
		}
	}
	return f.db.SetWorkflowRunLogs(ctx, arg)
}

// UpdateWorkflowStep authorizes as an update of the step run's chat. A caller
// with site-wide chat permission skips the authorization reads, which no
// longer contribute to the decision (fork issue #292). GetWorkflowStep still
// runs even on the fast path: a step deleted between the caller's read and
// this write answers sql.ErrNoRows, while 0 rows means the row kept its
// report.
func (f *forkQuerier) UpdateWorkflowStep(ctx context.Context, arg forkdb.UpdateWorkflowStepParams) (int64, error) {
	step, err := f.db.GetWorkflowStep(ctx, arg.ID)
	if err != nil {
		return 0, err
	}
	if !f.actsOnAllChats(ctx) {
		run, err := f.db.GetWorkflowRun(ctx, step.RunID)
		if err != nil {
			return 0, err
		}
		if err := f.authorizeChat(ctx, policy.ActionUpdate, run.ChatID); err != nil {
			return 0, err
		}
	}
	return f.db.UpdateWorkflowStep(ctx, arg)
}

// GetWorkflowRunsByChat authorizes through the owning chat.
func (f *forkQuerier) GetWorkflowRunsByChat(ctx context.Context, arg forkdb.GetWorkflowRunsByChatParams) ([]forkdb.GetWorkflowRunsByChatRow, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.ChatID); err != nil {
		return nil, err
	}
	return f.db.GetWorkflowRunsByChat(ctx, arg)
}

// GetWorkflowRunStepCountsByChat authorizes through the owning chat.
func (f *forkQuerier) GetWorkflowRunStepCountsByChat(ctx context.Context, chatID uuid.UUID) ([]forkdb.GetWorkflowRunStepCountsByChatRow, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, chatID); err != nil {
		return nil, err
	}
	return f.db.GetWorkflowRunStepCountsByChat(ctx, chatID)
}

// FailOpenWorkflowStepsOfRun authorizes as an update of the run's chat: the
// API stop of a run fails its open steps, like the engine's own stop does. A
// caller with site-wide chat permission skips the read, which no longer
// contributes to the decision (fork issue #292).
func (f *forkQuerier) FailOpenWorkflowStepsOfRun(ctx context.Context, arg forkdb.FailOpenWorkflowStepsOfRunParams) (int64, error) {
	if !f.actsOnAllChats(ctx) {
		run, err := f.db.GetWorkflowRun(ctx, arg.RunID)
		if err != nil {
			return 0, err
		}
		if err := f.authorizeChat(ctx, policy.ActionUpdate, run.ChatID); err != nil {
			return 0, err
		}
	}
	return f.db.FailOpenWorkflowStepsOfRun(ctx, arg)
}

// UpsertChatDescendantQuestion authorizes as an update of the owning chat.
func (f *forkQuerier) UpsertChatDescendantQuestion(ctx context.Context, arg forkdb.UpsertChatDescendantQuestionParams) (forkdb.ChatDescendantQuestion, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.ChatDescendantQuestion{}, err
	}
	return f.db.UpsertChatDescendantQuestion(ctx, arg)
}

func (f *forkQuerier) UpsertChatOrganizationTokenBudget(ctx context.Context, arg forkdb.UpsertChatOrganizationTokenBudgetParams) (forkdb.ChatOrganizationTokenBudget, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceChatModelConfig.InOrg(arg.OrganizationID)); err != nil {
		return forkdb.ChatOrganizationTokenBudget{}, err
	}
	return f.db.UpsertChatOrganizationTokenBudget(ctx, arg)
}

func (f *forkQuerier) UpsertChatOrganizationRunawaySettings(ctx context.Context, arg forkdb.UpsertChatOrganizationRunawaySettingsParams) (forkdb.ChatOrganizationRunawaySetting, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceChatModelConfig.InOrg(arg.OrganizationID)); err != nil {
		return forkdb.ChatOrganizationRunawaySetting{}, err
	}
	return f.db.UpsertChatOrganizationRunawaySettings(ctx, arg)
}

func (f *forkQuerier) UpsertChatOrganizationSubagentLimits(ctx context.Context, arg forkdb.UpsertChatOrganizationSubagentLimitsParams) (forkdb.ChatOrganizationSubagentLimit, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceChatModelConfig.InOrg(arg.OrganizationID)); err != nil {
		return forkdb.ChatOrganizationSubagentLimit{}, err
	}
	return f.db.UpsertChatOrganizationSubagentLimits(ctx, arg)
}

func (f *forkQuerier) UpsertChatOrganizationWakeupCaps(ctx context.Context, arg forkdb.UpsertChatOrganizationWakeupCapsParams) (forkdb.ChatOrganizationWakeupCap, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceChatModelConfig.InOrg(arg.OrganizationID)); err != nil {
		return forkdb.ChatOrganizationWakeupCap{}, err
	}
	return f.db.UpsertChatOrganizationWakeupCaps(ctx, arg)
}

// UpsertChatTodos authorizes as an update of the owning chat, like
// InsertChatSubagent.
func (f *forkQuerier) UpsertChatTodos(ctx context.Context, arg forkdb.UpsertChatTodosParams) (forkdb.ChatTodo, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.ChatTodo{}, err
	}
	return f.db.UpsertChatTodos(ctx, arg)
}

// SearchChatHistory authorizes through the chat, like
// GetChatMessagesByChatID.
func (f *forkQuerier) SearchChatHistory(ctx context.Context, arg forkdb.SearchChatHistoryParams) ([]forkdb.SearchChatHistoryRow, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.ChatID); err != nil {
		return nil, err
	}
	return f.db.SearchChatHistory(ctx, arg)
}

// WriteChatNote authorizes as an update of the owning chat, like
// UpsertChatTodos.
func (f *forkQuerier) WriteChatNote(ctx context.Context, arg forkdb.WriteChatNoteParams) (forkdb.WriteChatNoteRow, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return forkdb.WriteChatNoteRow{}, err
	}
	return f.db.WriteChatNote(ctx, arg)
}

func (f *forkQuerier) UpsertPluginPackSources(ctx context.Context, arg forkdb.UpsertPluginPackSourcesParams) (forkdb.PluginPackSource, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceOrganizationSkill.InOrg(arg.OrganizationID)); err != nil {
		return forkdb.PluginPackSource{}, err
	}
	return f.db.UpsertPluginPackSources(ctx, arg)
}

func (f *forkQuerier) UpsertPluginUserLink(ctx context.Context, arg forkdb.UpsertPluginUserLinkParams) (forkdb.PluginUserLink, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceSystem); err != nil {
		return forkdb.PluginUserLink{}, err
	}
	return f.db.UpsertPluginUserLink(ctx, arg)
}

// actsOnAllChats reports whether the caller is a subject type that holds
// site-wide chat permission by role, like chatd does. Only the chatd and
// system-restricted subject types qualify. Checking the subject type
// directly, like authorizeProvisionerJob does, avoids a quiet rego probe
// that would record an authorization-denial metric for every non-site-wide
// caller (fork issue #292). Both subjects carry site-level chat grants for
// every action, role grants vote on the object type alone and ACLs only
// ever add grants, so the object-level check they fall back from can never
// change their outcome.
func (*forkQuerier) actsOnAllChats(ctx context.Context) bool {
	act, ok := ActorFromContext(ctx)
	if !ok {
		return false
	}
	switch act.Type {
	case rbac.SubjectTypeChatd, rbac.SubjectTypeSystemRestricted:
		return true
	default:
		return false
	}
}

// authorizeChat authorizes action on the chat that owns a fork row, like
// UpsertChatTodos. A caller with site-wide chat permission skips the read,
// which no longer contributes to the decision (fork issue #292).
func (f *forkQuerier) authorizeChat(ctx context.Context, action policy.Action, chatID uuid.UUID) error {
	if f.actsOnAllChats(ctx) {
		return nil
	}
	chat, err := f.q.db.GetChatByID(ctx, chatID)
	if err != nil {
		return err
	}
	return f.q.authorizeContext(ctx, action, chat)
}

// authorizeChatWakeupID authorizes action on the chat that owns wake-up id
// for callers that discard the wake-up row. A caller with site-wide chat
// permission issues no read at all (fork issue #292).
func (f *forkQuerier) authorizeChatWakeupID(ctx context.Context, action policy.Action, id uuid.UUID) error {
	if f.actsOnAllChats(ctx) {
		return nil
	}
	wakeup, err := f.db.GetChatWakeupByID(ctx, id)
	if err != nil {
		return err
	}
	return f.authorizeChat(ctx, action, wakeup.ChatID)
}

// authorizeChatWakeup authorizes action on the chat that owns wake-up id and
// returns the wake-up. A caller with site-wide chat permission skips the chat
// read, which no longer contributes to the decision (fork issue #292).
func (f *forkQuerier) authorizeChatWakeup(ctx context.Context, action policy.Action, id uuid.UUID) (forkdb.ChatWakeup, error) {
	wakeup, err := f.db.GetChatWakeupByID(ctx, id)
	if err != nil {
		return forkdb.ChatWakeup{}, err
	}
	if !f.actsOnAllChats(ctx) {
		if err := f.authorizeChat(ctx, action, wakeup.ChatID); err != nil {
			return forkdb.ChatWakeup{}, err
		}
	}
	return wakeup, nil
}

// authorizePluginPackUpdate authorizes changing the resources of pack id.
func (f *forkQuerier) authorizePluginPackUpdate(ctx context.Context, id uuid.UUID) error {
	pack, err := f.db.GetPluginPackByID(ctx, id)
	if err != nil {
		return err
	}
	return f.q.authorizeContext(ctx, policy.ActionUpdate, pack)
}

// authorizeUserAgentDefinition authorizes action on the user-tier agent
// definitions of userID in organizationID. Their RBAC object is a personal
// skill without an organization, so the organization check denies users who
// are not members of organizationID.
func (f *forkQuerier) authorizeUserAgentDefinition(ctx context.Context, action policy.Action, organizationID, userID uuid.UUID) error {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceOrganization.WithID(organizationID).InOrg(organizationID)); err != nil {
		return err
	}
	return f.q.authorizeContext(ctx, action, rbac.ResourceUserSkill.WithOwner(userID.String()))
}

// The saved workflow queries authorize like the agent definition queries of
// the same tier: a user-tier row is a personal skill of its owner in one
// organization, and an organization-tier row is an organization skill with
// its ACLs.

func (f *forkQuerier) InsertUserSavedWorkflow(ctx context.Context, arg forkdb.InsertUserSavedWorkflowParams) (forkdb.SavedWorkflow, error) {
	if err := f.authorizeUserAgentDefinition(ctx, policy.ActionCreate, arg.OrganizationID, arg.UserID); err != nil {
		return forkdb.SavedWorkflow{}, err
	}
	return f.db.InsertUserSavedWorkflow(ctx, arg)
}

func (f *forkQuerier) GetUserSavedWorkflowByName(ctx context.Context, arg forkdb.GetUserSavedWorkflowByNameParams) (forkdb.SavedWorkflow, error) {
	if err := f.authorizeUserAgentDefinition(ctx, policy.ActionRead, arg.OrganizationID, arg.UserID); err != nil {
		return forkdb.SavedWorkflow{}, err
	}
	return f.db.GetUserSavedWorkflowByName(ctx, arg)
}

func (f *forkQuerier) ListUserSavedWorkflowMetadata(ctx context.Context, arg forkdb.ListUserSavedWorkflowMetadataParams) ([]forkdb.ListUserSavedWorkflowMetadataRow, error) {
	if err := f.authorizeUserAgentDefinition(ctx, policy.ActionRead, arg.OrganizationID, arg.UserID); err != nil {
		return nil, err
	}
	return f.db.ListUserSavedWorkflowMetadata(ctx, arg)
}

func (f *forkQuerier) UpdateUserSavedWorkflowByName(ctx context.Context, arg forkdb.UpdateUserSavedWorkflowByNameParams) (forkdb.SavedWorkflow, error) {
	if err := f.authorizeUserAgentDefinition(ctx, policy.ActionUpdate, arg.OrganizationID, arg.UserID); err != nil {
		return forkdb.SavedWorkflow{}, err
	}
	return f.db.UpdateUserSavedWorkflowByName(ctx, arg)
}

func (f *forkQuerier) DeleteUserSavedWorkflowByName(ctx context.Context, arg forkdb.DeleteUserSavedWorkflowByNameParams) (forkdb.SavedWorkflow, error) {
	if err := f.authorizeUserAgentDefinition(ctx, policy.ActionDelete, arg.OrganizationID, arg.UserID); err != nil {
		return forkdb.SavedWorkflow{}, err
	}
	return f.db.DeleteUserSavedWorkflowByName(ctx, arg)
}

// ShareUserSavedWorkflowByName moves a personal row to the organization tier.
// The move removes the personal row and copies its content, so it needs
// delete and read of that row. It needs no organization create: the new row
// grants every member only read, and its owner only what the owner already
// had on the personal row.
func (f *forkQuerier) ShareUserSavedWorkflowByName(ctx context.Context, arg forkdb.ShareUserSavedWorkflowByNameParams) (forkdb.SavedWorkflow, error) {
	if err := f.authorizeUserAgentDefinition(ctx, policy.ActionDelete, arg.OrganizationID, arg.UserID); err != nil {
		return forkdb.SavedWorkflow{}, err
	}
	if err := f.authorizeUserAgentDefinition(ctx, policy.ActionRead, arg.OrganizationID, arg.UserID); err != nil {
		return forkdb.SavedWorkflow{}, err
	}
	return f.db.ShareUserSavedWorkflowByName(ctx, arg)
}

func (f *forkQuerier) InsertOrganizationSavedWorkflow(ctx context.Context, arg forkdb.InsertOrganizationSavedWorkflowParams) (forkdb.SavedWorkflow, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionCreate, rbac.ResourceOrganizationSkill.InOrg(arg.OrganizationID)); err != nil {
		return forkdb.SavedWorkflow{}, err
	}
	return f.db.InsertOrganizationSavedWorkflow(ctx, arg)
}

func (f *forkQuerier) GetOrganizationSavedWorkflowByName(ctx context.Context, arg forkdb.GetOrganizationSavedWorkflowByNameParams) (forkdb.SavedWorkflow, error) {
	return fetch(f.q.log, f.q.auth, f.db.GetOrganizationSavedWorkflowByName)(ctx, arg)
}

func (f *forkQuerier) GetOrganizationSavedWorkflowByNameForUpdate(ctx context.Context, arg forkdb.GetOrganizationSavedWorkflowByNameForUpdateParams) (forkdb.SavedWorkflow, error) {
	return fetch(f.q.log, f.q.auth, f.db.GetOrganizationSavedWorkflowByNameForUpdate)(ctx, arg)
}

func (f *forkQuerier) ListOrganizationSavedWorkflowMetadata(ctx context.Context, organizationID uuid.UUID) ([]forkdb.ListOrganizationSavedWorkflowMetadataRow, error) {
	return fetchWithPostFilter(f.q.auth, policy.ActionRead, f.db.ListOrganizationSavedWorkflowMetadata)(ctx, organizationID)
}

func (f *forkQuerier) UpdateOrganizationSavedWorkflowByName(ctx context.Context, arg forkdb.UpdateOrganizationSavedWorkflowByNameParams) (forkdb.SavedWorkflow, error) {
	fetch := func(ctx context.Context, arg forkdb.UpdateOrganizationSavedWorkflowByNameParams) (forkdb.SavedWorkflow, error) {
		return f.db.GetOrganizationSavedWorkflowByName(ctx, forkdb.GetOrganizationSavedWorkflowByNameParams{
			OrganizationID: arg.OrganizationID,
			Name:           arg.Name,
		})
	}
	return updateWithReturn(f.q.log, f.q.auth, fetch, f.db.UpdateOrganizationSavedWorkflowByName)(ctx, arg)
}

func (f *forkQuerier) UpdateOrganizationSavedWorkflowACLByName(ctx context.Context, arg forkdb.UpdateOrganizationSavedWorkflowACLByNameParams) (forkdb.SavedWorkflow, error) {
	fetch := func(ctx context.Context, arg forkdb.UpdateOrganizationSavedWorkflowACLByNameParams) (forkdb.SavedWorkflow, error) {
		return f.db.GetOrganizationSavedWorkflowByName(ctx, forkdb.GetOrganizationSavedWorkflowByNameParams{
			OrganizationID: arg.OrganizationID,
			Name:           arg.Name,
		})
	}
	return fetchAndQuery(f.q.log, f.q.auth, policy.ActionShare, fetch, f.db.UpdateOrganizationSavedWorkflowACLByName)(ctx, arg)
}

func (f *forkQuerier) DeleteOrganizationSavedWorkflowByName(ctx context.Context, arg forkdb.DeleteOrganizationSavedWorkflowByNameParams) (forkdb.SavedWorkflow, error) {
	fetch := func(ctx context.Context, arg forkdb.DeleteOrganizationSavedWorkflowByNameParams) (forkdb.SavedWorkflow, error) {
		return f.db.GetOrganizationSavedWorkflowByName(ctx, forkdb.GetOrganizationSavedWorkflowByNameParams{
			OrganizationID: arg.OrganizationID,
			Name:           arg.Name,
		})
	}
	return fetchAndQuery(f.q.log, f.q.auth, policy.ActionDelete, fetch, f.db.DeleteOrganizationSavedWorkflowByName)(ctx, arg)
}

// The APNs device queries authorize like upstream's web push subscriptions:
// a user manages their own devices, and the notifier, which sends the
// pushes, reads and prunes every user's.

func (f *forkQuerier) UpsertChatAPNsDevice(ctx context.Context, arg forkdb.UpsertChatAPNsDeviceParams) error {
	if err := f.q.authorizeContext(ctx, policy.ActionCreate, rbac.ResourceWebpushSubscription.WithOwner(arg.UserID.String())); err != nil {
		return err
	}
	return f.db.UpsertChatAPNsDevice(ctx, arg)
}

func (f *forkQuerier) GetChatAPNsDevice(ctx context.Context, arg forkdb.GetChatAPNsDeviceParams) (forkdb.ChatApnsDevice, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceWebpushSubscription.WithOwner(arg.UserID.String())); err != nil {
		return forkdb.ChatApnsDevice{}, err
	}
	return f.db.GetChatAPNsDevice(ctx, arg)
}

func (f *forkQuerier) GetChatAPNsDevicesByUserID(ctx context.Context, userID uuid.UUID) ([]forkdb.ChatApnsDevice, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceWebpushSubscription.WithOwner(userID.String())); err != nil {
		return nil, err
	}
	return f.db.GetChatAPNsDevicesByUserID(ctx, userID)
}

func (f *forkQuerier) DeleteChatAPNsDevice(ctx context.Context, arg forkdb.DeleteChatAPNsDeviceParams) error {
	if err := f.q.authorizeContext(ctx, policy.ActionDelete, rbac.ResourceWebpushSubscription.WithOwner(arg.UserID.String())); err != nil {
		return err
	}
	return f.db.DeleteChatAPNsDevice(ctx, arg)
}

// DeleteChatAPNsDeviceByToken names no owner, so it needs site-wide delete,
// which only the notifier has.
func (f *forkQuerier) DeleteChatAPNsDeviceByToken(ctx context.Context, arg forkdb.DeleteChatAPNsDeviceByTokenParams) error {
	if err := f.q.authorizeContext(ctx, policy.ActionDelete, rbac.ResourceWebpushSubscription); err != nil {
		return err
	}
	return f.db.DeleteChatAPNsDeviceByToken(ctx, arg)
}

// UpdateChatAPNsDeviceEnvironment names no owner, so it needs site-wide
// create, which only the notifier has. It checks create because
// webpush_subscription has no update action, and an upsert also rewrites a
// row under create.
func (f *forkQuerier) UpdateChatAPNsDeviceEnvironment(ctx context.Context, arg forkdb.UpdateChatAPNsDeviceEnvironmentParams) error {
	if err := f.q.authorizeContext(ctx, policy.ActionCreate, rbac.ResourceWebpushSubscription); err != nil {
		return err
	}
	return f.db.UpdateChatAPNsDeviceEnvironment(ctx, arg)
}

// The model preference queries authorize like upstream's personal model
// overrides: a preference is personal data of its user. A preference also
// belongs to one organization, so each query also needs read access to that
// organization.

func (f *forkQuerier) GetChatUserModelPreferences(ctx context.Context, arg forkdb.GetChatUserModelPreferencesParams) ([]forkdb.ChatUserModelPreference, error) {
	if err := f.authorizeUserInOrganization(ctx, policy.ActionReadPersonal, arg.UserID, arg.OrganizationID); err != nil {
		return nil, err
	}
	return f.db.GetChatUserModelPreferences(ctx, arg)
}

func (f *forkQuerier) UpsertChatUserModelPreference(ctx context.Context, arg forkdb.UpsertChatUserModelPreferenceParams) (forkdb.ChatUserModelPreference, error) {
	if err := f.authorizeUserInOrganization(ctx, policy.ActionUpdatePersonal, arg.UserID, arg.OrganizationID); err != nil {
		return forkdb.ChatUserModelPreference{}, err
	}
	return f.db.UpsertChatUserModelPreference(ctx, arg)
}

func (f *forkQuerier) DeleteChatUserModelPreference(ctx context.Context, arg forkdb.DeleteChatUserModelPreferenceParams) error {
	if err := f.authorizeUserInOrganization(ctx, policy.ActionUpdatePersonal, arg.UserID, arg.OrganizationID); err != nil {
		return err
	}
	return f.db.DeleteChatUserModelPreference(ctx, arg)
}

func (f *forkQuerier) GetUserChatWorkspaceReuseSkipConfirmation(ctx context.Context, userID uuid.UUID) (bool, error) {
	if err := f.authorizeUserID(ctx, policy.ActionReadPersonal, userID); err != nil {
		return false, err
	}
	return f.db.GetUserChatWorkspaceReuseSkipConfirmation(ctx, userID)
}

func (f *forkQuerier) UpsertUserChatWorkspaceReuseSkipConfirmation(ctx context.Context, arg forkdb.UpsertUserChatWorkspaceReuseSkipConfirmationParams) error {
	if err := f.authorizeUserID(ctx, policy.ActionUpdatePersonal, arg.UserID); err != nil {
		return err
	}
	return f.db.UpsertUserChatWorkspaceReuseSkipConfirmation(ctx, arg)
}

// authorizeUserInOrganization authorizes action on a user by ID and read on
// the organization that the data of that user belongs to.
func (f *forkQuerier) authorizeUserInOrganization(ctx context.Context, action policy.Action, userID, organizationID uuid.UUID) error {
	if err := f.authorizeUserID(ctx, action, userID); err != nil {
		return err
	}
	return f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceOrganization.WithID(organizationID).InOrg(organizationID))
}

// authorizeUserID authorizes action on a user by ID.
func (f *forkQuerier) authorizeUserID(ctx context.Context, action policy.Action, userID uuid.UUID) error {
	u, err := f.q.db.GetUserByID(ctx, userID)
	if err != nil {
		return err
	}
	return f.q.authorizeContext(ctx, action, u)
}

// authorizeWorkspaceID authorizes action on a workspace by ID. The sandbox
// operation queries bind that ID, so it covers the rows they touch.
func (f *forkQuerier) authorizeWorkspaceID(ctx context.Context, action policy.Action, workspaceID uuid.UUID) error {
	ws, err := f.q.db.GetWorkspaceByID(ctx, workspaceID)
	if err != nil {
		return err
	}
	return f.q.authorizeContext(ctx, action, ws)
}

// InsertSandboxOperation authorizes the workspace that owns the build.
func (f *forkQuerier) InsertSandboxOperation(ctx context.Context, arg forkdb.InsertSandboxOperationParams) (forkdb.SandboxOperation, error) {
	build, err := f.q.db.GetWorkspaceBuildByID(ctx, arg.WorkspaceBuildID)
	if err != nil {
		return forkdb.SandboxOperation{}, err
	}
	if err := f.authorizeWorkspaceID(ctx, policy.ActionUpdate, build.WorkspaceID); err != nil {
		return forkdb.SandboxOperation{}, err
	}
	return f.db.InsertSandboxOperation(ctx, arg)
}

// GetSandboxOperation authorizes a read of the workspace that owns the row.
func (f *forkQuerier) GetSandboxOperation(ctx context.Context, id uuid.UUID) (forkdb.SandboxOperation, error) {
	op, err := f.db.GetSandboxOperation(ctx, id)
	if err != nil {
		return forkdb.SandboxOperation{}, err
	}
	if err := f.authorizeWorkspaceID(ctx, policy.ActionRead, op.WorkspaceID); err != nil {
		return forkdb.SandboxOperation{}, err
	}
	return op, nil
}

func (f *forkQuerier) SupersedeSandboxOperations(ctx context.Context, arg forkdb.SupersedeSandboxOperationsParams) ([]forkdb.SandboxOperation, error) {
	if err := f.authorizeWorkspaceID(ctx, policy.ActionUpdate, arg.WorkspaceID); err != nil {
		return nil, err
	}
	return f.db.SupersedeSandboxOperations(ctx, arg)
}

func (f *forkQuerier) ClaimSandboxOperation(ctx context.Context, arg forkdb.ClaimSandboxOperationParams) (forkdb.SandboxOperation, error) {
	if err := f.authorizeWorkspaceID(ctx, policy.ActionUpdate, arg.WorkspaceID); err != nil {
		return forkdb.SandboxOperation{}, err
	}
	return f.db.ClaimSandboxOperation(ctx, arg)
}

func (f *forkQuerier) CompleteSandboxOperation(ctx context.Context, arg forkdb.CompleteSandboxOperationParams) (forkdb.SandboxOperation, error) {
	if err := f.authorizeWorkspaceID(ctx, policy.ActionUpdate, arg.WorkspaceID); err != nil {
		return forkdb.SandboxOperation{}, err
	}
	return f.db.CompleteSandboxOperation(ctx, arg)
}

func (f *forkQuerier) GetLiveOlderSandboxLease(ctx context.Context, arg forkdb.GetLiveOlderSandboxLeaseParams) (forkdb.GetLiveOlderSandboxLeaseRow, error) {
	if err := f.authorizeWorkspaceID(ctx, policy.ActionRead, arg.WorkspaceID); err != nil {
		return forkdb.GetLiveOlderSandboxLeaseRow{}, err
	}
	return f.db.GetLiveOlderSandboxLease(ctx, arg)
}

func (f *forkQuerier) RenewSandboxOperationLease(ctx context.Context, arg forkdb.RenewSandboxOperationLeaseParams) (forkdb.SandboxOperation, error) {
	if err := f.authorizeWorkspaceID(ctx, policy.ActionUpdate, arg.WorkspaceID); err != nil {
		return forkdb.SandboxOperation{}, err
	}
	return f.db.RenewSandboxOperationLease(ctx, arg)
}

func (f *forkQuerier) ReleaseSandboxOperationLease(ctx context.Context, arg forkdb.ReleaseSandboxOperationLeaseParams) error {
	if err := f.authorizeWorkspaceID(ctx, policy.ActionUpdate, arg.WorkspaceID); err != nil {
		return err
	}
	return f.db.ReleaseSandboxOperationLease(ctx, arg)
}

// The recall index queries. A setting belongs to the chat model settings of
// its organization. Excerpts are text of their chat, so whoever may read or
// update the chat may read or update them, and searching the excerpts of a user
// needs read access to the chats of that user. Queries that span users need
// site-wide chat access, like chatd's.

func (f *forkQuerier) ClaimDueChatRecallCursor(ctx context.Context, arg forkdb.ClaimDueChatRecallCursorParams) (forkdb.ClaimDueChatRecallCursorRow, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceChat); err != nil {
		return forkdb.ClaimDueChatRecallCursorRow{}, err
	}
	return f.db.ClaimDueChatRecallCursor(ctx, arg)
}

func (f *forkQuerier) DeleteChatRecallChunk(ctx context.Context, arg forkdb.DeleteChatRecallChunkParams) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return err
	}
	return f.db.DeleteChatRecallChunk(ctx, arg)
}

func (f *forkQuerier) DeleteChatRecallChunksByChatID(ctx context.Context, chatID uuid.UUID) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, chatID); err != nil {
		return err
	}
	return f.db.DeleteChatRecallChunksByChatID(ctx, chatID)
}

func (f *forkQuerier) DeleteChatRecallChunksByOrganizationID(ctx context.Context, organizationID uuid.UUID) error {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceChatModelConfig.InOrg(organizationID)); err != nil {
		return err
	}
	return f.db.DeleteChatRecallChunksByOrganizationID(ctx, organizationID)
}

func (f *forkQuerier) DeleteChatRecallSettings(ctx context.Context, organizationID uuid.UUID) error {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceChatModelConfig.InOrg(organizationID)); err != nil {
		return err
	}
	return f.db.DeleteChatRecallSettings(ctx, organizationID)
}

func (f *forkQuerier) DeleteStaleChatRecallChunks(ctx context.Context, arg forkdb.DeleteStaleChatRecallChunksParams) (int64, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return 0, err
	}
	return f.db.DeleteStaleChatRecallChunks(ctx, arg)
}

func (f *forkQuerier) EnsureChatRecallCursors(ctx context.Context, now time.Time) (int64, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceChat); err != nil {
		return 0, err
	}
	return f.db.EnsureChatRecallCursors(ctx, now)
}

func (f *forkQuerier) FailChatRecallPass(ctx context.Context, arg forkdb.FailChatRecallPassParams) (int64, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return 0, err
	}
	return f.db.FailChatRecallPass(ctx, arg)
}

func (f *forkQuerier) FinishChatRecallPass(ctx context.Context, arg forkdb.FinishChatRecallPassParams) (int64, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return 0, err
	}
	return f.db.FinishChatRecallPass(ctx, arg)
}

func (f *forkQuerier) GetChatRecallChunksByChatID(ctx context.Context, chatID uuid.UUID) ([]forkdb.ChatRecallChunk, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, chatID); err != nil {
		return nil, err
	}
	return f.db.GetChatRecallChunksByChatID(ctx, chatID)
}

func (f *forkQuerier) GetChatRecallChunksByIDs(ctx context.Context, arg forkdb.GetChatRecallChunksByIDsParams) ([]forkdb.ChatRecallChunk, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChat.WithOwner(arg.OwnerID.String()).InOrg(arg.OrganizationID)); err != nil {
		return nil, err
	}
	return f.db.GetChatRecallChunksByIDs(ctx, arg)
}

func (f *forkQuerier) GetChatRecallSettings(ctx context.Context, organizationID uuid.UUID) (forkdb.ChatRecallSetting, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChatModelConfig.InOrg(organizationID)); err != nil {
		return forkdb.ChatRecallSetting{}, err
	}
	return f.db.GetChatRecallSettings(ctx, organizationID)
}

func (f *forkQuerier) GetChatWakeupPromptsByChatID(ctx context.Context, chatID uuid.UUID) ([]string, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, chatID); err != nil {
		return nil, err
	}
	return f.db.GetChatWakeupPromptsByChatID(ctx, chatID)
}

func (f *forkQuerier) GetLastChatRecallChunk(ctx context.Context, chatID uuid.UUID) (forkdb.ChatRecallChunk, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, chatID); err != nil {
		return forkdb.ChatRecallChunk{}, err
	}
	return f.db.GetLastChatRecallChunk(ctx, chatID)
}

func (f *forkQuerier) InsertChatRecallChunk(ctx context.Context, arg forkdb.InsertChatRecallChunkParams) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return err
	}
	return f.db.InsertChatRecallChunk(ctx, arg)
}

func (f *forkQuerier) ListChatRecallChats(ctx context.Context, arg forkdb.ListChatRecallChatsParams) ([]forkdb.ListChatRecallChatsRow, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChat.WithOwner(arg.OwnerID.String()).InOrg(arg.OrganizationID)); err != nil {
		return nil, err
	}
	return f.db.ListChatRecallChats(ctx, arg)
}

func (f *forkQuerier) ListChatRecallChunks(ctx context.Context, arg forkdb.ListChatRecallChunksParams) ([]forkdb.ChatRecallChunk, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionRead, rbac.ResourceChat.WithOwner(arg.OwnerID.String()).InOrg(arg.OrganizationID)); err != nil {
		return nil, err
	}
	return f.db.ListChatRecallChunks(ctx, arg)
}

func (f *forkQuerier) ListChatRecallExcerpts(ctx context.Context, arg forkdb.ListChatRecallExcerptsParams) ([]forkdb.ListChatRecallExcerptsRow, error) {
	if err := f.authorizeChat(ctx, policy.ActionRead, arg.ChatID); err != nil {
		return nil, err
	}
	return f.db.ListChatRecallExcerpts(ctx, arg)
}

func (f *forkQuerier) RenewChatRecallLease(ctx context.Context, arg forkdb.RenewChatRecallLeaseParams) (int64, error) {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return 0, err
	}
	return f.db.RenewChatRecallLease(ctx, arg)
}

func (f *forkQuerier) SetChatRecallRemoved(ctx context.Context, arg forkdb.SetChatRecallRemovedParams) error {
	if err := f.authorizeChat(ctx, policy.ActionUpdate, arg.ChatID); err != nil {
		return err
	}
	return f.db.SetChatRecallRemoved(ctx, arg)
}

func (f *forkQuerier) UpsertChatRecallSettings(ctx context.Context, arg forkdb.UpsertChatRecallSettingsParams) (forkdb.ChatRecallSetting, error) {
	if err := f.q.authorizeContext(ctx, policy.ActionUpdate, rbac.ResourceChatModelConfig.InOrg(arg.OrganizationID)); err != nil {
		return forkdb.ChatRecallSetting{}, err
	}
	return f.db.UpsertChatRecallSettings(ctx, arg)
}
