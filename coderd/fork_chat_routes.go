package coderd

// This file is fork code: it is the only place fork features add chat routes.
// Upstream's chat_routes.go calls registerForkChatRoutes once, so fork features
// never edit that file and an upstream sync of it stays clean.

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/codersdk"
)

// registerForkChatRoutes mounts the fork-only chat routes on /chats/fork of r,
// the /api/v2 root router. A fork route group adds
// httpmw.RequireExperiment(api.Experiments, "fork-<feature>") as it lands, so
// every fork path stays closed until its experiment is enabled.
//
// The mount reserves /chats/fork even with no fork route registered: the
// subrouter answers 404 instead of letting a fork path fall into the /chats
// wildcard, where UUID parsing of {chat} turns it into a 400.
//
// The API key middleware wraps the mount instead of being Use'd inside the
// subrouter: chi builds a subrouter's middleware chain only when its first
// route is registered, so with no fork route the 404 would skip authentication.
//
// Register fork leaves with r.With(...) instead of Use'ing middleware in a
// subrouter: a Use applies to the reserved 404 too, so a fork path that no
// route matches would answer the middleware's 403 or 400.
func (api *API) registerForkChatRoutes(r chi.Router, apiKeyMiddleware func(http.Handler) http.Handler) {
	// The HTML attachment route sits outside the mount so that its sandbox
	// headers come before authentication and cover every response, errors
	// included. A direct open of the URL then never runs a script on the
	// Coder origin.
	r.With(
		forkHTMLAttachmentHeaders,
		apiKeyMiddleware,
		httpmw.RateLimit(api.FilesRateLimit, time.Minute),
		httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkHTMLAttachments),
	).Get("/chats/fork/files/{file}/html", api.getForkChatHTMLAttachment)

	r.With(apiKeyMiddleware).Route("/chats/fork", func(r chi.Router) {
		// The fork routes take their middleware inline rather than from a
		// {chat} subrouter: a subrouter is mounted as a prefix, so it would
		// also run for fork paths that match no route, and the reserved 404
		// below would become an experiment or chat parameter error.
		chatTodos := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkChatTodos),
			httpmw.ExtractChatParam(api.Database),
		)
		chatTodos.Get("/{chat}/todos", api.getChatTodos)
		chatTodos.Get("/{chat}/todos/watch", api.watchChatTodos)
		// The nested call journal has no experiment: its routes are
		// permanent, and they read nothing until the coder tool CLI
		// records calls.
		chatNestedCalls := r.With(httpmw.ExtractChatParam(api.Database))
		chatNestedCalls.Get("/{chat}/nested-calls", api.listChatNestedCalls)
		chatNestedCalls.Get("/{chat}/nested-calls/watch", api.watchChatNestedCalls)
		r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkNestedSubagents),
			httpmw.ExtractChatParam(api.Database),
		).Get("/{chat}/family", api.getForkChatFamilyCapacity)

		chatQuestions := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkNestedSubagents),
			httpmw.ExtractChatParam(api.Database),
		)
		chatQuestions.Get("/{chat}/questions", api.getChatDescendantQuestions)
		chatQuestions.Post("/{chat}/questions/secret-answer", api.postChatSecretAnswer)

		workspaceReuse := r.With(httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkWorkspaceReuse))
		workspaceReuse.Get("/config/workspace-reuse", api.chatWorkspaceReusePolicy)
		workspaceReuse.Put("/config/workspace-reuse", api.putChatWorkspaceReusePolicy)
		workspaceReuse.Get("/config/user-workspace-reuse", api.chatWorkspaceReuseSettings)
		workspaceReuse.Put("/config/user-workspace-reuse", api.putChatWorkspaceReuseSettings)

		workspaceRequest := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkWorkspaceReuse),
			httpmw.ExtractChatParam(api.Database),
		)
		workspaceRequest.Get("/{chat}/workspace-request", api.chatWorkspaceRequest)
		workspaceRequest.Post("/{chat}/workspace-request/answer", api.postChatWorkspaceRequestAnswer)

		chatWakeups := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkChatWakeups),
			httpmw.ExtractChatParam(api.Database),
		)
		chatWakeups.Get("/{chat}/wakeups", api.getChatWakeups)
		chatWakeups.Patch("/{chat}/wakeups/{wakeup}", api.patchChatWakeup)
		orgWakeups := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkChatWakeups),
			httpmw.ExtractOrganizationParam(api.Database),
		)
		orgWakeups.Get("/organizations/{organization}/wakeup-caps", api.forkOrganizationWakeupCaps)
		orgWakeups.Put("/organizations/{organization}/wakeup-caps", api.updateForkOrganizationWakeupCaps)

		r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkChatScratch),
			httpmw.ExtractWorkspaceParam(api.Database),
		).Get("/workspaces/{workspace}/active-chats", api.forkWorkspaceActiveChats)

		storedFiles := r.With(httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkChatStoredFiles))
		storedFiles.Get("/config/stored-files", api.forkChatStoredFilesConfig)
		storedFiles.Put("/config/stored-files", api.putForkChatStoredFilesConfig)

		dashboardGuide := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkDashboardGuide),
			httpmw.ExtractOrganizationParam(api.Database),
		)
		dashboardGuide.Post("/organizations/{organization}/dashboard-guide/ask", api.postForkDashboardGuideAsk)
		dashboardGuide.Post("/organizations/{organization}/dashboard-guide/confirm", api.postForkDashboardGuideConfirm)

		r.NotFound(func(rw http.ResponseWriter, _ *http.Request) {
			httpapi.RouteNotFound(rw)
		})
		apnsPush := r.With(httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkAPNsPush))
		apnsPush.Post("/push/apns", api.postForkChatAPNsDevice)
		apnsPush.Delete("/push/apns", api.deleteForkChatAPNsDevice)
		apnsPush.Post("/push/apns/test", api.postForkChatAPNsDeviceTest)
		orgSubagents := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkNestedSubagents),
			httpmw.ExtractOrganizationParam(api.Database),
		)
		orgSubagents.Get("/organizations/{organization}/subagent-limits", api.forkOrganizationSubagentLimits)
		orgSubagents.Put("/organizations/{organization}/subagent-limits", api.updateForkOrganizationSubagentLimits)
		orgRunaway := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkRunawayGuard),
			httpmw.ExtractOrganizationParam(api.Database),
		)
		orgRunaway.Get("/organizations/{organization}/runaway-guard", api.forkOrganizationRunawaySettings)
		orgRunaway.Put("/organizations/{organization}/runaway-guard", api.updateForkOrganizationRunawaySettings)
		orgTokenBudget := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkTokenBudget),
			httpmw.ExtractOrganizationParam(api.Database),
		)
		orgTokenBudget.Get("/organizations/{organization}/token-budget", api.forkOrganizationTokenBudget)
		orgTokenBudget.Put("/organizations/{organization}/token-budget", api.updateForkOrganizationTokenBudget)

		orgRecall := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkChatRecall),
			httpmw.ExtractOrganizationParam(api.Database),
		)
		orgRecall.Get("/organizations/{organization}/recall", api.forkChatRecall)
		orgRecall.Put("/organizations/{organization}/recall", api.putForkChatRecall)
		orgRecall.Delete("/organizations/{organization}/recall", api.deleteForkChatRecall)
		orgRecall.Get("/organizations/{organization}/recall/chats", api.forkChatRecallChats)
		chatRecall := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkChatRecall),
			httpmw.ExtractChatParam(api.Database),
		)
		chatRecall.Get("/{chat}/recall", api.forkChatRecallExcerpts)
		chatRecall.Put("/{chat}/recall", api.putForkChatRecallChat)

		orgModelPreferences := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkModelPreferences),
			httpmw.ExtractOrganizationParam(api.Database),
		)
		orgModelPreferences.Get("/organizations/{organization}/model-preferences", api.forkChatModelPreferences)
		orgModelPreferences.Put("/organizations/{organization}/model-preferences/{model}", api.putForkChatModelPreference)

		orgAgentDefinitions := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkAgentDefinitions),
			httpmw.ExtractOrganizationParam(api.Database),
		)
		const orgAgentDefinitionsPath = "/organizations/{organization}/agent-definitions"
		orgAgentDefinitions.Get(orgAgentDefinitionsPath, api.forkOrganizationAgentDefinitions)
		orgAgentDefinitions.Post(orgAgentDefinitionsPath, api.postForkOrganizationAgentDefinition)
		orgAgentDefinitions.Get(orgAgentDefinitionsPath+"/{agentDefinition}", api.forkOrganizationAgentDefinition)
		orgAgentDefinitions.Patch(orgAgentDefinitionsPath+"/{agentDefinition}", api.patchForkOrganizationAgentDefinition)
		orgAgentDefinitions.Delete(orgAgentDefinitionsPath+"/{agentDefinition}", api.deleteForkOrganizationAgentDefinition)
		orgAgentDefinitions.Get(orgAgentDefinitionsPath+"/{agentDefinition}/acl", api.forkOrganizationAgentDefinitionACL)
		orgAgentDefinitions.Get(orgAgentDefinitionsPath+"/{agentDefinition}/acl/available", api.forkOrganizationAgentDefinitionACLAvailable)
		orgAgentDefinitions.Patch(orgAgentDefinitionsPath+"/{agentDefinition}/acl", api.patchForkOrganizationAgentDefinitionACL)
		orgAgentDefinitions.Get("/organizations/{organization}/agent-types", api.forkAgentTypes)

		orgPluginPacks := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkPluginPacks),
			httpmw.ExtractOrganizationParam(api.Database),
		)
		orgPluginPacks.Get("/organizations/{organization}/plugin-pack-sources", api.forkPluginPackSources)
		orgPluginPacks.Put("/organizations/{organization}/plugin-pack-sources", api.updateForkPluginPackSources)
		const orgPluginPacksPath = "/organizations/{organization}/plugin-packs"
		orgPluginPacks.Get(orgPluginPacksPath, api.forkPluginPacks)
		orgPluginPacks.Post(orgPluginPacksPath, api.postForkPluginPack)
		orgPluginPacks.Get(orgPluginPacksPath+"/{pluginPack}", api.forkPluginPack)
		orgPluginPacks.Delete(orgPluginPacksPath+"/{pluginPack}", api.deleteForkPluginPack)
		orgPluginPacks.Post(orgPluginPacksPath+"/{pluginPack}/update", api.updateForkPluginPack)
		orgPluginPacks.Get("/organizations/{organization}/available-plugin-packs", api.forkAvailablePluginPacks)

		projectPluginPacks := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkPluginPacks),
			httpmw.ExtractOrganizationParam(api.Database),
			httpmw.ExtractChatProjectParam(api.Database),
		)
		const projectPluginPacksPath = "/organizations/{organization}/projects/{project}/plugin-packs"
		projectPluginPacks.Get(projectPluginPacksPath, api.forkProjectPluginPacks)
		projectPluginPacks.Put(projectPluginPacksPath+"/{pluginPack}", api.putForkProjectPluginPack)
		projectPluginPacks.Delete(projectPluginPacksPath+"/{pluginPack}", api.deleteForkProjectPluginPack)

		chatPluginPacks := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkPluginPacks),
			httpmw.ExtractChatParam(api.Database),
		)
		chatPluginPacks.Get("/{chat}/plugin-packs", api.forkChatPluginPacks)
		chatPluginPacks.Put("/{chat}/plugin-packs/{pluginPack}", api.putForkChatPluginPack)
		chatPluginPacks.Delete("/{chat}/plugin-packs/{pluginPack}", api.deleteForkChatPluginPack)
		chatPluginPacks.Get("/{chat}/excluded-plugin-packs", api.forkChatExcludedPluginPacks)
		chatPluginPacks.Put("/{chat}/excluded-plugin-packs/{pluginPack}", api.putForkChatExcludedPluginPack)
		chatPluginPacks.Delete("/{chat}/excluded-plugin-packs/{pluginPack}", api.deleteForkChatExcludedPluginPack)

		chatPinnedSkills := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkPinnedSkills),
			httpmw.ExtractChatParam(api.Database),
		)
		chatPinnedSkills.Get("/{chat}/pinned-skills", api.getChatPinnedSkills)
		chatPinnedSkills.Put("/{chat}/pinned-skills", api.putChatPinnedSkills)

		projectAgentDefinitions := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkAgentDefinitions),
			httpmw.ExtractOrganizationParam(api.Database),
			httpmw.ExtractChatProjectParam(api.Database),
		)
		const projectAgentDefinitionsPath = "/organizations/{organization}/projects/{project}/agent-definitions"
		projectAgentDefinitions.Get(projectAgentDefinitionsPath, api.forkProjectAgentDefinitions)
		projectAgentDefinitions.Post(projectAgentDefinitionsPath, api.postForkProjectAgentDefinition)
		projectAgentDefinitions.Get(projectAgentDefinitionsPath+"/{agentDefinition}", api.forkProjectAgentDefinition)
		projectAgentDefinitions.Patch(projectAgentDefinitionsPath+"/{agentDefinition}", api.patchForkProjectAgentDefinition)
		projectAgentDefinitions.Delete(projectAgentDefinitionsPath+"/{agentDefinition}", api.deleteForkProjectAgentDefinition)

		userAgentDefinitions := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkAgentDefinitions),
			httpmw.ExtractOrganizationParam(api.Database),
			httpmw.ExtractOrganizationMemberParam(api.Database),
		)
		const userAgentDefinitionsPath = "/organizations/{organization}/members/{user}/agent-definitions"
		userAgentDefinitions.Get(userAgentDefinitionsPath, api.forkUserAgentDefinitions)
		userAgentDefinitions.Post(userAgentDefinitionsPath, api.postForkUserAgentDefinition)
		userAgentDefinitions.Get(userAgentDefinitionsPath+"/{agentDefinition}", api.forkUserAgentDefinition)
		userAgentDefinitions.Patch(userAgentDefinitionsPath+"/{agentDefinition}", api.patchForkUserAgentDefinition)
		userAgentDefinitions.Delete(userAgentDefinitionsPath+"/{agentDefinition}", api.deleteForkUserAgentDefinition)

		chatWorkflowRuns := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkWorkflows),
			httpmw.ExtractChatParam(api.Database),
		)
		chatWorkflowRuns.Get("/{chat}/workflow-runs", api.getChatWorkflowRuns)
		chatWorkflowRuns.Get("/{chat}/workflow-runs/{workflowrun}", api.getChatWorkflowRun)
		chatWorkflowRuns.Post("/{chat}/workflow-runs/{workflowrun}/stop", api.postStopChatWorkflowRun)

		userSavedWorkflows := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkWorkflows),
			httpmw.ExtractOrganizationParam(api.Database),
			httpmw.ExtractOrganizationMemberParam(api.Database),
		)
		const userSavedWorkflowsPath = "/organizations/{organization}/members/{user}/workflows"
		userSavedWorkflows.Get(userSavedWorkflowsPath, api.forkUserSavedWorkflows)
		userSavedWorkflows.Post(userSavedWorkflowsPath, api.postForkUserSavedWorkflow)
		userSavedWorkflows.Get(userSavedWorkflowsPath+"/{workflow}", api.forkUserSavedWorkflow)
		userSavedWorkflows.Patch(userSavedWorkflowsPath+"/{workflow}", api.patchForkUserSavedWorkflow)
		userSavedWorkflows.Delete(userSavedWorkflowsPath+"/{workflow}", api.deleteForkUserSavedWorkflow)
		userSavedWorkflows.Post(userSavedWorkflowsPath+"/{workflow}/share", api.postForkShareUserSavedWorkflow)

		orgSavedWorkflows := r.With(
			httpmw.RequireExperiment(api.Experiments, codersdk.ExperimentForkWorkflows),
			httpmw.ExtractOrganizationParam(api.Database),
		)
		const orgSavedWorkflowsPath = "/organizations/{organization}/workflows"
		orgSavedWorkflows.Get(orgSavedWorkflowsPath, api.forkOrganizationSavedWorkflows)
		orgSavedWorkflows.Post(orgSavedWorkflowsPath, api.postForkOrganizationSavedWorkflow)
		orgSavedWorkflows.Get(orgSavedWorkflowsPath+"/{workflow}", api.forkOrganizationSavedWorkflow)
		orgSavedWorkflows.Patch(orgSavedWorkflowsPath+"/{workflow}", api.patchForkOrganizationSavedWorkflow)
		orgSavedWorkflows.Delete(orgSavedWorkflowsPath+"/{workflow}", api.deleteForkOrganizationSavedWorkflow)
		orgSavedWorkflows.Get(orgSavedWorkflowsPath+"/{workflow}/acl", api.forkOrganizationSavedWorkflowACL)
		orgSavedWorkflows.Get(orgSavedWorkflowsPath+"/{workflow}/acl/available", api.forkOrganizationSavedWorkflowACLAvailable)
		orgSavedWorkflows.Patch(orgSavedWorkflowsPath+"/{workflow}/acl", api.patchForkOrganizationSavedWorkflowACL)
	})
}
