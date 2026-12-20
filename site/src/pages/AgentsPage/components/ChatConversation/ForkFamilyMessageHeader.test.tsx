import { renderHook, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createMemoryRouter, RouterProvider } from "react-router";
import { defaultUrlTransform } from "streamdown";
import { describe, expect, it, vi } from "vitest";
import type { ChatMessage, Experiment } from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import {
	MockFamilyMessage,
	MockFamilyMessageSenderId,
} from "#/testHelpers/forkFamilyMessages";
import {
	MockAgentFamilyMessage,
	MockAgentOriginAnswer,
	MockEnvelopeLookalike,
	MockLegacyAnswer,
	MockMixedOriginAnswer,
	MockUnknownOriginAnswer,
} from "#/testHelpers/forkVersionedParts";
import { renderComponent } from "#/testHelpers/renderHelpers";
import { getAsyncAnswerPrefix } from "../ChatElements/tools/asyncAnswer";
import { useForkFamilyMessage } from "./ForkFamilyMessageHeader";
import {
	deriveMessageDisplayState,
	type UserInlineRenderBlock,
} from "./messageHelpers";
import { parseMessageContent } from "./messageParsing";
import { UserMessageContent } from "./UserMessageContent";

const WithExperiments: React.FC<
	React.PropsWithChildren<{ experiments: Experiment[] }>
> = ({ children, experiments }) => (
	<DashboardContext.Provider
		value={{
			entitlements: MockEntitlements,
			experiments,
			appearance: MockAppearanceConfig,
			buildInfo: MockBuildInfo,
			organizations: [MockDefaultOrganization],
			showOrganizations: false,
			canViewOrganizationSettings: false,
		}}
	>
		{children}
	</DashboardContext.Provider>
);

const WithFamilyMessages: React.FC<React.PropsWithChildren> = ({
	children,
}) => (
	<WithExperiments experiments={["fork-family-messages"]}>
		{children}
	</WithExperiments>
);

describe("UserMessageContent family messages", () => {
	it("opens the sender chat from a family message's header", async () => {
		const parsed = parseMessageContent(MockFamilyMessage.content);
		const router = createMemoryRouter(
			[
				{
					path: "/agents/:agentId",
					element: (
						<UserMessageContent
							displayState={deriveMessageDisplayState({
								message: MockFamilyMessage,
								parsed,
								hideActions: false,
								hasActiveStream: false,
								isAwaitingFirstStreamChunk: false,
							})}
							markdown={parsed.markdown}
							isEditing={false}
							onImageClick={vi.fn()}
							onTextFileClick={vi.fn()}
							urlTransform={defaultUrlTransform}
						/>
					),
				},
			],
			{ initialEntries: ["/agents/recipient-chat"] },
		);
		renderComponent(
			<WithFamilyMessages>
				<RouterProvider router={router} />
			</WithFamilyMessages>,
		);

		await userEvent.click(screen.getByRole("link", { name: "Review the API" }));

		expect(router.state.location.pathname).toBe(
			`/agents/${MockFamilyMessageSenderId}`,
		);
	});

	it("does not read a family message body as an async answer", () => {
		const body = `${getAsyncAnswerPrefix("question")}Backend first.`;
		const splitAsyncAnswer = vi.fn();
		const { result } = renderHook(
			() =>
				useForkFamilyMessage(
					[
						{
							type: "response",
							text: `<agent-message from_chat_id="${MockFamilyMessageSenderId}" from_title="Sender">\nPreamble.\n\n${body}\n</agent-message>`,
						},
					],
					splitAsyncAnswer,
					{ origin: undefined },
				),
			{ wrapper: WithFamilyMessages },
		);

		expect(splitAsyncAnswer).not.toHaveBeenCalled();
		expect(result.current.isAsyncAnswer).toBe(false);
		expect(result.current.blocks).toEqual([{ type: "response", text: body }]);
	});
});

// Reads a message the way UserMessageContent does and reports whether its
// text would be split as an answer or shown as a family message.
const readUserMessage = (
	message: ChatMessage,
	experiments: Experiment[] = ["fork-family-messages"],
) => {
	const displayState = deriveMessageDisplayState({
		message,
		parsed: parseMessageContent(message.content),
		hideActions: false,
		hasActiveStream: false,
		isAwaitingFirstStreamChunk: false,
	});
	const splitAsyncAnswer = vi.fn(
		(blocks: readonly UserInlineRenderBlock[]) => ({
			isAsyncAnswer: true,
			blocks,
		}),
	);
	const { result } = renderHook(
		() =>
			useForkFamilyMessage(
				displayState.userInlineContent,
				splitAsyncAnswer,
				displayState.forkParts,
			),
		{
			wrapper: ({ children }) => (
				<WithExperiments experiments={experiments}>{children}</WithExperiments>
			),
		},
	);
	return { result: result.current, splitAsyncAnswer, displayState };
};

describe("useForkFamilyMessage part origins", () => {
	it("reads a legacy answer as before", () => {
		const { result, splitAsyncAnswer } = readUserMessage(MockLegacyAnswer);

		expect(splitAsyncAnswer).toHaveBeenCalledOnce();
		expect(result.isAsyncAnswer).toBe(true);
	});

	it.each([
		["an agent", MockAgentOriginAnswer],
		["an unknown origin", MockUnknownOriginAnswer],
		["a user and an integration", MockMixedOriginAnswer],
	])("does not read text from %s as an answer", (_, message) => {
		const { result, splitAsyncAnswer, displayState } = readUserMessage(message);

		expect(splitAsyncAnswer).not.toHaveBeenCalled();
		expect(result.isAsyncAnswer).toBe(false);
		expect(result.familyMessage).toBeUndefined();
		expect(result.blocks).toEqual(displayState.userInlineContent);
	});

	it("keeps user text that looks like a family envelope as text", () => {
		const { result, displayState } = readUserMessage(MockEnvelopeLookalike);

		expect(result.familyMessage).toBeUndefined();
		expect(result.blocks).toEqual(displayState.userInlineContent);
		expect(displayState.copyText).toMatch(/^<agent-message from_chat_id=/);
	});

	it("still reads a family message that an agent sent", () => {
		const { result, displayState } = readUserMessage(MockAgentFamilyMessage);

		expect(result.familyMessage).toEqual({
			fromChatId: MockFamilyMessageSenderId,
			fromTitle: "Review the API",
			body: expect.any(String),
		});
		expect(result.isAsyncAnswer).toBe(false);
		expect(displayState.copyText).toBe(result.familyMessage?.body);
	});

	it("reads no family message with the experiment off", () => {
		const { result } = readUserMessage(MockAgentFamilyMessage, []);

		expect(result.familyMessage).toBeUndefined();
	});
});
