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
	MockAgentOriginAnswer,
	MockEnvelopeLookalike,
	MockLegacyAnswer,
	MockUnknownOriginAnswer,
	versionedMessage,
} from "#/testHelpers/forkVersionedParts";
import { renderComponent } from "#/testHelpers/renderHelpers";
import { getAsyncAnswerPrefix } from "../ChatElements/tools/asyncAnswer";
import { useForkFamilyMessage } from "./ForkFamilyMessageHeader";
import { deriveMessageDisplayState } from "./messageHelpers";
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

const renderUserMessage = (
	message: ChatMessage,
	experiments: Experiment[] = ["fork-family-messages"],
) => {
	const parsed = parseMessageContent(message.content);
	const router = createMemoryRouter(
		[
			{
				path: "/agents/:agentId",
				element: (
					<UserMessageContent
						displayState={deriveMessageDisplayState({
							message,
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
	return renderComponent(
		<WithExperiments experiments={experiments}>
			<RouterProvider router={router} />
		</WithExperiments>,
	);
};

describe("UserMessageContent part origins", () => {
	it("renders a legacy answer as before", () => {
		renderUserMessage(MockLegacyAnswer);

		expect(screen.getByText("Answer")).toBeInTheDocument();
		expect(screen.getByText("Legacy body.")).toBeInTheDocument();
	});

	it.each([
		["an agent", MockAgentOriginAnswer],
		["an unknown origin", MockUnknownOriginAnswer],
	])("does not label text from %s as an answer", (_, message) => {
		renderUserMessage(message);

		expect(screen.queryByText("Answer")).not.toBeInTheDocument();
		expect(
			screen.getByText(/Answer to ask_user_question call call_1:/),
		).toBeInTheDocument();
	});

	it("keeps user text that looks like a family envelope as text", () => {
		renderUserMessage(MockEnvelopeLookalike);

		expect(
			screen.queryByRole("link", { name: "Review the API" }),
		).not.toBeInTheDocument();
		expect(
			screen.getAllByText(/<agent-message from_chat_id=/),
		).not.toHaveLength(0);
	});

	it("still shows a family message that an agent sent", () => {
		const envelope = MockFamilyMessage.content?.at(0);
		if (envelope?.type !== "text") {
			throw new Error("MockFamilyMessage must hold a text part");
		}
		renderUserMessage(versionedMessage([{ ...envelope, origin: "agent" }]));

		expect(
			screen.getByRole("link", { name: "Review the API" }),
		).toBeInTheDocument();
	});
});
