package dbmetrics

// This file is fork code: it measures the fork queries of package forkdb like
// queryMetricsStore measures upstream's queries. See
// ../migrations/chatdmig/README.md#fork-queries.

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpmw"
)

var (
	_ forkdb.Wrapper = metricsStore{}
	_ forkdb.Wrapper = queryMetricsStore{}
)

func (m metricsStore) ForkUnwrap() database.Store {
	return m.Store
}

// ForkWrap returns s as it is: metricsStore measures only transactions, and
// forkdb.InTx runs them through InTx of the store.
func (metricsStore) ForkWrap(s forkdb.Store) forkdb.Store {
	return s
}

func (m queryMetricsStore) ForkUnwrap() database.Store {
	return m.s
}

func (m queryMetricsStore) ForkWrap(s forkdb.Store) forkdb.Store {
	return forkQueryMetricsStore{m: m, s: s}
}

// forkQueryMetricsStore does not embed forkdb.Store, so a new fork query does
// not compile until it is measured here.
type forkQueryMetricsStore struct {
	m queryMetricsStore
	s forkdb.Store
}

var _ forkdb.Store = forkQueryMetricsStore{}

func (f forkQueryMetricsStore) GetChatCreationLimitHit(ctx context.Context, arg forkdb.GetChatCreationLimitHitParams) (forkdb.GetChatCreationLimitHitRow, error) {
	defer f.observe(ctx, "GetChatCreationLimitHit", time.Now())
	return f.s.GetChatCreationLimitHit(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatWorkspaceCreationLimitHit(ctx context.Context, arg forkdb.GetChatWorkspaceCreationLimitHitParams) (forkdb.GetChatWorkspaceCreationLimitHitRow, error) {
	defer f.observe(ctx, "GetChatWorkspaceCreationLimitHit", time.Now())
	return f.s.GetChatWorkspaceCreationLimitHit(ctx, arg)
}

func (f forkQueryMetricsStore) InsertChatWorkspaceCreation(ctx context.Context, arg forkdb.InsertChatWorkspaceCreationParams) error {
	defer f.observe(ctx, "InsertChatWorkspaceCreation", time.Now())
	return f.s.InsertChatWorkspaceCreation(ctx, arg)
}

func (f forkQueryMetricsStore) InsertChatSafetyPause(ctx context.Context, arg forkdb.InsertChatSafetyPauseParams) error {
	defer f.observe(ctx, "InsertChatSafetyPause", time.Now())
	return f.s.InsertChatSafetyPause(ctx, arg)
}

func (f forkQueryMetricsStore) EndChatSafetyPause(ctx context.Context, arg forkdb.EndChatSafetyPauseParams) error {
	defer f.observe(ctx, "EndChatSafetyPause", time.Now())
	return f.s.EndChatSafetyPause(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteChatPinnedSkills(ctx context.Context, chatID uuid.UUID) error {
	defer f.observe(ctx, "DeleteChatPinnedSkills", time.Now())
	return f.s.DeleteChatPinnedSkills(ctx, chatID)
}

func (f forkQueryMetricsStore) GetChatPinnedSkillsByChatID(ctx context.Context, chatID uuid.UUID) ([]forkdb.ChatPinnedSkill, error) {
	defer f.observe(ctx, "GetChatPinnedSkillsByChatID", time.Now())
	return f.s.GetChatPinnedSkillsByChatID(ctx, chatID)
}

func (f forkQueryMetricsStore) GetWorkflowRun(ctx context.Context, id uuid.UUID) (forkdb.WorkflowRun, error) {
	defer f.observe(ctx, "GetWorkflowRun", time.Now())
	return f.s.GetWorkflowRun(ctx, id)
}

func (f forkQueryMetricsStore) GetWorkflowStep(ctx context.Context, id uuid.UUID) (forkdb.WorkflowStep, error) {
	defer f.observe(ctx, "GetWorkflowStep", time.Now())
	return f.s.GetWorkflowStep(ctx, id)
}

func (f forkQueryMetricsStore) GetWorkflowStepsByRun(ctx context.Context, runID uuid.UUID) ([]forkdb.WorkflowStep, error) {
	defer f.observe(ctx, "GetWorkflowStepsByRun", time.Now())
	return f.s.GetWorkflowStepsByRun(ctx, runID)
}

func (f forkQueryMetricsStore) InsertWorkflowRun(ctx context.Context, arg forkdb.InsertWorkflowRunParams) error {
	defer f.observe(ctx, "InsertWorkflowRun", time.Now())
	return f.s.InsertWorkflowRun(ctx, arg)
}

func (f forkQueryMetricsStore) InsertWorkflowStep(ctx context.Context, arg forkdb.InsertWorkflowStepParams) (int64, error) {
	defer f.observe(ctx, "InsertWorkflowStep", time.Now())
	return f.s.InsertWorkflowStep(ctx, arg)
}

func (f forkQueryMetricsStore) MarkStaleWorkflowRunsInterrupted(ctx context.Context, arg forkdb.MarkStaleWorkflowRunsInterruptedParams) (int64, error) {
	defer f.observe(ctx, "MarkStaleWorkflowRunsInterrupted", time.Now())
	return f.s.MarkStaleWorkflowRunsInterrupted(ctx, arg)
}

func (f forkQueryMetricsStore) HeartbeatWorkflowRuns(ctx context.Context, arg forkdb.HeartbeatWorkflowRunsParams) ([]uuid.UUID, error) {
	defer f.observe(ctx, "HeartbeatWorkflowRuns", time.Now())
	return f.s.HeartbeatWorkflowRuns(ctx, arg)
}

func (f forkQueryMetricsStore) ReleaseWorkflowRuns(ctx context.Context, arg forkdb.ReleaseWorkflowRunsParams) (int64, error) {
	defer f.observe(ctx, "ReleaseWorkflowRuns", time.Now())
	return f.s.ReleaseWorkflowRuns(ctx, arg)
}

func (f forkQueryMetricsStore) ClaimWorkflowRun(ctx context.Context, arg forkdb.ClaimWorkflowRunParams) (forkdb.WorkflowRun, error) {
	defer f.observe(ctx, "ClaimWorkflowRun", time.Now())
	return f.s.ClaimWorkflowRun(ctx, arg)
}

func (f forkQueryMetricsStore) UpdateWorkflowRunPhases(ctx context.Context, arg forkdb.UpdateWorkflowRunPhasesParams) error {
	defer f.observe(ctx, "UpdateWorkflowRunPhases", time.Now())
	return f.s.UpdateWorkflowRunPhases(ctx, arg)
}

func (f forkQueryMetricsStore) UpdateWorkflowRunStatus(ctx context.Context, arg forkdb.UpdateWorkflowRunStatusParams) (int64, error) {
	defer f.observe(ctx, "UpdateWorkflowRunStatus", time.Now())
	return f.s.UpdateWorkflowRunStatus(ctx, arg)
}

func (f forkQueryMetricsStore) MarkWorkflowStepReused(ctx context.Context, id uuid.UUID) error {
	defer f.observe(ctx, "MarkWorkflowStepReused", time.Now())
	return f.s.MarkWorkflowStepReused(ctx, id)
}

func (f forkQueryMetricsStore) MarkWorkflowStepsReusedByRun(ctx context.Context, runID uuid.UUID) error {
	defer f.observe(ctx, "MarkWorkflowStepsReusedByRun", time.Now())
	return f.s.MarkWorkflowStepsReusedByRun(ctx, runID)
}

func (f forkQueryMetricsStore) SetWorkflowRunLogs(ctx context.Context, arg forkdb.SetWorkflowRunLogsParams) error {
	defer f.observe(ctx, "SetWorkflowRunLogs", time.Now())
	return f.s.SetWorkflowRunLogs(ctx, arg)
}

func (f forkQueryMetricsStore) UpdateWorkflowStep(ctx context.Context, arg forkdb.UpdateWorkflowStepParams) (int64, error) {
	defer f.observe(ctx, "UpdateWorkflowStep", time.Now())
	return f.s.UpdateWorkflowStep(ctx, arg)
}

func (f forkQueryMetricsStore) GetWorkflowRunStepCountsByChat(ctx context.Context, chatID uuid.UUID) ([]forkdb.GetWorkflowRunStepCountsByChatRow, error) {
	defer f.observe(ctx, "GetWorkflowRunStepCountsByChat", time.Now())
	return f.s.GetWorkflowRunStepCountsByChat(ctx, chatID)
}

func (f forkQueryMetricsStore) InsertChatFamilyMessage(ctx context.Context, arg forkdb.InsertChatFamilyMessageParams) error {
	defer f.observe(ctx, "InsertChatFamilyMessage", time.Now())
	return f.s.InsertChatFamilyMessage(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatFileInfo(ctx context.Context, id uuid.UUID) (forkdb.GetChatFileInfoRow, error) {
	defer f.observe(ctx, "GetChatFileInfo", time.Now())
	return f.s.GetChatFileInfo(ctx, id)
}

func (f forkQueryMetricsStore) GetChatFilePiece(ctx context.Context, arg forkdb.GetChatFilePieceParams) ([]byte, error) {
	defer f.observe(ctx, "GetChatFilePiece", time.Now())
	return f.s.GetChatFilePiece(ctx, arg)
}

func (f forkQueryMetricsStore) InsertChatFileIfAbsent(ctx context.Context, arg forkdb.InsertChatFileIfAbsentParams) (int64, error) {
	defer f.observe(ctx, "InsertChatFileIfAbsent", time.Now())
	return f.s.InsertChatFileIfAbsent(ctx, arg)
}

func (f forkQueryMetricsStore) InsertChatPinnedSkills(ctx context.Context, arg forkdb.InsertChatPinnedSkillsParams) error {
	defer f.observe(ctx, "InsertChatPinnedSkills", time.Now())
	return f.s.InsertChatPinnedSkills(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteChatExcludedPluginPack(ctx context.Context, arg forkdb.DeleteChatExcludedPluginPackParams) error {
	defer f.observe(ctx, "DeleteChatExcludedPluginPack", time.Now())
	return f.s.DeleteChatExcludedPluginPack(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteChatPluginPack(ctx context.Context, arg forkdb.DeleteChatPluginPackParams) error {
	defer f.observe(ctx, "DeleteChatPluginPack", time.Now())
	return f.s.DeleteChatPluginPack(ctx, arg)
}

func (f forkQueryMetricsStore) DeletePluginPackProject(ctx context.Context, arg forkdb.DeletePluginPackProjectParams) error {
	defer f.observe(ctx, "DeletePluginPackProject", time.Now())
	return f.s.DeletePluginPackProject(ctx, arg)
}

func (f forkQueryMetricsStore) GetExcludedPluginPacksByChatID(ctx context.Context, chatID uuid.UUID) ([]forkdb.GetExcludedPluginPacksByChatIDRow, error) {
	defer f.observe(ctx, "GetExcludedPluginPacksByChatID", time.Now())
	return f.s.GetExcludedPluginPacksByChatID(ctx, chatID)
}

func (f forkQueryMetricsStore) GetPluginPacksByChatID(ctx context.Context, chatID uuid.UUID) ([]forkdb.GetPluginPacksByChatIDRow, error) {
	defer f.observe(ctx, "GetPluginPacksByChatID", time.Now())
	return f.s.GetPluginPacksByChatID(ctx, chatID)
}

func (f forkQueryMetricsStore) GetPluginPacksByProjectID(ctx context.Context, projectID uuid.UUID) ([]forkdb.GetPluginPacksByProjectIDRow, error) {
	defer f.observe(ctx, "GetPluginPacksByProjectID", time.Now())
	return f.s.GetPluginPacksByProjectID(ctx, projectID)
}

func (f forkQueryMetricsStore) InsertChatExcludedPluginPack(ctx context.Context, arg forkdb.InsertChatExcludedPluginPackParams) (forkdb.ChatExcludedPluginPack, error) {
	defer f.observe(ctx, "InsertChatExcludedPluginPack", time.Now())
	return f.s.InsertChatExcludedPluginPack(ctx, arg)
}

func (f forkQueryMetricsStore) InsertChatPluginPack(ctx context.Context, arg forkdb.InsertChatPluginPackParams) (forkdb.ChatPluginPack, error) {
	defer f.observe(ctx, "InsertChatPluginPack", time.Now())
	return f.s.InsertChatPluginPack(ctx, arg)
}

func (f forkQueryMetricsStore) InsertPluginPackProject(ctx context.Context, arg forkdb.InsertPluginPackProjectParams) (forkdb.PluginPackProject, error) {
	defer f.observe(ctx, "InsertPluginPackProject", time.Now())
	return f.s.InsertPluginPackProject(ctx, arg)
}

func (f forkQueryMetricsStore) DeletePluginPackByID(ctx context.Context, id uuid.UUID) error {
	defer f.observe(ctx, "DeletePluginPackByID", time.Now())
	return f.s.DeletePluginPackByID(ctx, id)
}

func (f forkQueryMetricsStore) DeletePluginPackResources(ctx context.Context, packID uuid.UUID) error {
	defer f.observe(ctx, "DeletePluginPackResources", time.Now())
	return f.s.DeletePluginPackResources(ctx, packID)
}

func (f forkQueryMetricsStore) GetPluginPackByID(ctx context.Context, id uuid.UUID) (forkdb.PluginPack, error) {
	defer f.observe(ctx, "GetPluginPackByID", time.Now())
	return f.s.GetPluginPackByID(ctx, id)
}

func (f forkQueryMetricsStore) GetPluginPackCommitPaths(ctx context.Context, packID uuid.UUID) ([]forkdb.GetPluginPackCommitPathsRow, error) {
	defer f.observe(ctx, "GetPluginPackCommitPaths", time.Now())
	return f.s.GetPluginPackCommitPaths(ctx, packID)
}

func (f forkQueryMetricsStore) GetPluginPackResources(ctx context.Context, packID uuid.UUID) ([]forkdb.PluginPackResource, error) {
	defer f.observe(ctx, "GetPluginPackResources", time.Now())
	return f.s.GetPluginPackResources(ctx, packID)
}

func (f forkQueryMetricsStore) GetPluginPackSources(ctx context.Context, organizationID uuid.UUID) (forkdb.PluginPackSource, error) {
	defer f.observe(ctx, "GetPluginPackSources", time.Now())
	return f.s.GetPluginPackSources(ctx, organizationID)
}

func (f forkQueryMetricsStore) GetPluginPacksByOrganizationID(ctx context.Context, organizationID uuid.UUID) ([]forkdb.PluginPack, error) {
	defer f.observe(ctx, "GetPluginPacksByOrganizationID", time.Now())
	return f.s.GetPluginPacksByOrganizationID(ctx, organizationID)
}

func (f forkQueryMetricsStore) InsertPluginPack(ctx context.Context, arg forkdb.InsertPluginPackParams) (forkdb.PluginPack, error) {
	defer f.observe(ctx, "InsertPluginPack", time.Now())
	return f.s.InsertPluginPack(ctx, arg)
}

func (f forkQueryMetricsStore) InsertPluginPackResources(ctx context.Context, arg forkdb.InsertPluginPackResourcesParams) error {
	defer f.observe(ctx, "InsertPluginPackResources", time.Now())
	return f.s.InsertPluginPackResources(ctx, arg)
}

func (f forkQueryMetricsStore) UpdatePluginPackCommit(ctx context.Context, arg forkdb.UpdatePluginPackCommitParams) (forkdb.PluginPack, error) {
	defer f.observe(ctx, "UpdatePluginPackCommit", time.Now())
	return f.s.UpdatePluginPackCommit(ctx, arg)
}

func (f forkQueryMetricsStore) UpsertPluginPackSources(ctx context.Context, arg forkdb.UpsertPluginPackSourcesParams) (forkdb.PluginPackSource, error) {
	defer f.observe(ctx, "UpsertPluginPackSources", time.Now())
	return f.s.UpsertPluginPackSources(ctx, arg)
}

func (f forkQueryMetricsStore) observe(ctx context.Context, query string, start time.Time) {
	f.m.queryLatencies.WithLabelValues(query).Observe(time.Since(start).Seconds())
	f.m.queryCounts.WithLabelValues(httpmw.ExtractHTTPRoute(ctx), httpmw.ExtractHTTPMethod(ctx), query).Inc()
}

func (f forkQueryMetricsStore) AcquireSharedLock(ctx context.Context, lockID int64) error {
	defer f.observe(ctx, "AcquireSharedLock", time.Now())
	return f.s.AcquireSharedLock(ctx, lockID)
}

func (f forkQueryMetricsStore) AcquirePluginLeases(ctx context.Context, arg forkdb.AcquirePluginLeasesParams) ([]forkdb.Plugin, error) {
	defer f.observe(ctx, "AcquirePluginLeases", time.Now())
	return f.s.AcquirePluginLeases(ctx, arg)
}

func (f forkQueryMetricsStore) CancelChatWakeupsByChatID(ctx context.Context, arg forkdb.CancelChatWakeupsByChatIDParams) ([]forkdb.ChatWakeup, error) {
	defer f.observe(ctx, "CancelChatWakeupsByChatID", time.Now())
	return f.s.CancelChatWakeupsByChatID(ctx, arg)
}

func (f forkQueryMetricsStore) ConsumePluginLinkCode(ctx context.Context, arg forkdb.ConsumePluginLinkCodeParams) (forkdb.PluginLinkCode, error) {
	defer f.observe(ctx, "ConsumePluginLinkCode", time.Now())
	return f.s.ConsumePluginLinkCode(ctx, arg)
}

func (f forkQueryMetricsStore) CountChatFamilyMessagesSince(ctx context.Context, arg forkdb.CountChatFamilyMessagesSinceParams) (int64, error) {
	defer f.observe(ctx, "CountChatFamilyMessagesSince", time.Now())
	return f.s.CountChatFamilyMessagesSince(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteChatFamilyMessagesBefore(ctx context.Context, arg forkdb.DeleteChatFamilyMessagesBeforeParams) error {
	defer f.observe(ctx, "DeleteChatFamilyMessagesBefore", time.Now())
	return f.s.DeleteChatFamilyMessagesBefore(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatFamilyMessageRecipient(ctx context.Context, arg forkdb.GetChatFamilyMessageRecipientParams) (uuid.UUID, error) {
	defer f.observe(ctx, "GetChatFamilyMessageRecipient", time.Now())
	return f.s.GetChatFamilyMessageRecipient(ctx, arg)
}

func (f forkQueryMetricsStore) CountChatUserNotificationsSince(ctx context.Context, arg forkdb.CountChatUserNotificationsSinceParams) (int64, error) {
	defer f.observe(ctx, "CountChatUserNotificationsSince", time.Now())
	return f.s.CountChatUserNotificationsSince(ctx, arg)
}

func (f forkQueryMetricsStore) InsertChatUserNotification(ctx context.Context, arg forkdb.InsertChatUserNotificationParams) error {
	defer f.observe(ctx, "InsertChatUserNotification", time.Now())
	return f.s.InsertChatUserNotification(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatUserNotificationByToolCallID(ctx context.Context, toolCallID uuid.UUID) (forkdb.ChatUserNotification, error) {
	defer f.observe(ctx, "GetChatUserNotificationByToolCallID", time.Now())
	return f.s.GetChatUserNotificationByToolCallID(ctx, toolCallID)
}

func (f forkQueryMetricsStore) InsertChatUserNotificationForToolCall(ctx context.Context, arg forkdb.InsertChatUserNotificationForToolCallParams) (int64, error) {
	defer f.observe(ctx, "InsertChatUserNotificationForToolCall", time.Now())
	return f.s.InsertChatUserNotificationForToolCall(ctx, arg)
}

func (f forkQueryMetricsStore) MarkChatUserNotificationSent(ctx context.Context, arg forkdb.MarkChatUserNotificationSentParams) error {
	defer f.observe(ctx, "MarkChatUserNotificationSent", time.Now())
	return f.s.MarkChatUserNotificationSent(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteOldChatUserNotifications(ctx context.Context, limitCount int32) (int64, error) {
	defer f.observe(ctx, "DeleteOldChatUserNotifications", time.Now())
	return f.s.DeleteOldChatUserNotifications(ctx, limitCount)
}

func (f forkQueryMetricsStore) CountLiveSubagentsInFamily(ctx context.Context, rootChatID uuid.UUID) (int64, error) {
	defer f.observe(ctx, "CountLiveSubagentsInFamily", time.Now())
	return f.s.CountLiveSubagentsInFamily(ctx, rootChatID)
}

func (f forkQueryMetricsStore) DeleteChatSecretAnswer(ctx context.Context, arg forkdb.DeleteChatSecretAnswerParams) error {
	defer f.observe(ctx, "DeleteChatSecretAnswer", time.Now())
	return f.s.DeleteChatSecretAnswer(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteOldChatSecretAnswers(ctx context.Context, limitCount int32) (int64, error) {
	defer f.observe(ctx, "DeleteOldChatSecretAnswers", time.Now())
	return f.s.DeleteOldChatSecretAnswers(ctx, limitCount)
}

func (f forkQueryMetricsStore) DeleteOldChatWakeupRunCounts(ctx context.Context) (int64, error) {
	defer f.observe(ctx, "DeleteOldChatWakeupRunCounts", time.Now())
	return f.s.DeleteOldChatWakeupRunCounts(ctx)
}

func (f forkQueryMetricsStore) DeleteOldChatWakeups(ctx context.Context, limitCount int32) (int64, error) {
	defer f.observe(ctx, "DeleteOldChatWakeups", time.Now())
	return f.s.DeleteOldChatWakeups(ctx, limitCount)
}

func (f forkQueryMetricsStore) DeleteOldWorkflowRuns(ctx context.Context, limitCount int32) (int64, error) {
	defer f.observe(ctx, "DeleteOldWorkflowRuns", time.Now())
	return f.s.DeleteOldWorkflowRuns(ctx, limitCount)
}

func (f forkQueryMetricsStore) DeleteExpiredPluginLinkCodes(ctx context.Context, limitCount int32) (int64, error) {
	defer f.observe(ctx, "DeleteExpiredPluginLinkCodes", time.Now())
	return f.s.DeleteExpiredPluginLinkCodes(ctx, limitCount)
}

func (f forkQueryMetricsStore) DeleteOrganizationAgentDefinitionByName(ctx context.Context, arg forkdb.DeleteOrganizationAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	defer f.observe(ctx, "DeleteOrganizationAgentDefinitionByName", time.Now())
	return f.s.DeleteOrganizationAgentDefinitionByName(ctx, arg)
}

func (f forkQueryMetricsStore) DeletePluginByID(ctx context.Context, id uuid.UUID) error {
	defer f.observe(ctx, "DeletePluginByID", time.Now())
	return f.s.DeletePluginByID(ctx, id)
}

func (f forkQueryMetricsStore) DeletePluginLinkCodesByUser(ctx context.Context, arg forkdb.DeletePluginLinkCodesByUserParams) error {
	defer f.observe(ctx, "DeletePluginLinkCodesByUser", time.Now())
	return f.s.DeletePluginLinkCodesByUser(ctx, arg)
}

func (f forkQueryMetricsStore) DeletePluginUserLink(ctx context.Context, arg forkdb.DeletePluginUserLinkParams) error {
	defer f.observe(ctx, "DeletePluginUserLink", time.Now())
	return f.s.DeletePluginUserLink(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteProjectAgentDefinitionByName(ctx context.Context, arg forkdb.DeleteProjectAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	defer f.observe(ctx, "DeleteProjectAgentDefinitionByName", time.Now())
	return f.s.DeleteProjectAgentDefinitionByName(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteUserAgentDefinitionByName(ctx context.Context, arg forkdb.DeleteUserAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	defer f.observe(ctx, "DeleteUserAgentDefinitionByName", time.Now())
	return f.s.DeleteUserAgentDefinitionByName(ctx, arg)
}

func (f forkQueryMetricsStore) EnsurePluginChatBinding(ctx context.Context, arg forkdb.EnsurePluginChatBindingParams) error {
	defer f.observe(ctx, "EnsurePluginChatBinding", time.Now())
	return f.s.EnsurePluginChatBinding(ctx, arg)
}

func (f forkQueryMetricsStore) EnsurePluginChatBindings(ctx context.Context, pluginID uuid.UUID) error {
	defer f.observe(ctx, "EnsurePluginChatBindings", time.Now())
	return f.s.EnsurePluginChatBindings(ctx, pluginID)
}

func (f forkQueryMetricsStore) GetChatOrganizationTokenBudget(ctx context.Context, organizationID uuid.UUID) (forkdb.ChatOrganizationTokenBudget, error) {
	defer f.observe(ctx, "GetChatOrganizationTokenBudget", time.Now())
	return f.s.GetChatOrganizationTokenBudget(ctx, organizationID)
}

func (f forkQueryMetricsStore) GetChatOrganizationRunawaySettings(ctx context.Context, organizationID uuid.UUID) (forkdb.ChatOrganizationRunawaySetting, error) {
	defer f.observe(ctx, "GetChatOrganizationRunawaySettings", time.Now())
	return f.s.GetChatOrganizationRunawaySettings(ctx, organizationID)
}

func (f forkQueryMetricsStore) GetChatOrganizationSubagentLimits(ctx context.Context, organizationID uuid.UUID) (forkdb.ChatOrganizationSubagentLimit, error) {
	defer f.observe(ctx, "GetChatOrganizationSubagentLimits", time.Now())
	return f.s.GetChatOrganizationSubagentLimits(ctx, organizationID)
}

func (f forkQueryMetricsStore) GetChatOrganizationWakeupCaps(ctx context.Context, organizationID uuid.UUID) (forkdb.ChatOrganizationWakeupCap, error) {
	defer f.observe(ctx, "GetChatOrganizationWakeupCaps", time.Now())
	return f.s.GetChatOrganizationWakeupCaps(ctx, organizationID)
}

func (f forkQueryMetricsStore) GetChatSubagentByChatID(ctx context.Context, chatID uuid.UUID) (forkdb.ChatSubagent, error) {
	defer f.observe(ctx, "GetChatSubagentByChatID", time.Now())
	return f.s.GetChatSubagentByChatID(ctx, chatID)
}

func (f forkQueryMetricsStore) GetChatSubagentMessageRecipient(ctx context.Context, arg forkdb.GetChatSubagentMessageRecipientParams) (uuid.UUID, error) {
	defer f.observe(ctx, "GetChatSubagentMessageRecipient", time.Now())
	return f.s.GetChatSubagentMessageRecipient(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteChatSubagentMessagesBefore(ctx context.Context, arg forkdb.DeleteChatSubagentMessagesBeforeParams) error {
	defer f.observe(ctx, "DeleteChatSubagentMessagesBefore", time.Now())
	return f.s.DeleteChatSubagentMessagesBefore(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatActivityByChatIDs(ctx context.Context, chatIDs []uuid.UUID) ([]forkdb.GetChatActivityByChatIDsRow, error) {
	defer f.observe(ctx, "GetChatActivityByChatIDs", time.Now())
	return f.s.GetChatActivityByChatIDs(ctx, chatIDs)
}

func (f forkQueryMetricsStore) GetChatFamilyActivity(ctx context.Context, chatID uuid.UUID) ([]forkdb.GetChatFamilyActivityRow, error) {
	defer f.observe(ctx, "GetChatFamilyActivity", time.Now())
	return f.s.GetChatFamilyActivity(ctx, chatID)
}

func (f forkQueryMetricsStore) GetChatSubagentTypesByChatIDs(ctx context.Context, chatIDs []uuid.UUID) ([]forkdb.GetChatSubagentTypesByChatIDsRow, error) {
	defer f.observe(ctx, "GetChatSubagentTypesByChatIDs", time.Now())
	return f.s.GetChatSubagentTypesByChatIDs(ctx, chatIDs)
}

func (f forkQueryMetricsStore) GetChatSubagentsByParentChatID(ctx context.Context, parentChatID uuid.UUID) ([]forkdb.ChatSubagent, error) {
	defer f.observe(ctx, "GetChatSubagentsByParentChatID", time.Now())
	return f.s.GetChatSubagentsByParentChatID(ctx, parentChatID)
}

func (f forkQueryMetricsStore) GetDescendantChatsByRootIDs(ctx context.Context, arg forkdb.GetDescendantChatsByRootIDsParams) ([]forkdb.GetDescendantChatsByRootIDsRow, error) {
	defer f.observe(ctx, "GetDescendantChatsByRootIDs", time.Now())
	return f.s.GetDescendantChatsByRootIDs(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatReportMessages(ctx context.Context, arg forkdb.GetChatReportMessagesParams) ([]forkdb.GetChatReportMessagesRow, error) {
	defer f.observe(ctx, "GetChatReportMessages", time.Now())
	return f.s.GetChatReportMessages(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatIDsByMCPServerConfigID(ctx context.Context, mcpServerConfigID uuid.UUID) ([]uuid.UUID, error) {
	defer f.observe(ctx, "GetChatIDsByMCPServerConfigID", time.Now())
	return f.s.GetChatIDsByMCPServerConfigID(ctx, mcpServerConfigID)
}

func (f forkQueryMetricsStore) GetChatSubtreeIDs(ctx context.Context, rootID uuid.UUID) ([]forkdb.GetChatSubtreeIDsRow, error) {
	defer f.observe(ctx, "GetChatSubtreeIDs", time.Now())
	return f.s.GetChatSubtreeIDs(ctx, rootID)
}

func (f forkQueryMetricsStore) DeleteChatNote(ctx context.Context, arg forkdb.DeleteChatNoteParams) (int64, error) {
	defer f.observe(ctx, "DeleteChatNote", time.Now())
	return f.s.DeleteChatNote(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatNote(ctx context.Context, arg forkdb.GetChatNoteParams) (forkdb.ChatNote, error) {
	defer f.observe(ctx, "GetChatNote", time.Now())
	return f.s.GetChatNote(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatNoteCall(ctx context.Context, arg forkdb.GetChatNoteCallParams) (forkdb.ChatNoteCall, error) {
	defer f.observe(ctx, "GetChatNoteCall", time.Now())
	return f.s.GetChatNoteCall(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteChatClientPendingCall(ctx context.Context, arg forkdb.DeleteChatClientPendingCallParams) (int64, error) {
	defer f.observe(ctx, "DeleteChatClientPendingCall", time.Now())
	return f.s.DeleteChatClientPendingCall(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteChatClientPendingCalls(ctx context.Context, chatID uuid.UUID) (int64, error) {
	defer f.observe(ctx, "DeleteChatClientPendingCalls", time.Now())
	return f.s.DeleteChatClientPendingCalls(ctx, chatID)
}

func (f forkQueryMetricsStore) GetChatClientPendingCall(ctx context.Context, arg forkdb.GetChatClientPendingCallParams) (forkdb.ChatClientPendingCall, error) {
	defer f.observe(ctx, "GetChatClientPendingCall", time.Now())
	return f.s.GetChatClientPendingCall(ctx, arg)
}

func (f forkQueryMetricsStore) InsertChatClientPendingCall(ctx context.Context, arg forkdb.InsertChatClientPendingCallParams) (forkdb.ChatClientPendingCall, error) {
	defer f.observe(ctx, "InsertChatClientPendingCall", time.Now())
	return f.s.InsertChatClientPendingCall(ctx, arg)
}

func (f forkQueryMetricsStore) ClaimChatClientPendingMarkerPost(ctx context.Context, arg forkdb.ClaimChatClientPendingMarkerPostParams) (forkdb.ChatClientPendingMarker, error) {
	defer f.observe(ctx, "ClaimChatClientPendingMarkerPost", time.Now())
	return f.s.ClaimChatClientPendingMarkerPost(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteChatClientPendingMarker(ctx context.Context, arg forkdb.DeleteChatClientPendingMarkerParams) (int64, error) {
	defer f.observe(ctx, "DeleteChatClientPendingMarker", time.Now())
	return f.s.DeleteChatClientPendingMarker(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteChatClientPendingMarkers(ctx context.Context, chatID uuid.UUID) (int64, error) {
	defer f.observe(ctx, "DeleteChatClientPendingMarkers", time.Now())
	return f.s.DeleteChatClientPendingMarkers(ctx, chatID)
}

func (f forkQueryMetricsStore) GetChatClientPendingMarker(ctx context.Context, arg forkdb.GetChatClientPendingMarkerParams) (forkdb.ChatClientPendingMarker, error) {
	defer f.observe(ctx, "GetChatClientPendingMarker", time.Now())
	return f.s.GetChatClientPendingMarker(ctx, arg)
}

func (f forkQueryMetricsStore) InsertChatClientPendingMarker(ctx context.Context, arg forkdb.InsertChatClientPendingMarkerParams) (forkdb.ChatClientPendingMarker, error) {
	defer f.observe(ctx, "InsertChatClientPendingMarker", time.Now())
	return f.s.InsertChatClientPendingMarker(ctx, arg)
}

func (f forkQueryMetricsStore) InsertChatNestedCall(ctx context.Context, arg forkdb.InsertChatNestedCallParams) (forkdb.ChatNestedCall, error) {
	defer f.observe(ctx, "InsertChatNestedCall", time.Now())
	return f.s.InsertChatNestedCall(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatNestedCall(ctx context.Context, arg forkdb.GetChatNestedCallParams) (forkdb.ChatNestedCall, error) {
	defer f.observe(ctx, "GetChatNestedCall", time.Now())
	return f.s.GetChatNestedCall(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatNestedCallForUpdate(ctx context.Context, arg forkdb.GetChatNestedCallForUpdateParams) (forkdb.ChatNestedCall, error) {
	defer f.observe(ctx, "GetChatNestedCallForUpdate", time.Now())
	return f.s.GetChatNestedCallForUpdate(ctx, arg)
}

func (f forkQueryMetricsStore) UpdateChatNestedCall(ctx context.Context, arg forkdb.UpdateChatNestedCallParams) (forkdb.ChatNestedCall, error) {
	defer f.observe(ctx, "UpdateChatNestedCall", time.Now())
	return f.s.UpdateChatNestedCall(ctx, arg)
}

func (f forkQueryMetricsStore) RecordChatNestedCallAdmission(ctx context.Context, arg forkdb.RecordChatNestedCallAdmissionParams) (forkdb.RecordChatNestedCallAdmissionRow, error) {
	defer f.observe(ctx, "RecordChatNestedCallAdmission", time.Now())
	return f.s.RecordChatNestedCallAdmission(ctx, arg)
}

func (f forkQueryMetricsStore) ClearChatNestedCallRewrite(ctx context.Context, arg forkdb.ClearChatNestedCallRewriteParams) (int64, error) {
	defer f.observe(ctx, "ClearChatNestedCallRewrite", time.Now())
	return f.s.ClearChatNestedCallRewrite(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatNestedCallEffectiveInput(ctx context.Context, arg forkdb.GetChatNestedCallEffectiveInputParams) (forkdb.ChatNestedCallEffectiveInput, error) {
	defer f.observe(ctx, "GetChatNestedCallEffectiveInput", time.Now())
	return f.s.GetChatNestedCallEffectiveInput(ctx, arg)
}

func (f forkQueryMetricsStore) AppendChatNestedCallEvent(ctx context.Context, arg forkdb.AppendChatNestedCallEventParams) (forkdb.ChatNestedCallEvent, error) {
	defer f.observe(ctx, "AppendChatNestedCallEvent", time.Now())
	return f.s.AppendChatNestedCallEvent(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatNestedCallCursor(ctx context.Context, chatID uuid.UUID) (int64, error) {
	defer f.observe(ctx, "GetChatNestedCallCursor", time.Now())
	return f.s.GetChatNestedCallCursor(ctx, chatID)
}

func (f forkQueryMetricsStore) ListChatNestedCalls(ctx context.Context, arg forkdb.ListChatNestedCallsParams) ([]forkdb.ChatNestedCall, error) {
	defer f.observe(ctx, "ListChatNestedCalls", time.Now())
	return f.s.ListChatNestedCalls(ctx, arg)
}

func (f forkQueryMetricsStore) ListChatNestedCallTouchedPaths(ctx context.Context, arg forkdb.ListChatNestedCallTouchedPathsParams) ([][]string, error) {
	defer f.observe(ctx, "ListChatNestedCallTouchedPaths", time.Now())
	return f.s.ListChatNestedCallTouchedPaths(ctx, arg)
}

func (f forkQueryMetricsStore) ListChatNestedCallEvents(ctx context.Context, arg forkdb.ListChatNestedCallEventsParams) ([]forkdb.ChatNestedCallEvent, error) {
	defer f.observe(ctx, "ListChatNestedCallEvents", time.Now())
	return f.s.ListChatNestedCallEvents(ctx, arg)
}

func (f forkQueryMetricsStore) ListChatNestedCallsLeaseExpired(ctx context.Context, arg forkdb.ListChatNestedCallsLeaseExpiredParams) ([]forkdb.ChatNestedCall, error) {
	defer f.observe(ctx, "ListChatNestedCallsLeaseExpired", time.Now())
	return f.s.ListChatNestedCallsLeaseExpired(ctx, arg)
}

func (f forkQueryMetricsStore) PurgeChatNestedCallPayloads(ctx context.Context, arg forkdb.PurgeChatNestedCallPayloadsParams) (int64, error) {
	defer f.observe(ctx, "PurgeChatNestedCallPayloads", time.Now())
	return f.s.PurgeChatNestedCallPayloads(ctx, arg)
}

func (f forkQueryMetricsStore) ChatHistoryResultRowsToOmit(ctx context.Context, arg forkdb.ChatHistoryResultRowsToOmitParams) ([]int64, error) {
	defer f.observe(ctx, "ChatHistoryResultRowsToOmit", time.Now())
	return f.s.ChatHistoryResultRowsToOmit(ctx, arg)
}

func (f forkQueryMetricsStore) ListChatHistoryRows(ctx context.Context, chatID uuid.UUID) ([]forkdb.ListChatHistoryRowsRow, error) {
	defer f.observe(ctx, "ListChatHistoryRows", time.Now())
	return f.s.ListChatHistoryRows(ctx, chatID)
}

func (f forkQueryMetricsStore) SearchChatHistory(ctx context.Context, arg forkdb.SearchChatHistoryParams) ([]forkdb.SearchChatHistoryRow, error) {
	defer f.observe(ctx, "SearchChatHistory", time.Now())
	return f.s.SearchChatHistory(ctx, arg)
}

func (f forkQueryMetricsStore) ListChatNotes(ctx context.Context, chatID uuid.UUID) ([]forkdb.ListChatNotesRow, error) {
	defer f.observe(ctx, "ListChatNotes", time.Now())
	return f.s.ListChatNotes(ctx, chatID)
}

func (f forkQueryMetricsStore) WriteChatNote(ctx context.Context, arg forkdb.WriteChatNoteParams) (forkdb.WriteChatNoteRow, error) {
	defer f.observe(ctx, "WriteChatNote", time.Now())
	return f.s.WriteChatNote(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatTodosByChatID(ctx context.Context, chatID uuid.UUID) (forkdb.ChatTodo, error) {
	defer f.observe(ctx, "GetChatTodosByChatID", time.Now())
	return f.s.GetChatTodosByChatID(ctx, chatID)
}

func (f forkQueryMetricsStore) GetPendingChatDescendantQuestion(ctx context.Context, chatID uuid.UUID) (forkdb.ChatDescendantQuestion, error) {
	defer f.observe(ctx, "GetPendingChatDescendantQuestion", time.Now())
	return f.s.GetPendingChatDescendantQuestion(ctx, chatID)
}

func (f forkQueryMetricsStore) GetChatSecretAnswersByChatID(ctx context.Context, chatID uuid.UUID) ([]forkdb.ChatSecretAnswer, error) {
	defer f.observe(ctx, "GetChatSecretAnswersByChatID", time.Now())
	return f.s.GetChatSecretAnswersByChatID(ctx, chatID)
}

func (f forkQueryMetricsStore) GetChatWakeupByID(ctx context.Context, id uuid.UUID) (forkdb.ChatWakeup, error) {
	defer f.observe(ctx, "GetChatWakeupByID", time.Now())
	return f.s.GetChatWakeupByID(ctx, id)
}

func (f forkQueryMetricsStore) GetChatWakeupByIDForUpdate(ctx context.Context, id uuid.UUID) (forkdb.ChatWakeup, error) {
	defer f.observe(ctx, "GetChatWakeupByIDForUpdate", time.Now())
	return f.s.GetChatWakeupByIDForUpdate(ctx, id)
}

func (f forkQueryMetricsStore) GetSubagentCapacityCounts(ctx context.Context, arg forkdb.GetSubagentCapacityCountsParams) ([]forkdb.GetSubagentCapacityCountsRow, error) {
	defer f.observe(ctx, "GetSubagentCapacityCounts", time.Now())
	return f.s.GetSubagentCapacityCounts(ctx, arg)
}

func (f forkQueryMetricsStore) GetOrganizationAgentDefinitionByName(ctx context.Context, arg forkdb.GetOrganizationAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	defer f.observe(ctx, "GetOrganizationAgentDefinitionByName", time.Now())
	return f.s.GetOrganizationAgentDefinitionByName(ctx, arg)
}

func (f forkQueryMetricsStore) GetLinkablePluginsByUserID(ctx context.Context, userID uuid.UUID) ([]forkdb.GetLinkablePluginsByUserIDRow, error) {
	defer f.observe(ctx, "GetLinkablePluginsByUserID", time.Now())
	return f.s.GetLinkablePluginsByUserID(ctx, userID)
}

func (f forkQueryMetricsStore) GetPluginByID(ctx context.Context, id uuid.UUID) (forkdb.Plugin, error) {
	defer f.observe(ctx, "GetPluginByID", time.Now())
	return f.s.GetPluginByID(ctx, id)
}

func (f forkQueryMetricsStore) GetPluginChatBindingsDue(ctx context.Context, arg forkdb.GetPluginChatBindingsDueParams) ([]forkdb.GetPluginChatBindingsDueRow, error) {
	defer f.observe(ctx, "GetPluginChatBindingsDue", time.Now())
	return f.s.GetPluginChatBindingsDue(ctx, arg)
}

func (f forkQueryMetricsStore) GetPluginLeaseSummary(ctx context.Context, runnerID uuid.UUID) (forkdb.GetPluginLeaseSummaryRow, error) {
	defer f.observe(ctx, "GetPluginLeaseSummary", time.Now())
	return f.s.GetPluginLeaseSummary(ctx, runnerID)
}

func (f forkQueryMetricsStore) GetPluginUserLink(ctx context.Context, arg forkdb.GetPluginUserLinkParams) (forkdb.PluginUserLink, error) {
	defer f.observe(ctx, "GetPluginUserLink", time.Now())
	return f.s.GetPluginUserLink(ctx, arg)
}

func (f forkQueryMetricsStore) GetPluginUserLinksByPluginAndUser(ctx context.Context, arg forkdb.GetPluginUserLinksByPluginAndUserParams) ([]forkdb.PluginUserLink, error) {
	defer f.observe(ctx, "GetPluginUserLinksByPluginAndUser", time.Now())
	return f.s.GetPluginUserLinksByPluginAndUser(ctx, arg)
}

func (f forkQueryMetricsStore) GetPluginUserLinksByPluginID(ctx context.Context, pluginID uuid.UUID) ([]forkdb.PluginUserLink, error) {
	defer f.observe(ctx, "GetPluginUserLinksByPluginID", time.Now())
	return f.s.GetPluginUserLinksByPluginID(ctx, pluginID)
}

func (f forkQueryMetricsStore) GetPluginUserLinksByUserID(ctx context.Context, userID uuid.UUID) ([]forkdb.PluginUserLink, error) {
	defer f.observe(ctx, "GetPluginUserLinksByUserID", time.Now())
	return f.s.GetPluginUserLinksByUserID(ctx, userID)
}

func (f forkQueryMetricsStore) GetPluginsByOrganizationID(ctx context.Context, organizationID uuid.UUID) ([]forkdb.Plugin, error) {
	defer f.observe(ctx, "GetPluginsByOrganizationID", time.Now())
	return f.s.GetPluginsByOrganizationID(ctx, organizationID)
}

func (f forkQueryMetricsStore) GetProjectAgentDefinitionByName(ctx context.Context, arg forkdb.GetProjectAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	defer f.observe(ctx, "GetProjectAgentDefinitionByName", time.Now())
	return f.s.GetProjectAgentDefinitionByName(ctx, arg)
}

func (f forkQueryMetricsStore) GetUserAgentDefinitionByName(ctx context.Context, arg forkdb.GetUserAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	defer f.observe(ctx, "GetUserAgentDefinitionByName", time.Now())
	return f.s.GetUserAgentDefinitionByName(ctx, arg)
}

func (f forkQueryMetricsStore) InsertChatSecretAnswer(ctx context.Context, arg forkdb.InsertChatSecretAnswerParams) error {
	defer f.observe(ctx, "InsertChatSecretAnswer", time.Now())
	return f.s.InsertChatSecretAnswer(ctx, arg)
}

func (f forkQueryMetricsStore) InsertChatSubagent(ctx context.Context, arg forkdb.InsertChatSubagentParams) (forkdb.ChatSubagent, error) {
	defer f.observe(ctx, "InsertChatSubagent", time.Now())
	return f.s.InsertChatSubagent(ctx, arg)
}

func (f forkQueryMetricsStore) InsertChatSubagentMessage(ctx context.Context, arg forkdb.InsertChatSubagentMessageParams) error {
	defer f.observe(ctx, "InsertChatSubagentMessage", time.Now())
	return f.s.InsertChatSubagentMessage(ctx, arg)
}

func (f forkQueryMetricsStore) InsertChatWakeup(ctx context.Context, arg forkdb.InsertChatWakeupParams) (forkdb.ChatWakeup, error) {
	defer f.observe(ctx, "InsertChatWakeup", time.Now())
	return f.s.InsertChatWakeup(ctx, arg)
}

func (f forkQueryMetricsStore) InsertChatWakeupRun(ctx context.Context, arg forkdb.InsertChatWakeupRunParams) (forkdb.ChatWakeupRun, error) {
	defer f.observe(ctx, "InsertChatWakeupRun", time.Now())
	return f.s.InsertChatWakeupRun(ctx, arg)
}

func (f forkQueryMetricsStore) InsertChatWakeupWatch(ctx context.Context, arg forkdb.InsertChatWakeupWatchParams) (forkdb.ChatWakeupWatch, error) {
	defer f.observe(ctx, "InsertChatWakeupWatch", time.Now())
	return f.s.InsertChatWakeupWatch(ctx, arg)
}

func (f forkQueryMetricsStore) ListChatWakeupWatchesByChatID(ctx context.Context, arg forkdb.ListChatWakeupWatchesByChatIDParams) ([]forkdb.ChatWakeupWatch, error) {
	defer f.observe(ctx, "ListChatWakeupWatchesByChatID", time.Now())
	return f.s.ListChatWakeupWatchesByChatID(ctx, arg)
}

func (f forkQueryMetricsStore) ListChatWakeupWatchesByWakeupID(ctx context.Context, wakeupID uuid.UUID) ([]forkdb.ChatWakeupWatch, error) {
	defer f.observe(ctx, "ListChatWakeupWatchesByWakeupID", time.Now())
	return f.s.ListChatWakeupWatchesByWakeupID(ctx, wakeupID)
}

func (f forkQueryMetricsStore) ListChildChatIDsWithOpenWakeupWatches(ctx context.Context, parentChatID uuid.UUID) ([]uuid.UUID, error) {
	defer f.observe(ctx, "ListChildChatIDsWithOpenWakeupWatches", time.Now())
	return f.s.ListChildChatIDsWithOpenWakeupWatches(ctx, parentChatID)
}

func (f forkQueryMetricsStore) ListDueChatWakeups(ctx context.Context, arg forkdb.ListDueChatWakeupsParams) ([]forkdb.ListDueChatWakeupsRow, error) {
	defer f.observe(ctx, "ListDueChatWakeups", time.Now())
	return f.s.ListDueChatWakeups(ctx, arg)
}

func (f forkQueryMetricsStore) ListPausedChatWakeupsByReasons(ctx context.Context, arg forkdb.ListPausedChatWakeupsByReasonsParams) ([]forkdb.ChatWakeup, error) {
	defer f.observe(ctx, "ListPausedChatWakeupsByReasons", time.Now())
	return f.s.ListPausedChatWakeupsByReasons(ctx, arg)
}

func (f forkQueryMetricsStore) ListOpenChatWakeupWatchesByChatID(ctx context.Context, chatID uuid.UUID) ([]forkdb.ListOpenChatWakeupWatchesByChatIDRow, error) {
	defer f.observe(ctx, "ListOpenChatWakeupWatchesByChatID", time.Now())
	return f.s.ListOpenChatWakeupWatchesByChatID(ctx, chatID)
}

func (f forkQueryMetricsStore) ListReadyChatWakeupWatches(ctx context.Context, arg forkdb.ListReadyChatWakeupWatchesParams) ([]forkdb.ChatWakeupWatch, error) {
	defer f.observe(ctx, "ListReadyChatWakeupWatches", time.Now())
	return f.s.ListReadyChatWakeupWatches(ctx, arg)
}

func (f forkQueryMetricsStore) MarkChatWakeupWatchDelivered(ctx context.Context, arg forkdb.MarkChatWakeupWatchDeliveredParams) (forkdb.ChatWakeupWatch, error) {
	defer f.observe(ctx, "MarkChatWakeupWatchDelivered", time.Now())
	return f.s.MarkChatWakeupWatchDelivered(ctx, arg)
}

func (f forkQueryMetricsStore) MarkChatWakeupWatchFailed(ctx context.Context, arg forkdb.MarkChatWakeupWatchFailedParams) error {
	defer f.observe(ctx, "MarkChatWakeupWatchFailed", time.Now())
	return f.s.MarkChatWakeupWatchFailed(ctx, arg)
}

func (f forkQueryMetricsStore) ClaimDuePullRequestWatches(ctx context.Context, arg forkdb.ClaimDuePullRequestWatchesParams) ([]forkdb.ClaimDuePullRequestWatchesRow, error) {
	defer f.observe(ctx, "ClaimDuePullRequestWatches", time.Now())
	return f.s.ClaimDuePullRequestWatches(ctx, arg)
}

func (f forkQueryMetricsStore) ClaimChatProcessWatchRechecks(ctx context.Context, arg forkdb.ClaimChatProcessWatchRechecksParams) ([]forkdb.ChatWakeupWatch, error) {
	defer f.observe(ctx, "ClaimChatProcessWatchRechecks", time.Now())
	return f.s.ClaimChatProcessWatchRechecks(ctx, arg)
}

func (f forkQueryMetricsStore) FireChatProcessWatches(ctx context.Context, arg forkdb.FireChatProcessWatchesParams) ([]uuid.UUID, error) {
	defer f.observe(ctx, "FireChatProcessWatches", time.Now())
	return f.s.FireChatProcessWatches(ctx, arg)
}

func (f forkQueryMetricsStore) ChatProcessWatchTakesLines(ctx context.Context, arg forkdb.ChatProcessWatchTakesLinesParams) (bool, error) {
	defer f.observe(ctx, "ChatProcessWatchTakesLines", time.Now())
	return f.s.ChatProcessWatchTakesLines(ctx, arg)
}

func (f forkQueryMetricsStore) MarkChatProcessWatchesReported(ctx context.Context, arg forkdb.MarkChatProcessWatchesReportedParams) (int64, error) {
	defer f.observe(ctx, "MarkChatProcessWatchesReported", time.Now())
	return f.s.MarkChatProcessWatchesReported(ctx, arg)
}

func (f forkQueryMetricsStore) MarkLostChatProcessWatches(ctx context.Context, arg forkdb.MarkLostChatProcessWatchesParams) ([]uuid.UUID, error) {
	defer f.observe(ctx, "MarkLostChatProcessWatches", time.Now())
	return f.s.MarkLostChatProcessWatches(ctx, arg)
}

func (f forkQueryMetricsStore) RecordPullRequestWatchPoll(ctx context.Context, arg forkdb.RecordPullRequestWatchPollParams) (int64, error) {
	defer f.observe(ctx, "RecordPullRequestWatchPoll", time.Now())
	return f.s.RecordPullRequestWatchPoll(ctx, arg)
}

func (f forkQueryMetricsStore) InsertOrganizationAgentDefinition(ctx context.Context, arg forkdb.InsertOrganizationAgentDefinitionParams) (forkdb.AgentDefinition, error) {
	defer f.observe(ctx, "InsertOrganizationAgentDefinition", time.Now())
	return f.s.InsertOrganizationAgentDefinition(ctx, arg)
}

func (f forkQueryMetricsStore) InsertPlugin(ctx context.Context, arg forkdb.InsertPluginParams) (forkdb.Plugin, error) {
	defer f.observe(ctx, "InsertPlugin", time.Now())
	return f.s.InsertPlugin(ctx, arg)
}

func (f forkQueryMetricsStore) InsertPluginLinkCode(ctx context.Context, arg forkdb.InsertPluginLinkCodeParams) error {
	defer f.observe(ctx, "InsertPluginLinkCode", time.Now())
	return f.s.InsertPluginLinkCode(ctx, arg)
}

func (f forkQueryMetricsStore) InsertProjectAgentDefinition(ctx context.Context, arg forkdb.InsertProjectAgentDefinitionParams) (forkdb.AgentDefinition, error) {
	defer f.observe(ctx, "InsertProjectAgentDefinition", time.Now())
	return f.s.InsertProjectAgentDefinition(ctx, arg)
}

func (f forkQueryMetricsStore) InsertUserAgentDefinition(ctx context.Context, arg forkdb.InsertUserAgentDefinitionParams) (forkdb.AgentDefinition, error) {
	defer f.observe(ctx, "InsertUserAgentDefinition", time.Now())
	return f.s.InsertUserAgentDefinition(ctx, arg)
}

func (f forkQueryMetricsStore) GetOrganizationAgentDefinitionByNameForUpdate(ctx context.Context, arg forkdb.GetOrganizationAgentDefinitionByNameForUpdateParams) (forkdb.AgentDefinition, error) {
	defer f.observe(ctx, "GetOrganizationAgentDefinitionByNameForUpdate", time.Now())
	return f.s.GetOrganizationAgentDefinitionByNameForUpdate(ctx, arg)
}

func (f forkQueryMetricsStore) ListChatFamilyMembers(ctx context.Context, arg forkdb.ListChatFamilyMembersParams) ([]forkdb.ListChatFamilyMembersRow, error) {
	defer f.observe(ctx, "ListChatFamilyMembers", time.Now())
	return f.s.ListChatFamilyMembers(ctx, arg)
}

func (f forkQueryMetricsStore) ListChatWakeupsByChatID(ctx context.Context, arg forkdb.ListChatWakeupsByChatIDParams) ([]forkdb.ChatWakeup, error) {
	defer f.observe(ctx, "ListChatWakeupsByChatID", time.Now())
	return f.s.ListChatWakeupsByChatID(ctx, arg)
}

func (f forkQueryMetricsStore) ListOrganizationAgentDefinitionMetadata(ctx context.Context, organizationID uuid.UUID) ([]forkdb.ListOrganizationAgentDefinitionMetadataRow, error) {
	defer f.observe(ctx, "ListOrganizationAgentDefinitionMetadata", time.Now())
	return f.s.ListOrganizationAgentDefinitionMetadata(ctx, organizationID)
}

func (f forkQueryMetricsStore) ListPendingChatDescendantQuestionsByRoot(ctx context.Context, rootChatID uuid.UUID) ([]forkdb.ListPendingChatDescendantQuestionsByRootRow, error) {
	defer f.observe(ctx, "ListPendingChatDescendantQuestionsByRoot", time.Now())
	return f.s.ListPendingChatDescendantQuestionsByRoot(ctx, rootChatID)
}

func (f forkQueryMetricsStore) ListProjectAgentDefinitionMetadata(ctx context.Context, projectID uuid.UUID) ([]forkdb.ListProjectAgentDefinitionMetadataRow, error) {
	defer f.observe(ctx, "ListProjectAgentDefinitionMetadata", time.Now())
	return f.s.ListProjectAgentDefinitionMetadata(ctx, projectID)
}

func (f forkQueryMetricsStore) ListUserAgentDefinitionMetadata(ctx context.Context, arg forkdb.ListUserAgentDefinitionMetadataParams) ([]forkdb.ListUserAgentDefinitionMetadataRow, error) {
	defer f.observe(ctx, "ListUserAgentDefinitionMetadata", time.Now())
	return f.s.ListUserAgentDefinitionMetadata(ctx, arg)
}

func (f forkQueryMetricsStore) LockChatForNoKeyUpdate(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	defer f.observe(ctx, "LockChatForNoKeyUpdate", time.Now())
	return f.s.LockChatForNoKeyUpdate(ctx, id)
}

func (f forkQueryMetricsStore) LockActiveChatWakeup(ctx context.Context, id uuid.UUID) (forkdb.ChatWakeup, error) {
	defer f.observe(ctx, "LockActiveChatWakeup", time.Now())
	return f.s.LockActiveChatWakeup(ctx, id)
}

func (f forkQueryMetricsStore) ReleasePluginLeases(ctx context.Context, runnerID uuid.UUID) error {
	defer f.observe(ctx, "ReleasePluginLeases", time.Now())
	return f.s.ReleasePluginLeases(ctx, runnerID)
}

func (f forkQueryMetricsStore) RenewPluginLeases(ctx context.Context, arg forkdb.RenewPluginLeasesParams) ([]forkdb.RenewPluginLeasesRow, error) {
	defer f.observe(ctx, "RenewPluginLeases", time.Now())
	return f.s.RenewPluginLeases(ctx, arg)
}

func (f forkQueryMetricsStore) RetireChatDescendantQuestion(ctx context.Context, arg forkdb.RetireChatDescendantQuestionParams) (int64, error) {
	defer f.observe(ctx, "RetireChatDescendantQuestion", time.Now())
	return f.s.RetireChatDescendantQuestion(ctx, arg)
}

func (f forkQueryMetricsStore) SetPluginUserLinkActiveChat(ctx context.Context, arg forkdb.SetPluginUserLinkActiveChatParams) error {
	defer f.observe(ctx, "SetPluginUserLinkActiveChat", time.Now())
	return f.s.SetPluginUserLinkActiveChat(ctx, arg)
}

func (f forkQueryMetricsStore) SumChatCostMicrosSince(ctx context.Context, arg forkdb.SumChatCostMicrosSinceParams) (int64, error) {
	defer f.observe(ctx, "SumChatCostMicrosSince", time.Now())
	return f.s.SumChatCostMicrosSince(ctx, arg)
}

func (f forkQueryMetricsStore) SumChatWakeupRunCountsSince(ctx context.Context, arg forkdb.SumChatWakeupRunCountsSinceParams) (forkdb.SumChatWakeupRunCountsSinceRow, error) {
	defer f.observe(ctx, "SumChatWakeupRunCountsSince", time.Now())
	return f.s.SumChatWakeupRunCountsSince(ctx, arg)
}

func (f forkQueryMetricsStore) SumOrganizationWakeupChatCostMicrosSince(ctx context.Context, arg forkdb.SumOrganizationWakeupChatCostMicrosSinceParams) (int64, error) {
	defer f.observe(ctx, "SumOrganizationWakeupChatCostMicrosSince", time.Now())
	return f.s.SumOrganizationWakeupChatCostMicrosSince(ctx, arg)
}

func (f forkQueryMetricsStore) UpdateChatSubagentWorkspaceID(ctx context.Context, arg forkdb.UpdateChatSubagentWorkspaceIDParams) error {
	defer f.observe(ctx, "UpdateChatSubagentWorkspaceID", time.Now())
	return f.s.UpdateChatSubagentWorkspaceID(ctx, arg)
}

func (f forkQueryMetricsStore) UpdateChatWakeupRun(ctx context.Context, arg forkdb.UpdateChatWakeupRunParams) (forkdb.ChatWakeup, error) {
	defer f.observe(ctx, "UpdateChatWakeupRun", time.Now())
	return f.s.UpdateChatWakeupRun(ctx, arg)
}

func (f forkQueryMetricsStore) UpdateChatWakeupStatus(ctx context.Context, arg forkdb.UpdateChatWakeupStatusParams) (forkdb.ChatWakeup, error) {
	defer f.observe(ctx, "UpdateChatWakeupStatus", time.Now())
	return f.s.UpdateChatWakeupStatus(ctx, arg)
}

func (f forkQueryMetricsStore) UpdateOrganizationAgentDefinitionACLByName(ctx context.Context, arg forkdb.UpdateOrganizationAgentDefinitionACLByNameParams) (forkdb.AgentDefinition, error) {
	defer f.observe(ctx, "UpdateOrganizationAgentDefinitionACLByName", time.Now())
	return f.s.UpdateOrganizationAgentDefinitionACLByName(ctx, arg)
}

func (f forkQueryMetricsStore) UpdateOrganizationAgentDefinitionByName(ctx context.Context, arg forkdb.UpdateOrganizationAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	defer f.observe(ctx, "UpdateOrganizationAgentDefinitionByName", time.Now())
	return f.s.UpdateOrganizationAgentDefinitionByName(ctx, arg)
}

func (f forkQueryMetricsStore) UpdatePluginChatBindingDelivered(ctx context.Context, arg forkdb.UpdatePluginChatBindingDeliveredParams) error {
	defer f.observe(ctx, "UpdatePluginChatBindingDelivered", time.Now())
	return f.s.UpdatePluginChatBindingDelivered(ctx, arg)
}

func (f forkQueryMetricsStore) UpdatePluginChatBindingFailed(ctx context.Context, arg forkdb.UpdatePluginChatBindingFailedParams) error {
	defer f.observe(ctx, "UpdatePluginChatBindingFailed", time.Now())
	return f.s.UpdatePluginChatBindingFailed(ctx, arg)
}

func (f forkQueryMetricsStore) UpdatePluginConfig(ctx context.Context, arg forkdb.UpdatePluginConfigParams) (forkdb.Plugin, error) {
	defer f.observe(ctx, "UpdatePluginConfig", time.Now())
	return f.s.UpdatePluginConfig(ctx, arg)
}

func (f forkQueryMetricsStore) UpdatePluginEnabled(ctx context.Context, arg forkdb.UpdatePluginEnabledParams) (forkdb.Plugin, error) {
	defer f.observe(ctx, "UpdatePluginEnabled", time.Now())
	return f.s.UpdatePluginEnabled(ctx, arg)
}

func (f forkQueryMetricsStore) UpdatePluginLastError(ctx context.Context, arg forkdb.UpdatePluginLastErrorParams) error {
	defer f.observe(ctx, "UpdatePluginLastError", time.Now())
	return f.s.UpdatePluginLastError(ctx, arg)
}

func (f forkQueryMetricsStore) UpdateProjectAgentDefinitionByName(ctx context.Context, arg forkdb.UpdateProjectAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	defer f.observe(ctx, "UpdateProjectAgentDefinitionByName", time.Now())
	return f.s.UpdateProjectAgentDefinitionByName(ctx, arg)
}

func (f forkQueryMetricsStore) UpdateUserAgentDefinitionByName(ctx context.Context, arg forkdb.UpdateUserAgentDefinitionByNameParams) (forkdb.AgentDefinition, error) {
	defer f.observe(ctx, "UpdateUserAgentDefinitionByName", time.Now())
	return f.s.UpdateUserAgentDefinitionByName(ctx, arg)
}

func (f forkQueryMetricsStore) GetWorkflowRunsByChat(ctx context.Context, arg forkdb.GetWorkflowRunsByChatParams) ([]forkdb.GetWorkflowRunsByChatRow, error) {
	defer f.observe(ctx, "GetWorkflowRunsByChat", time.Now())
	return f.s.GetWorkflowRunsByChat(ctx, arg)
}

func (f forkQueryMetricsStore) FailOpenWorkflowStepsOfRun(ctx context.Context, arg forkdb.FailOpenWorkflowStepsOfRunParams) (int64, error) {
	defer f.observe(ctx, "FailOpenWorkflowStepsOfRun", time.Now())
	return f.s.FailOpenWorkflowStepsOfRun(ctx, arg)
}

func (f forkQueryMetricsStore) UpsertChatDescendantQuestion(ctx context.Context, arg forkdb.UpsertChatDescendantQuestionParams) (forkdb.ChatDescendantQuestion, error) {
	defer f.observe(ctx, "UpsertChatDescendantQuestion", time.Now())
	return f.s.UpsertChatDescendantQuestion(ctx, arg)
}

func (f forkQueryMetricsStore) UpsertChatOrganizationTokenBudget(ctx context.Context, arg forkdb.UpsertChatOrganizationTokenBudgetParams) (forkdb.ChatOrganizationTokenBudget, error) {
	defer f.observe(ctx, "UpsertChatOrganizationTokenBudget", time.Now())
	return f.s.UpsertChatOrganizationTokenBudget(ctx, arg)
}

func (f forkQueryMetricsStore) UpsertChatOrganizationRunawaySettings(ctx context.Context, arg forkdb.UpsertChatOrganizationRunawaySettingsParams) (forkdb.ChatOrganizationRunawaySetting, error) {
	defer f.observe(ctx, "UpsertChatOrganizationRunawaySettings", time.Now())
	return f.s.UpsertChatOrganizationRunawaySettings(ctx, arg)
}

func (f forkQueryMetricsStore) UpsertChatOrganizationSubagentLimits(ctx context.Context, arg forkdb.UpsertChatOrganizationSubagentLimitsParams) (forkdb.ChatOrganizationSubagentLimit, error) {
	defer f.observe(ctx, "UpsertChatOrganizationSubagentLimits", time.Now())
	return f.s.UpsertChatOrganizationSubagentLimits(ctx, arg)
}

func (f forkQueryMetricsStore) UpsertChatOrganizationWakeupCaps(ctx context.Context, arg forkdb.UpsertChatOrganizationWakeupCapsParams) (forkdb.ChatOrganizationWakeupCap, error) {
	defer f.observe(ctx, "UpsertChatOrganizationWakeupCaps", time.Now())
	return f.s.UpsertChatOrganizationWakeupCaps(ctx, arg)
}

func (f forkQueryMetricsStore) UpsertChatTodos(ctx context.Context, arg forkdb.UpsertChatTodosParams) (forkdb.ChatTodo, error) {
	defer f.observe(ctx, "UpsertChatTodos", time.Now())
	return f.s.UpsertChatTodos(ctx, arg)
}

func (f forkQueryMetricsStore) UpsertPluginUserLink(ctx context.Context, arg forkdb.UpsertPluginUserLinkParams) (forkdb.PluginUserLink, error) {
	defer f.observe(ctx, "UpsertPluginUserLink", time.Now())
	return f.s.UpsertPluginUserLink(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteOrganizationSavedWorkflowByName(ctx context.Context, arg forkdb.DeleteOrganizationSavedWorkflowByNameParams) (forkdb.SavedWorkflow, error) {
	defer f.observe(ctx, "DeleteOrganizationSavedWorkflowByName", time.Now())
	return f.s.DeleteOrganizationSavedWorkflowByName(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteUserSavedWorkflowByName(ctx context.Context, arg forkdb.DeleteUserSavedWorkflowByNameParams) (forkdb.SavedWorkflow, error) {
	defer f.observe(ctx, "DeleteUserSavedWorkflowByName", time.Now())
	return f.s.DeleteUserSavedWorkflowByName(ctx, arg)
}

func (f forkQueryMetricsStore) ShareUserSavedWorkflowByName(ctx context.Context, arg forkdb.ShareUserSavedWorkflowByNameParams) (forkdb.SavedWorkflow, error) {
	defer f.observe(ctx, "ShareUserSavedWorkflowByName", time.Now())
	return f.s.ShareUserSavedWorkflowByName(ctx, arg)
}

func (f forkQueryMetricsStore) GetOrganizationSavedWorkflowByName(ctx context.Context, arg forkdb.GetOrganizationSavedWorkflowByNameParams) (forkdb.SavedWorkflow, error) {
	defer f.observe(ctx, "GetOrganizationSavedWorkflowByName", time.Now())
	return f.s.GetOrganizationSavedWorkflowByName(ctx, arg)
}

func (f forkQueryMetricsStore) GetOrganizationSavedWorkflowByNameForUpdate(ctx context.Context, arg forkdb.GetOrganizationSavedWorkflowByNameForUpdateParams) (forkdb.SavedWorkflow, error) {
	defer f.observe(ctx, "GetOrganizationSavedWorkflowByNameForUpdate", time.Now())
	return f.s.GetOrganizationSavedWorkflowByNameForUpdate(ctx, arg)
}

func (f forkQueryMetricsStore) GetUserSavedWorkflowByName(ctx context.Context, arg forkdb.GetUserSavedWorkflowByNameParams) (forkdb.SavedWorkflow, error) {
	defer f.observe(ctx, "GetUserSavedWorkflowByName", time.Now())
	return f.s.GetUserSavedWorkflowByName(ctx, arg)
}

func (f forkQueryMetricsStore) InsertOrganizationSavedWorkflow(ctx context.Context, arg forkdb.InsertOrganizationSavedWorkflowParams) (forkdb.SavedWorkflow, error) {
	defer f.observe(ctx, "InsertOrganizationSavedWorkflow", time.Now())
	return f.s.InsertOrganizationSavedWorkflow(ctx, arg)
}

func (f forkQueryMetricsStore) InsertUserSavedWorkflow(ctx context.Context, arg forkdb.InsertUserSavedWorkflowParams) (forkdb.SavedWorkflow, error) {
	defer f.observe(ctx, "InsertUserSavedWorkflow", time.Now())
	return f.s.InsertUserSavedWorkflow(ctx, arg)
}

func (f forkQueryMetricsStore) ListOrganizationSavedWorkflowMetadata(ctx context.Context, organizationID uuid.UUID) ([]forkdb.ListOrganizationSavedWorkflowMetadataRow, error) {
	defer f.observe(ctx, "ListOrganizationSavedWorkflowMetadata", time.Now())
	return f.s.ListOrganizationSavedWorkflowMetadata(ctx, organizationID)
}

func (f forkQueryMetricsStore) ListUserSavedWorkflowMetadata(ctx context.Context, arg forkdb.ListUserSavedWorkflowMetadataParams) ([]forkdb.ListUserSavedWorkflowMetadataRow, error) {
	defer f.observe(ctx, "ListUserSavedWorkflowMetadata", time.Now())
	return f.s.ListUserSavedWorkflowMetadata(ctx, arg)
}

func (f forkQueryMetricsStore) UpdateOrganizationSavedWorkflowACLByName(ctx context.Context, arg forkdb.UpdateOrganizationSavedWorkflowACLByNameParams) (forkdb.SavedWorkflow, error) {
	defer f.observe(ctx, "UpdateOrganizationSavedWorkflowACLByName", time.Now())
	return f.s.UpdateOrganizationSavedWorkflowACLByName(ctx, arg)
}

func (f forkQueryMetricsStore) UpdateOrganizationSavedWorkflowByName(ctx context.Context, arg forkdb.UpdateOrganizationSavedWorkflowByNameParams) (forkdb.SavedWorkflow, error) {
	defer f.observe(ctx, "UpdateOrganizationSavedWorkflowByName", time.Now())
	return f.s.UpdateOrganizationSavedWorkflowByName(ctx, arg)
}

func (f forkQueryMetricsStore) UpdateUserSavedWorkflowByName(ctx context.Context, arg forkdb.UpdateUserSavedWorkflowByNameParams) (forkdb.SavedWorkflow, error) {
	defer f.observe(ctx, "UpdateUserSavedWorkflowByName", time.Now())
	return f.s.UpdateUserSavedWorkflowByName(ctx, arg)
}

func (f forkQueryMetricsStore) UpsertChatAPNsDevice(ctx context.Context, arg forkdb.UpsertChatAPNsDeviceParams) error {
	defer f.observe(ctx, "UpsertChatAPNsDevice", time.Now())
	return f.s.UpsertChatAPNsDevice(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatAPNsDevice(ctx context.Context, arg forkdb.GetChatAPNsDeviceParams) (forkdb.ChatApnsDevice, error) {
	defer f.observe(ctx, "GetChatAPNsDevice", time.Now())
	return f.s.GetChatAPNsDevice(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatAPNsDevicesByUserID(ctx context.Context, userID uuid.UUID) ([]forkdb.ChatApnsDevice, error) {
	defer f.observe(ctx, "GetChatAPNsDevicesByUserID", time.Now())
	return f.s.GetChatAPNsDevicesByUserID(ctx, userID)
}

func (f forkQueryMetricsStore) DeleteChatAPNsDevice(ctx context.Context, arg forkdb.DeleteChatAPNsDeviceParams) error {
	defer f.observe(ctx, "DeleteChatAPNsDevice", time.Now())
	return f.s.DeleteChatAPNsDevice(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteChatAPNsDeviceByToken(ctx context.Context, arg forkdb.DeleteChatAPNsDeviceByTokenParams) error {
	defer f.observe(ctx, "DeleteChatAPNsDeviceByToken", time.Now())
	return f.s.DeleteChatAPNsDeviceByToken(ctx, arg)
}

func (f forkQueryMetricsStore) UpdateChatAPNsDeviceEnvironment(ctx context.Context, arg forkdb.UpdateChatAPNsDeviceEnvironmentParams) error {
	defer f.observe(ctx, "UpdateChatAPNsDeviceEnvironment", time.Now())
	return f.s.UpdateChatAPNsDeviceEnvironment(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatUserModelPreferences(ctx context.Context, arg forkdb.GetChatUserModelPreferencesParams) ([]forkdb.ChatUserModelPreference, error) {
	defer f.observe(ctx, "GetChatUserModelPreferences", time.Now())
	return f.s.GetChatUserModelPreferences(ctx, arg)
}

func (f forkQueryMetricsStore) UpsertChatUserModelPreference(ctx context.Context, arg forkdb.UpsertChatUserModelPreferenceParams) (forkdb.ChatUserModelPreference, error) {
	defer f.observe(ctx, "UpsertChatUserModelPreference", time.Now())
	return f.s.UpsertChatUserModelPreference(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteChatUserModelPreference(ctx context.Context, arg forkdb.DeleteChatUserModelPreferenceParams) error {
	defer f.observe(ctx, "DeleteChatUserModelPreference", time.Now())
	return f.s.DeleteChatUserModelPreference(ctx, arg)
}

func (f forkQueryMetricsStore) GetUserChatWorkspaceReuseSkipConfirmation(ctx context.Context, userID uuid.UUID) (bool, error) {
	defer f.observe(ctx, "GetUserChatWorkspaceReuseSkipConfirmation", time.Now())
	return f.s.GetUserChatWorkspaceReuseSkipConfirmation(ctx, userID)
}

func (f forkQueryMetricsStore) UpsertUserChatWorkspaceReuseSkipConfirmation(ctx context.Context, arg forkdb.UpsertUserChatWorkspaceReuseSkipConfirmationParams) error {
	defer f.observe(ctx, "UpsertUserChatWorkspaceReuseSkipConfirmation", time.Now())
	return f.s.UpsertUserChatWorkspaceReuseSkipConfirmation(ctx, arg)
}

func (f forkQueryMetricsStore) InsertSandboxOperation(ctx context.Context, arg forkdb.InsertSandboxOperationParams) (forkdb.SandboxOperation, error) {
	defer f.observe(ctx, "InsertSandboxOperation", time.Now())
	return f.s.InsertSandboxOperation(ctx, arg)
}

func (f forkQueryMetricsStore) GetSandboxOperation(ctx context.Context, id uuid.UUID) (forkdb.SandboxOperation, error) {
	defer f.observe(ctx, "GetSandboxOperation", time.Now())
	return f.s.GetSandboxOperation(ctx, id)
}

func (f forkQueryMetricsStore) SupersedeSandboxOperations(ctx context.Context, arg forkdb.SupersedeSandboxOperationsParams) ([]forkdb.SandboxOperation, error) {
	defer f.observe(ctx, "SupersedeSandboxOperations", time.Now())
	return f.s.SupersedeSandboxOperations(ctx, arg)
}

func (f forkQueryMetricsStore) ClaimSandboxOperation(ctx context.Context, arg forkdb.ClaimSandboxOperationParams) (forkdb.SandboxOperation, error) {
	defer f.observe(ctx, "ClaimSandboxOperation", time.Now())
	return f.s.ClaimSandboxOperation(ctx, arg)
}

func (f forkQueryMetricsStore) CompleteSandboxOperation(ctx context.Context, arg forkdb.CompleteSandboxOperationParams) (forkdb.SandboxOperation, error) {
	defer f.observe(ctx, "CompleteSandboxOperation", time.Now())
	return f.s.CompleteSandboxOperation(ctx, arg)
}

func (f forkQueryMetricsStore) GetLiveOlderSandboxLease(ctx context.Context, arg forkdb.GetLiveOlderSandboxLeaseParams) (forkdb.GetLiveOlderSandboxLeaseRow, error) {
	defer f.observe(ctx, "GetLiveOlderSandboxLease", time.Now())
	return f.s.GetLiveOlderSandboxLease(ctx, arg)
}

func (f forkQueryMetricsStore) RenewSandboxOperationLease(ctx context.Context, arg forkdb.RenewSandboxOperationLeaseParams) (forkdb.SandboxOperation, error) {
	defer f.observe(ctx, "RenewSandboxOperationLease", time.Now())
	return f.s.RenewSandboxOperationLease(ctx, arg)
}

func (f forkQueryMetricsStore) ReleaseSandboxOperationLease(ctx context.Context, arg forkdb.ReleaseSandboxOperationLeaseParams) error {
	defer f.observe(ctx, "ReleaseSandboxOperationLease", time.Now())
	return f.s.ReleaseSandboxOperationLease(ctx, arg)
}

func (f forkQueryMetricsStore) ClaimDueChatRecallCursor(ctx context.Context, arg forkdb.ClaimDueChatRecallCursorParams) (forkdb.ClaimDueChatRecallCursorRow, error) {
	defer f.observe(ctx, "ClaimDueChatRecallCursor", time.Now())
	return f.s.ClaimDueChatRecallCursor(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteChatRecallChunk(ctx context.Context, arg forkdb.DeleteChatRecallChunkParams) error {
	defer f.observe(ctx, "DeleteChatRecallChunk", time.Now())
	return f.s.DeleteChatRecallChunk(ctx, arg)
}

func (f forkQueryMetricsStore) DeleteChatRecallChunksByChatID(ctx context.Context, chatID uuid.UUID) error {
	defer f.observe(ctx, "DeleteChatRecallChunksByChatID", time.Now())
	return f.s.DeleteChatRecallChunksByChatID(ctx, chatID)
}

func (f forkQueryMetricsStore) DeleteChatRecallChunksByOrganizationID(ctx context.Context, organizationID uuid.UUID) error {
	defer f.observe(ctx, "DeleteChatRecallChunksByOrganizationID", time.Now())
	return f.s.DeleteChatRecallChunksByOrganizationID(ctx, organizationID)
}

func (f forkQueryMetricsStore) DeleteChatRecallSettings(ctx context.Context, organizationID uuid.UUID) error {
	defer f.observe(ctx, "DeleteChatRecallSettings", time.Now())
	return f.s.DeleteChatRecallSettings(ctx, organizationID)
}

func (f forkQueryMetricsStore) DeleteStaleChatRecallChunks(ctx context.Context, arg forkdb.DeleteStaleChatRecallChunksParams) (int64, error) {
	defer f.observe(ctx, "DeleteStaleChatRecallChunks", time.Now())
	return f.s.DeleteStaleChatRecallChunks(ctx, arg)
}

func (f forkQueryMetricsStore) EnsureChatRecallCursors(ctx context.Context, now time.Time) (int64, error) {
	defer f.observe(ctx, "EnsureChatRecallCursors", time.Now())
	return f.s.EnsureChatRecallCursors(ctx, now)
}

func (f forkQueryMetricsStore) FailChatRecallPass(ctx context.Context, arg forkdb.FailChatRecallPassParams) (int64, error) {
	defer f.observe(ctx, "FailChatRecallPass", time.Now())
	return f.s.FailChatRecallPass(ctx, arg)
}

func (f forkQueryMetricsStore) FinishChatRecallPass(ctx context.Context, arg forkdb.FinishChatRecallPassParams) (int64, error) {
	defer f.observe(ctx, "FinishChatRecallPass", time.Now())
	return f.s.FinishChatRecallPass(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatRecallChunksByChatID(ctx context.Context, chatID uuid.UUID) ([]forkdb.ChatRecallChunk, error) {
	defer f.observe(ctx, "GetChatRecallChunksByChatID", time.Now())
	return f.s.GetChatRecallChunksByChatID(ctx, chatID)
}

func (f forkQueryMetricsStore) GetChatRecallChunksByIDs(ctx context.Context, arg forkdb.GetChatRecallChunksByIDsParams) ([]forkdb.ChatRecallChunk, error) {
	defer f.observe(ctx, "GetChatRecallChunksByIDs", time.Now())
	return f.s.GetChatRecallChunksByIDs(ctx, arg)
}

func (f forkQueryMetricsStore) GetChatRecallSettings(ctx context.Context, organizationID uuid.UUID) (forkdb.ChatRecallSetting, error) {
	defer f.observe(ctx, "GetChatRecallSettings", time.Now())
	return f.s.GetChatRecallSettings(ctx, organizationID)
}

func (f forkQueryMetricsStore) GetChatWakeupPromptsByChatID(ctx context.Context, chatID uuid.UUID) ([]string, error) {
	defer f.observe(ctx, "GetChatWakeupPromptsByChatID", time.Now())
	return f.s.GetChatWakeupPromptsByChatID(ctx, chatID)
}

func (f forkQueryMetricsStore) GetLastChatRecallChunk(ctx context.Context, chatID uuid.UUID) (forkdb.ChatRecallChunk, error) {
	defer f.observe(ctx, "GetLastChatRecallChunk", time.Now())
	return f.s.GetLastChatRecallChunk(ctx, chatID)
}

func (f forkQueryMetricsStore) InsertChatRecallChunk(ctx context.Context, arg forkdb.InsertChatRecallChunkParams) error {
	defer f.observe(ctx, "InsertChatRecallChunk", time.Now())
	return f.s.InsertChatRecallChunk(ctx, arg)
}

func (f forkQueryMetricsStore) ListChatRecallChats(ctx context.Context, arg forkdb.ListChatRecallChatsParams) ([]forkdb.ListChatRecallChatsRow, error) {
	defer f.observe(ctx, "ListChatRecallChats", time.Now())
	return f.s.ListChatRecallChats(ctx, arg)
}

func (f forkQueryMetricsStore) ListChatRecallChunks(ctx context.Context, arg forkdb.ListChatRecallChunksParams) ([]forkdb.ChatRecallChunk, error) {
	defer f.observe(ctx, "ListChatRecallChunks", time.Now())
	return f.s.ListChatRecallChunks(ctx, arg)
}

func (f forkQueryMetricsStore) ListChatRecallExcerpts(ctx context.Context, arg forkdb.ListChatRecallExcerptsParams) ([]forkdb.ListChatRecallExcerptsRow, error) {
	defer f.observe(ctx, "ListChatRecallExcerpts", time.Now())
	return f.s.ListChatRecallExcerpts(ctx, arg)
}

func (f forkQueryMetricsStore) RenewChatRecallLease(ctx context.Context, arg forkdb.RenewChatRecallLeaseParams) (int64, error) {
	defer f.observe(ctx, "RenewChatRecallLease", time.Now())
	return f.s.RenewChatRecallLease(ctx, arg)
}

func (f forkQueryMetricsStore) SetChatRecallRemoved(ctx context.Context, arg forkdb.SetChatRecallRemovedParams) error {
	defer f.observe(ctx, "SetChatRecallRemoved", time.Now())
	return f.s.SetChatRecallRemoved(ctx, arg)
}

func (f forkQueryMetricsStore) UpsertChatRecallSettings(ctx context.Context, arg forkdb.UpsertChatRecallSettingsParams) (forkdb.ChatRecallSetting, error) {
	defer f.observe(ctx, "UpsertChatRecallSettings", time.Now())
	return f.s.UpsertChatRecallSettings(ctx, arg)
}
