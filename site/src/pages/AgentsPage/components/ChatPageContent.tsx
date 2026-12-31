import { cn } from "cn";
import { Profiler, useEffect, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "react-query";
import type { UrlTransform } from "streamdown";
import { checkAuthorization } from "#/api/queries/authCheck";
import {
	chatPromptsQuery,
	organizationChatModelOverrides,
	refreshChatContext,
	userCompactionThresholds,
} from "#/api/queries/chats";
import { workspaces } from "#/api/queries/workspaces";
import type * as TypesGen from "#/api/typesGenerated";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { Button } from "#/components/Button/Button";
import { toast } from "#/components/Toaster/toast";
import { useAuthenticated } from "#/hooks/useAuthenticated";
import type { ModelSelectorOption } from "#/modules/aiModels/ModelSelector";
import { getWorkspaceAgents } from "#/utils/workspace";
import { useChatDraftAttachments } from "../hooks/useChatDraftAttachments";
import { chatWidthClass, useChatFullWidth } from "../hooks/useChatFullWidth";
import { useFileAttachments } from "../hooks/useFileAttachments";
import { useForkStoredFiles } from "../hooks/useForkStoredFiles";
import {
	isWorkspaceUploadInProgress,
	useWorkspaceFileUploads,
	type WorkspaceFileUpload,
} from "../hooks/useWorkspaceFileUploads";
import {
	getChatFileURL,
	isWorkspaceFileReferencePart,
} from "../utils/chatAttachments";
import { resolveChatCompactionThreshold } from "../utils/compactionTriggers";
import { getSafetyPause } from "../utils/forkSafetyPause";
import { storedUpload } from "../utils/forkStoredFiles";
import {
	getProviderForModelOption,
	providerInfoByIDFromDescriptors,
} from "../utils/modelOptions";
import { CHAT_SLASH_COMMANDS } from "../utils/slashCommands";
import {
	AgentChatInput,
	type ChatMessageInputRef,
	isUploadInProgress,
	type UploadState,
} from "./AgentChatInput";
import { AskUserQuestionDock } from "./AskUserQuestionDock";
import { deriveAskUserQuestionState } from "./ChatConversation/askUserQuestionState";
import { ConversationTimeline } from "./ChatConversation/ConversationTimeline";
import type { ChatDetailError } from "./ChatConversation/chatError";
import {
	getCompactDisabledReason,
	getLatestContextUsage,
} from "./ChatConversation/chatHelpers";
import {
	isActiveChatStatus,
	selectChatStatus,
	selectHasMoreMessages,
	selectHasStreamState,
	selectIsAwaitingFirstStreamChunk,
	selectMessagesByID,
	selectQueuedMessages,
	selectReconnectState,
	selectRetryState,
	selectShownError,
	selectStreamState,
	selectSubagentStatusOverrides,
	useChatMessages,
	useChatSelector,
	type useChatStore,
} from "./ChatConversation/chatStore";
import { withNestedTools } from "./ChatConversation/forkNestedTools";
import {
	LiveStreamTailContent,
	TerminalStatusRow,
} from "./ChatConversation/LiveStreamTail";
import {
	deriveLiveStatus,
	showsStreamOutput,
} from "./ChatConversation/liveStatusModel";
import { buildSubagentMaps } from "./ChatConversation/messageParsing";
import {
	buildStreamTools,
	excludeDurableCallResults,
} from "./ChatConversation/streamState";
import type { EditingTarget } from "./ChatConversation/types";
import { useForkStableMap } from "./ChatConversation/useForkStableMap";
import { useForkTranscript } from "./ChatConversation/useForkTranscript";
import { useOnRenderProfiler } from "./ChatConversation/useOnRenderProfiler";
import {
	ACPContext,
	buildACPSessionDescriptors,
} from "./ChatElements/tools/ACPContext";
import { isAsyncAnswerPrompt } from "./ChatElements/tools/asyncAnswer";
import { parseFamilyMessage } from "./ChatElements/tools/forkFamilyMessage";
import { useForkExperiment } from "./ChatElements/tools/forkToolUtils";
import type { SkillMetadata } from "./ChatMessageInput/SkillsTriggerMenu";
import { ChatMessageScroller } from "./ChatMessageScroller";
import type { AttachedWorkspaceInfo } from "./ChatToolBadges";
import { ForkDescendantQuestionDock } from "./ForkDescendantQuestionDock";
import { ForkNestedCallsAlert } from "./ForkNestedCallsAlert";
import { ForkSafetyPauseRow } from "./ForkSafetyPauseCard";
import { ForkWorkspaceRequestDock } from "./ForkWorkspaceRequestDock";
import { ReadOnlyChatComposer } from "./ReadOnlyChatComposer";
import { getWorkspaceOptionsWithLinkedWorkspace } from "./workspaceOptions";

type ChatStoreHandle = ReturnType<typeof useChatStore>["store"];

// A resolved chat with no context (unpinned) or no resources authoritatively
// has no workspace skills; only an unresolved chat leaves them unknown.
// Duplicate names keep the first resource to match read_skill resolution,
// which also collapses duplicates first-wins in resource order.
export const workspaceSkillsFromChat = (
	chat: TypesGen.Chat | undefined,
): SkillMetadata[] | undefined => {
	if (!chat) {
		return undefined;
	}
	const skills = new Map<string, SkillMetadata>();
	for (const resource of chat.context?.resources ?? []) {
		if (
			resource.kind !== "skill" ||
			resource.status !== "ok" ||
			skills.has(resource.skill_name ?? "")
		) {
			continue;
		}
		skills.set(resource.skill_name ?? "", {
			name: resource.skill_name ?? "",
			description: resource.skill_description ?? "",
		});
	}
	return [...skills.values()];
};

type ChatPageTimelineProps = {
	organizationId: string;
	store: ChatStoreHandle;
	// The chat record's status, which the timeline uses until the stream
	// reports one. Without a status the timeline renders the latest turn as
	// ended.
	recordStatus?: TypesGen.ChatStatus;
	chatFiles?: readonly TypesGen.ChatFileMetadata[];
	persistedError: ChatDetailError | undefined;
	hasMoreMessages: boolean;
	isFetchingMoreMessages: boolean;
	hasFetchMoreError: boolean;
	onFetchMoreMessages: () => void;
	onEditUserMessage?: (messageId: number) => void;
	editingMessageId?: number | null;
	onImplementPlan?: () => Promise<void> | void;
	onSendAskUserQuestionResponse?: (message: string) => Promise<void> | void;
	/** The viewer cannot act on this chat: it is archived, or another user's. */
	isReadOnly: boolean;
	urlTransform: UrlTransform;
	mcpServers: readonly TypesGen.MCPServerConfig[];
	footer?: React.ReactNode;
	/** Fork: the chat of the fork docks and of the safety pause. */
	chat?: Pick<TypesGen.Chat, "id" | "parent_chat_id"> &
		Partial<Pick<TypesGen.Chat, "archived" | "labels" | "last_error">>;
};

export const ChatPageTimeline: React.FC<ChatPageTimelineProps> = ({
	organizationId,
	store,
	recordStatus,
	chatFiles,
	persistedError,
	hasMoreMessages,
	isFetchingMoreMessages,
	hasFetchMoreError,
	onFetchMoreMessages,
	onEditUserMessage,
	editingMessageId,
	onImplementPlan,
	onSendAskUserQuestionResponse,
	isReadOnly,
	urlTransform,
	mcpServers,
	footer,
	chat,
}) => {
	const [chatFullWidth] = useChatFullWidth();
	const messagesByID = useChatSelector(store, selectMessagesByID);
	const chatStatus =
		useChatSelector(store, selectChatStatus) ?? recordStatus ?? null;
	const hasStream = useChatSelector(store, selectHasStreamState);
	const isAwaitingFirstStreamChunk = useChatSelector(
		store,
		selectIsAwaitingFirstStreamChunk,
	);
	const streamState = useChatSelector(store, selectStreamState);
	const shownError = useChatSelector(store, selectShownError);
	const retryState = useChatSelector(store, selectRetryState);
	const reconnectState = useChatSelector(store, selectReconnectState);
	const subagentStatusOverrides = useChatSelector(
		store,
		selectSubagentStatusOverrides,
	);
	const undeliveredQueuedMessages = useChatSelector(
		store,
		selectQueuedMessages,
	);
	const isChatCompleted = !hasStream;

	const liveStreamState =
		streamState && excludeDurableCallResults(streamState, messagesByID);
	const liveStatus = deriveLiveStatus({
		streamState: liveStreamState,
		retryState,
		reconnectState,
		streamError: shownError,
		persistedError: persistedError ?? null,
		isAwaitingFirstStreamChunk,
		chatStatus,
	});
	const safetyPause =
		chat && getSafetyPause(liveStatus, chatStatus, chat.last_error);
	const streamTools = buildStreamTools(
		liveStreamState?.toolCalls,
		liveStreamState?.toolResults,
	);

	const messages = useChatMessages(store);
	const { parsedMessages, ...forkNestedCalls } = useForkTranscript({
		chatId: chat?.id,
		chatStatus,
		messages,
		liveToolResults: streamState?.toolResults,
		mcpServers,
	});

	const forkSpawnFailures = useForkExperiment("fork-spawn-failures");
	const { titles, variants } = buildSubagentMaps(parsedMessages, {
		forkSpawnFailures,
	});
	const subagentTitles = useForkStableMap(titles);
	const subagentVariants = useForkStableMap(variants);
	const acpSessions = buildACPSessionDescriptors([
		...parsedMessages.flatMap(({ parsed }) => withNestedTools(parsed.tools)),
		...streamTools,
	]);
	const onRenderProfiler = useOnRenderProfiler();

	const questionState = deriveAskUserQuestionState(
		parsedMessages,
		showsStreamOutput(liveStatus) ? streamTools : [],
		undeliveredQueuedMessages,
	);
	const askUserQuestionState = {
		...questionState,
		responseTextByTool: useForkStableMap(questionState.responseTextByTool),
	};
	const dockedQuestion = isReadOnly
		? undefined
		: askUserQuestionState.openAsyncQuestion;
	const queuedAnswerText =
		dockedQuestion &&
		askUserQuestionState.responseTextByTool.get(dockedQuestion);

	return (
		<ACPContext value={acpSessions}>
			<Profiler id="AgentChat" onRender={onRenderProfiler}>
				<ChatMessageScroller
					hasTerminalError={liveStatus.phase === "failed"}
					hasMoreMessages={hasMoreMessages}
					isFetchingMoreMessages={isFetchingMoreMessages}
					hasFetchMoreError={hasFetchMoreError}
					hasTranscriptRows={parsedMessages.length > 0}
					onFetchMoreMessages={onFetchMoreMessages}
				>
					{/* VNC sessions for completed agents may already be
					   terminated, so inline desktop previews are disabled
					   via showDesktopPreviews={false} to avoid a perpetual
					   "disconnected" state. The MonitorIcon variant still
					   renders correctly. */}
					<ConversationTimeline
						hasMoreMessages={hasMoreMessages}
						chatStatus={chatStatus}
						organizationId={organizationId}
						parsedMessages={parsedMessages}
						chatFiles={chatFiles}
						streamState={liveStreamState}
						streamTools={streamTools}
						liveStatus={liveStatus}
						subagentStatusOverrides={subagentStatusOverrides}
						subagentTitles={subagentTitles}
						subagentVariants={subagentVariants}
						onEditUserMessage={onEditUserMessage}
						editingMessageId={editingMessageId}
						onImplementPlan={onImplementPlan}
						onSendAskUserQuestionResponse={onSendAskUserQuestionResponse}
						isChatCompleted={isChatCompleted}
						hasActiveStream={hasStream}
						isAwaitingFirstStreamChunk={isAwaitingFirstStreamChunk}
						askUserQuestionState={askUserQuestionState}
						urlTransform={urlTransform}
						mcpServers={mcpServers}
						showDesktopPreviews={false}
						dockedAskUserQuestion={
							queuedAnswerText === undefined ? dockedQuestion : undefined
						}
					/>
					{safetyPause !== liveStatus && (
						<TerminalStatusRow liveStatus={liveStatus} />
					)}
					{chat && safetyPause && (
						<ForkSafetyPauseRow
							chat={chat}
							pause={safetyPause}
							pausedAt={messages.at(-1)?.created_at}
							queuedMessages={undeliveredQueuedMessages}
							isReadOnly={isReadOnly}
							// As for a question, a history edit would delete the message.
							onSend={
								typeof editingMessageId === "number"
									? undefined
									: onSendAskUserQuestionResponse
							}
						/>
					)}
				</ChatMessageScroller>
				{/* The empty state sits outside the scroller content, which holds
			    transcript rows only. */}
				<div className="pr-[var(--chat-overview-reserve,0px)]">
					<div
						className={cn("mx-auto w-full px-4", chatWidthClass(chatFullWidth))}
					>
						<LiveStreamTailContent
							isTranscriptEmpty={parsedMessages.length === 0}
							liveStatus={liveStatus}
						/>
						{footer}
					</div>
				</div>
				{forkNestedCalls.hasFailed && (
					<ForkNestedCallsAlert
						error={forkNestedCalls.error}
						isRetrying={forkNestedCalls.isRetrying}
						onRetry={forkNestedCalls.onRetry}
					/>
				)}
				{chat && (
					<ForkWorkspaceRequestDock
						chat={chat}
						chatStatus={chatStatus}
						isReadOnly={isReadOnly}
						// As for the question below, a history edit would delete the
						// answer, and an approval would keep its workspace.
						canAnswer={
							onSendAskUserQuestionResponse !== undefined &&
							typeof editingMessageId !== "number"
						}
					/>
				)}
				{dockedQuestion && (
					<AskUserQuestionDock
						question={dockedQuestion}
						queuedAnswerText={queuedAnswerText}
						// Saving a history edit clears the queue and deletes every
						// message after the edited one, so an answer sent meanwhile
						// would be lost.
						onSubmitAnswer={
							typeof editingMessageId === "number"
								? undefined
								: onSendAskUserQuestionResponse
						}
					/>
				)}
				{(!dockedQuestion || queuedAnswerText !== undefined) && chat && (
					<ForkDescendantQuestionDock
						chat={chat}
						isReadOnly={isReadOnly}
						// The page withholds the root answer handler while the chat
						// cannot take a turn, for example without the AI Gateway.
						canAnswer={onSendAskUserQuestionResponse !== undefined}
					/>
				)}
			</Profiler>
		</ACPContext>
	);
};

export type PendingAttachment = {
	fileId: string;
	mediaType: string;
	name?: string;
	storedFileSize?: number;
};

export type PendingWorkspaceUpload = {
	path: string;
	name: string;
	size: number;
	mediaType: string;
	// The workspace whose filesystem holds the bytes, echoed back to
	// the server which rejects references from a stale binding.
	workspaceId: string;
};

export type SendChatMessageOptions = {
	message: string;
	attachments?: readonly PendingAttachment[];
	workspaceUploads?: readonly PendingWorkspaceUpload[];
	busyBehavior?: TypesGen.ChatBusyBehavior;
	/** Fork #604: optional MCP servers to leave out of the turn. */
	forkSkipMCPServerIds?: readonly string[];
};

// Converts the edited message's workspace file references uploaded to
// the bound workspace into already-uploaded entries.
const getPreservedWorkspaceUploads = (
	blocks: readonly TypesGen.ChatMessagePart[],
	workspaceId: string,
): readonly WorkspaceFileUpload[] => {
	return blocks
		.filter(isWorkspaceFileReferencePart)
		.filter((part) => part.workspace_file_workspace_id === workspaceId)
		.map((part, i): WorkspaceFileUpload => {
			const mediaType =
				part.workspace_file_media_type || "application/octet-stream";

			return {
				id: `preserved-${i}-${part.workspace_file_path}`,
				file: new File([], part.workspace_file_name, { type: mediaType }),
				status: "uploaded",
				response: {
					path: part.workspace_file_path,
					name: part.workspace_file_name,
					size: part.workspace_file_size,
					media_type: mediaType,
					workspace_id: part.workspace_file_workspace_id,
				},
			};
		});
};

type ChatPageInputProps = {
	chat: TypesGen.Chat;
	store: ChatStoreHandle;
	modelCatalog: TypesGen.OrganizationChatModelsResponse | undefined;
	onSend: (options: SendChatMessageOptions) => Promise<void> | void;
	onDeleteQueuedMessage: (id: number) => Promise<void>;
	onPromoteQueuedMessage: (id: number) => Promise<void>;
	onEditQueuedMessage?: (id: number) => void;
	onEndQueuedMessageEdit?: (id: number) => Promise<void>;
	onInterrupt: () => void;
	compaction: {
		onCompact: () => void;
		isButtonPending: boolean;
	};
	isInputDisabled: boolean;
	isReadOnly: boolean;
	isSubmissionPending: boolean;
	isInterruptPending: boolean;
	hasModelOptions: boolean;
	selectedModel: string;
	onModelChange: (modelID: string) => void;
	modelOptions: readonly ModelSelectorOption[];
	modelSelectorPlaceholder: string;
	modelSelectorHelp?: React.ReactNode;
	reasoningEffort?: string;
	onReasoningEffortChange: (value: string) => void;
	canConfigureAgentSetup: boolean;
	providerCount?: number;
	modelCount?: number;
	unsupportedProviderNames: readonly string[];
	aiGatewayDisabled?: boolean;
	onPlanModeToggle: (enabled: boolean) => void;
	isModelCatalogLoading: boolean;
	// Imperative editor handle plus the one-time initial draft,
	// owned by the conversation component.
	inputRef: React.RefObject<ChatMessageInputRef | null>;
	initialValue: string;
	initialEditorState?: string;
	remountKey: number;
	onContentChange: (
		content: string,
		serializedEditorState: string,
		hasFileReferences: boolean,
	) => void;
	editingTarget: EditingTarget | null;
	queuedMessageUnderEditID: number | null;
	onCancelEdit: () => void;
	// File parts from the message being edited, converted to
	// File objects and pre-populated into attachments.
	editingFileBlocks: readonly TypesGen.ChatMessagePart[];
	// MCP server picker state.
	mcpServers: readonly TypesGen.MCPServerConfig[];
	selectedMCPServerIds: readonly string[];
	onMCPSelectionChange: (ids: string[]) => void;
	onWorkspaceChange?: (workspaceId: string | null) => void;
	isWorkspaceLoading: boolean;
	workspace?: TypesGen.Workspace;
	workspaceAgent?: TypesGen.WorkspaceAgent;
	attachedWorkspace?: AttachedWorkspaceInfo;
	folder?: string;
};

const useChatCompactionProps = ({
	chat,
	modelCatalog,
	store,
	chatStatus,
	isSubmissionPending,
	hasStreamState,
	isInputDisabled,
	isEditing,
	onCompact,
	messages,
}: Pick<
	ChatPageInputProps,
	"chat" | "modelCatalog" | "store" | "isInputDisabled" | "isSubmissionPending"
> & {
	onCompact: () => void;
	chatStatus: TypesGen.ChatStatus;
	hasStreamState: boolean;
	isEditing: boolean;
	messages: readonly TypesGen.ChatMessage[];
}) => {
	const thresholdsQuery = useQuery(userCompactionThresholds());
	const modelOverridesQuery = useQuery(
		organizationChatModelOverrides(chat.organization_id),
	);
	const compactionThreshold = modelOverridesQuery.isPending
		? undefined
		: resolveChatCompactionThreshold(
				chat.last_model_config_id,
				thresholdsQuery.data?.thresholds,
				modelCatalog?.models,
				providerInfoByIDFromDescriptors(modelCatalog?.providers),
				modelOverridesQuery,
			);
	const hasMoreMessages = useChatSelector(store, selectHasMoreMessages);
	if (isInputDisabled || isEditing) {
		return { compactionThreshold };
	}
	return {
		compactionThreshold,
		onCompact,
		compactDisabledReason: getCompactDisabledReason({
			chatStatus,
			isBusy: isSubmissionPending || hasStreamState,
			messages,
			hasMoreMessages,
		}),
	};
};

export const ChatPageInput: React.FC<ChatPageInputProps> = ({
	chat,
	store,
	modelCatalog,
	onSend,
	onDeleteQueuedMessage,
	onPromoteQueuedMessage,
	onEditQueuedMessage,
	onEndQueuedMessageEdit,
	onInterrupt,
	compaction,
	isInputDisabled,
	isReadOnly,
	isSubmissionPending,
	isInterruptPending,
	hasModelOptions,
	selectedModel,
	onModelChange,
	modelOptions,
	modelSelectorPlaceholder,
	modelSelectorHelp,
	reasoningEffort,
	onReasoningEffortChange,
	canConfigureAgentSetup,
	providerCount,
	modelCount,
	unsupportedProviderNames,
	aiGatewayDisabled,
	onPlanModeToggle,
	isModelCatalogLoading,
	inputRef,
	initialValue,
	initialEditorState,
	remountKey,
	onContentChange,
	editingTarget,
	queuedMessageUnderEditID,
	onCancelEdit,
	editingFileBlocks,
	mcpServers,
	selectedMCPServerIds,
	onMCPSelectionChange,
	onWorkspaceChange,
	isWorkspaceLoading,
	workspace,
	workspaceAgent,
	attachedWorkspace,
	folder,
}) => {
	const { user: currentUser } = useAuthenticated();
	const queuedMessages = useChatSelector(store, selectQueuedMessages);
	const chatAuthorizationQuery = useQuery({
		...checkAuthorization({
			checks: {
				canUpdateChat: {
					object: {
						resource_type: "chat",
						owner_id: chat.owner_id,
						organization_id: chat.organization_id,
					},
					action: "update",
				},
			},
		}),
		enabled: queuedMessages.length > 0,
	});
	const canUpdateChatQueue =
		Boolean(chatAuthorizationQuery.data?.canUpdateChat) &&
		currentUser.id === chat.owner_id &&
		!chat.archived;
	const organizationId = chat.organization_id;
	const chatId = chat.id;
	const planModeEnabled = chat.plan_mode === "plan";
	const selectedWorkspaceId = chat.workspace_id ?? null;
	const workspaceSkills = workspaceSkillsFromChat(chat);
	const workspacesQuery = useQuery(workspaces({ q: "owner:me", limit: 0 }));
	const workspaceOptions = getWorkspaceOptionsWithLinkedWorkspace(
		// Chats can't use a workspace whose template the user can't read.
		(workspacesQuery.data?.workspaces ?? []).filter((w) => w.template_loaded),
		workspace,
		currentUser.id,
	);
	const hasStreamState = useChatSelector(store, selectHasStreamState);
	// The chat record's status stands in until the stream reports one.
	const chatStatus = useChatSelector(store, selectChatStatus) ?? chat.status;

	const messages = useChatMessages(store);
	// Source the composer's prompt-history cycle from the dedicated /prompts endpoint.
	const { data: promptsData } = useQuery(chatPromptsQuery(chatId));
	// Sending an async answer again would answer its call again. A family
	// message was never typed by the user, so it is filtered the same way.
	const userPromptHistory: readonly string[] =
		promptsData?.prompts
			.map((prompt) => prompt.text)
			.filter(
				(text) =>
					!isAsyncAnswerPrompt(text) && parseFamilyMessage(text) === undefined,
			) ?? [];

	const isEditing = editingTarget !== null;
	const { compactionThreshold, ...compactAction } = useChatCompactionProps({
		chat,
		modelCatalog,
		store,
		chatStatus,
		isSubmissionPending,
		hasStreamState,
		isInputDisabled,
		isEditing,
		onCompact: compaction.onCompact,
		messages,
	});
	const model = modelOptions.find((option) => option.id === selectedModel);
	const latestContextUsage = {
		...getLatestContextUsage(messages, model?.contextLimit),
		compactionThreshold,
		context: chat.context,
	};
	const queryClient = useQueryClient();
	const refreshContextMutation = useMutation(
		refreshChatContext(queryClient, chatId),
	);
	const handleRefreshContext = () =>
		refreshContextMutation.mutate(undefined, {
			onSuccess: () => toast.success("Context refreshed."),
			onError: () => toast.error("Failed to refresh context."),
		});
	const storedFiles = useForkStoredFiles();
	const composeAttachments = useChatDraftAttachments(organizationId, chatId, {
		provider: getProviderForModelOption(modelOptions, selectedModel),
		storedFiles,
	});
	// Scope on the chat's bound workspace ID (known with the chat
	// record) rather than the async-loaded workspace object, so a
	// rebind resets immediately and query resolution never does.
	const composeWorkspaceUploads = useWorkspaceFileUploads(
		chatId,
		selectedWorkspaceId ?? undefined,
		{ persist: true },
	);
	const editWorkspaceUploads = useWorkspaceFileUploads(
		chatId,
		selectedWorkspaceId ?? undefined,
	);
	// Preserved references the user removed for the current edit.
	const [removedPreservedUploads, setRemovedPreservedUploads] = useState<{
		blocks: readonly TypesGen.ChatMessagePart[];
		ids: readonly string[];
	} | null>(null);
	const editAttachments = useFileAttachments(organizationId, {
		provider: getProviderForModelOption(modelOptions, selectedModel),
		storedFiles,
	});
	const {
		setAttachments: setEditAttachments,
		setPreviewUrls: setEditPreviewUrls,
		setUploadStates: setEditUploadStates,
		resetAttachments: resetEditAttachments,
	} = editAttachments;
	const keepsStoredFiles = storedFiles !== undefined;
	const wasEditingRef = useRef(isEditing);
	const modeAttachments = isEditing ? editAttachments : composeAttachments;
	const {
		attachments,
		textContents,
		uploadStates,
		previewUrls,
		handleAttach,
		handleRemoveAttachment,
		startUpload,
	} = modeAttachments;

	// Edit attachments are scoped to the chat being edited, not the compose
	// draft. Clear them when navigation changes the chat scope.
	const editScopeRef = useRef({ organizationId, chatId });

	const { reset: resetEditWorkspaceUploads } = editWorkspaceUploads;

	useEffect(() => {
		const previous = editScopeRef.current;
		const scopeChanged =
			previous.organizationId !== organizationId || previous.chatId !== chatId;
		editScopeRef.current = { organizationId, chatId };
		if (scopeChanged) {
			resetEditAttachments();
		}
	}, [organizationId, chatId, resetEditAttachments]);

	// Pre-populate the edit bucket from existing file blocks only
	// while explicitly editing a message.
	useEffect(() => {
		if (!isEditing) {
			return;
		}
		if (editingFileBlocks.length === 0) {
			setEditAttachments([]);
			setEditUploadStates(new Map());
			setEditPreviewUrls(new Map());
			return;
		}
		const fileBlocks = editingFileBlocks.filter(
			(b): b is TypesGen.ChatFilePart =>
				b.type === "file" &&
				// Fork: the server refuses one while the experiment is off.
				(keepsStoredFiles || b.stored_file_size === undefined),
		);
		const files = fileBlocks.map((block, i) => {
			const mt = block.media_type;
			const ext = mt === "text/plain" ? "txt" : (mt.split("/")[1] ?? "png");
			const name =
				block.stored_file_size === undefined ? undefined : block.name;
			// Empty File used as a Map key only, its content is never
			// read because the existing file_id is reused at send time.
			return new File([], name ?? `attachment-${i}.${ext}`, { type: mt });
		});
		setEditAttachments(files);
		setEditPreviewUrls(
			new Map(
				files.map((f, i) => [f, getChatFileURL(fileBlocks[i].file_id ?? "")]),
			),
		);
		const newUploadStates = new Map<File, UploadState>();
		for (const [i, file] of files.entries()) {
			const block = fileBlocks[i];
			if (block.file_id) {
				newUploadStates.set(file, {
					status: "uploaded",
					fileId: block.file_id,
					...storedUpload(block.stored_file_size),
				});
			}
		}
		setEditUploadStates(newUploadStates);
	}, [
		isEditing,
		keepsStoredFiles,
		editingFileBlocks,
		setEditAttachments,
		setEditPreviewUrls,
		setEditUploadStates,
	]);

	// Keep file references from the edited message that belong to the bound
	// workspace, excluding any the user removed during this edit.
	let removedPreservedIds: readonly string[] = [];
	if (removedPreservedUploads?.blocks === editingFileBlocks) {
		removedPreservedIds = removedPreservedUploads.ids;
	}

	let preservedWorkspaceUploads: readonly WorkspaceFileUpload[] = [];
	if (isEditing && selectedWorkspaceId !== null) {
		preservedWorkspaceUploads = getPreservedWorkspaceUploads(
			editingFileBlocks,
			selectedWorkspaceId,
		).filter((upload) => !removedPreservedIds.includes(upload.id));
	}

	// Uploads added while editing one message are dropped when another
	// message is edited. A failed edit restores the same blocks, so its
	// uploads survive for retry.
	const editUploadsBlocksRef = useRef(editingFileBlocks);
	useEffect(() => {
		if (!isEditing || editUploadsBlocksRef.current === editingFileBlocks) {
			return;
		}

		editUploadsBlocksRef.current = editingFileBlocks;
		resetEditWorkspaceUploads();
	}, [isEditing, editingFileBlocks, resetEditWorkspaceUploads]);

	// Exiting edit mode should only clear the edit bucket. Compose draft
	// attachments must survive canceling or completing an edit.
	useEffect(() => {
		if (isEditing) {
			wasEditingRef.current = true;
			return;
		}
		if (!wasEditingRef.current) {
			return;
		}
		// History edits clear isEditing before the edit mutation
		// settles and restore it on failure. Defer cleanup until the
		// submission resolves so a failed edit keeps its uploads and
		// attachments for retry.
		if (isSubmissionPending) {
			return;
		}
		wasEditingRef.current = false;
		resetEditAttachments();
		resetEditWorkspaceUploads();
	}, [
		isEditing,
		isSubmissionPending,
		resetEditAttachments,
		resetEditWorkspaceUploads,
	]);

	const isStreaming = hasStreamState || isActiveChatStatus(chatStatus);

	// The workspace upload affordance requires an existing chat bound
	// to a workspace whose agent is connected; the agent writes the
	// bytes into its home directory. A freshly attached or rebound
	// workspace has no bound agent until the next generation, and the
	// upload handler then selects one itself, so any connected root
	// agent qualifies in that case (mirrors the new-chat page).
	const uploadAgentConnected = workspaceAgent
		? workspaceAgent.status === "connected"
		: workspace !== undefined &&
			getWorkspaceAgents(workspace).some(
				(agent) => !agent.parent_id && agent.status === "connected",
			);
	const canUploadWorkspaceFiles = Boolean(
		chatId && workspace && uploadAgentConnected,
	);
	const modeWorkspaceUploads = isEditing
		? editWorkspaceUploads
		: composeWorkspaceUploads;
	// The attachments of a send in flight. Until the send settles, the composer
	// hides them and all workspace uploads, and shows attachments added since.
	// An edit sets none, because the composer shows the compose draft during it.
	const [submittedAttachments, setSubmittedAttachments] = useState<
		readonly File[] | null
	>(null);
	const visibleWorkspaceUploads = isEditing
		? [...preservedWorkspaceUploads, ...editWorkspaceUploads.uploads]
		: composeWorkspaceUploads.uploads;
	const handleRemoveWorkspaceUpload = (id: string) => {
		if (
			isEditing &&
			preservedWorkspaceUploads.some((upload) => upload.id === id)
		) {
			setRemovedPreservedUploads({
				blocks: editingFileBlocks,
				ids: [...removedPreservedIds, id],
			});
			return;
		}
		modeWorkspaceUploads.remove(id);
	};

	const inputElement = isReadOnly ? (
		<ReadOnlyChatComposer
			chat={chat}
			model={model}
			modelSelectorPlaceholder={modelSelectorPlaceholder}
			isModelCatalogLoading={isModelCatalogLoading}
			contextUsage={latestContextUsage}
			onRefreshContext={handleRefreshContext}
			isRefreshingContext={refreshContextMutation.isPending}
			queuedMessages={queuedMessages}
			queuedMessageUnderEditID={queuedMessageUnderEditID}
			isChatPaused={chatStatus === "paused"}
			mcpServers={mcpServers}
			selectedMCPServerIds={selectedMCPServerIds}
			workspace={workspace}
			workspaceAgent={workspaceAgent}
			attachedWorkspace={attachedWorkspace}
			selectedWorkspace={workspaceOptions.find(
				(workspace) => workspace.id === selectedWorkspaceId,
			)}
			folder={folder}
			canConfigureAgentSetup={canConfigureAgentSetup}
			providerCount={providerCount}
			modelCount={modelCount}
			unsupportedProviderNames={unsupportedProviderNames}
			aiGatewayDisabled={aiGatewayDisabled}
		/>
	) : (
		<AgentChatInput
			onSend={(message, busyBehavior, forkSkipMCPServerIds) => {
				void (async () => {
					const hasActiveUploads =
						attachments.some((file) =>
							isUploadInProgress(uploadStates.get(file)),
						) || visibleWorkspaceUploads.some(isWorkspaceUploadInProgress);
					if (hasActiveUploads) {
						toast.warning("Wait for file uploads to finish before sending.");
						return;
					}
					// Collect uploaded attachment metadata for the optimistic
					// transcript builder while keeping the server payload
					// shape unchanged downstream.
					const pendingAttachments: PendingAttachment[] = [];
					let skippedErrors = 0;
					for (const file of attachments) {
						const state = uploadStates.get(file);
						if (state?.status === "error") {
							skippedErrors++;
							continue;
						}
						if (state?.status === "uploaded" && state.fileId) {
							pendingAttachments.push({
								fileId: state.fileId,
								mediaType: file.type || "application/octet-stream",
								...(state.fork?.storedFileSize !== undefined && {
									name: file.name,
									storedFileSize: state.fork.storedFileSize,
								}),
							});
						}
					}
					const pendingWorkspaceUploads: PendingWorkspaceUpload[] = [];
					let skippedWorkspaceErrors = 0;
					for (const upload of visibleWorkspaceUploads) {
						if (upload.status === "error") {
							skippedWorkspaceErrors++;
							continue;
						}
						if (upload.status === "uploaded" && upload.response) {
							pendingWorkspaceUploads.push({
								path: upload.response.path,
								name: upload.response.name,
								size: upload.response.size,
								mediaType: upload.response.media_type,
								workspaceId: upload.response.workspace_id,
							});
						}
					}
					if (skippedErrors > 0) {
						toast.warning(
							`${skippedErrors} attachment${skippedErrors > 1 ? "s" : ""} could not be sent (upload failed)`,
						);
					}
					if (skippedWorkspaceErrors > 0) {
						toast.warning(
							`${skippedWorkspaceErrors} workspace file${skippedWorkspaceErrors > 1 ? "s" : ""} could not be sent (upload failed)`,
						);
					}
					const attachmentsArg =
						pendingAttachments.length > 0 ? pendingAttachments : undefined;
					const workspaceUploadsArg =
						pendingWorkspaceUploads.length > 0
							? pendingWorkspaceUploads
							: undefined;
					setSubmittedAttachments(isEditing ? null : attachments);
					try {
						await onSend({
							message,
							attachments: attachmentsArg,
							workspaceUploads: workspaceUploadsArg,
							busyBehavior,
							forkSkipMCPServerIds,
						});
					} catch {
						// Attachments preserved for retry on failure.
						setSubmittedAttachments(null);
						return;
					}
					setSubmittedAttachments(null);
					if (isEditing) {
						editAttachments.resetAttachments();
						resetEditWorkspaceUploads();
					} else {
						for (const file of attachments) {
							composeAttachments.handleRemoveAttachment(file);
						}
						composeWorkspaceUploads.reset();
					}
				})();
			}}
			attachments={
				submittedAttachments
					? attachments.filter((file) => !submittedAttachments.includes(file))
					: attachments
			}
			onAttach={handleAttach}
			onRemoveAttachment={handleRemoveAttachment}
			onRetryAttachment={startUpload}
			uploadStates={uploadStates}
			previewUrls={previewUrls}
			textContents={textContents}
			workspaceUploads={{
				uploads: submittedAttachments ? [] : visibleWorkspaceUploads,
				onAttach: canUploadWorkspaceFiles
					? modeWorkspaceUploads.attach
					: undefined,
				onRemove: handleRemoveWorkspaceUpload,
			}}
			inputRef={inputRef}
			initialValue={initialValue}
			initialEditorState={initialEditorState}
			remountKey={remountKey}
			onContentChange={onContentChange}
			queuedMessages={queuedMessages}
			onDeleteQueuedMessage={
				canUpdateChatQueue ? onDeleteQueuedMessage : undefined
			}
			onPromoteQueuedMessage={
				canUpdateChatQueue ? onPromoteQueuedMessage : undefined
			}
			onEditQueuedMessage={onEditQueuedMessage}
			onEndQueuedMessageEdit={onEndQueuedMessageEdit}
			isChatPaused={chatStatus === "paused"}
			queuedMessageUnderEditID={queuedMessageUnderEditID}
			composerQueuedMessageID={
				editingTarget?.kind === "queued" ? editingTarget.id : null
			}
			editingKind={editingTarget?.kind}
			onCancelEdit={onCancelEdit}
			userPromptHistory={userPromptHistory}
			isDisabled={isInputDisabled}
			isLoading={isSubmissionPending}
			showSendSpinner={isSubmissionPending && !compaction.isButtonPending}
			isStreaming={isStreaming}
			onInterrupt={onInterrupt}
			isInterruptPending={isInterruptPending || chatStatus === "interrupting"}
			contextUsage={latestContextUsage}
			contextActions={{
				onRefreshContext: handleRefreshContext,
				isRefreshingContext: refreshContextMutation.isPending,
				...compactAction,
			}}
			hasModelOptions={hasModelOptions}
			selectedModel={selectedModel}
			onModelChange={onModelChange}
			modelOptions={modelOptions}
			modelSelectorPlaceholder={modelSelectorPlaceholder}
			reasoningEffort={reasoningEffort}
			onReasoningEffortChange={onReasoningEffortChange}
			planModeEnabled={planModeEnabled}
			onPlanModeToggle={onPlanModeToggle}
			isModelCatalogLoading={isModelCatalogLoading}
			workspaceOptions={workspaceOptions}
			chatOrganizationId={organizationId}
			chatProjectId={chat.project_id}
			showProjectActions
			selectedWorkspaceId={selectedWorkspaceId}
			onWorkspaceChange={onWorkspaceChange}
			isWorkspaceLoading={workspacesQuery.isLoading || isWorkspaceLoading}
			mcpServers={mcpServers}
			selectedMCPServerIds={selectedMCPServerIds}
			onMCPSelectionChange={onMCPSelectionChange}
			workspaceSkills={workspaceSkills}
			workspace={workspace}
			workspaceAgent={workspaceAgent}
			chatId={chatId}
			attachedWorkspace={attachedWorkspace}
			folder={folder}
			canConfigureAgentSetup={canConfigureAgentSetup}
			providerCount={providerCount}
			modelCount={modelCount}
			unsupportedProviderNames={unsupportedProviderNames}
			aiGatewayDisabled={aiGatewayDisabled}
			// Commands act on the whole chat, so they only make sense
			// for new sends: hide them while editing a history message.
			slashCommands={isEditing ? undefined : CHAT_SLASH_COMMANDS}
		/>
	);

	const queueAuthorizationError =
		queuedMessages.length > 0 ? chatAuthorizationQuery.error : null;

	return (
		<div>
			{queueAuthorizationError && (
				<ErrorAlert
					error={queueAuthorizationError}
					showDebugDetail={false}
					className="mb-2"
					actions={
						<Button
							variant="outline"
							size="sm"
							disabled={chatAuthorizationQuery.isFetching}
							onClick={() => void chatAuthorizationQuery.refetch()}
						>
							Retry queue permissions
						</Button>
					}
				/>
			)}
			{inputElement}
			{modelSelectorHelp && (
				<div className="px-3 pt-1 text-2xs text-content-secondary">
					{modelSelectorHelp}
				</div>
			)}
		</div>
	);
};
