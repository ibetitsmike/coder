import { renderHook, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createMemoryRouter, RouterProvider } from "react-router";
import { defaultUrlTransform } from "streamdown";
import { describe, expect, it, vi } from "vitest";
import type {
	ChatMessage,
	ChatMessagePart,
	Experiment,
} from "#/api/typesGenerated";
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
	MockDeclinedAnswer,
	MockEnvelopeLookalike,
	MockInlineComment,
	MockLegacyAnswer,
	MockMismatchedAnswer,
	MockPlainAnswer,
	MockSecretAnswer,
	MockUnknownOriginAnswer,
	MockUnknownVersionAnswer,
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
					{ origin: undefined, payload: undefined },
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
	experiments: Experiment[] = ["fork-versioned-parts", "fork-family-messages"],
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

const firstText = (content: readonly ChatMessagePart[] | undefined): string => {
	const part = content?.at(0);
	return part?.type === "text" ? part.text : "";
};

describe("UserMessageContent versioned parts", () => {
	it("renders a plain answer from its payload", () => {
		renderUserMessage(MockPlainAnswer);

		expect(screen.getByText("Answer")).toBeInTheDocument();
		expect(screen.getByText("Use the payload body.")).toBeInTheDocument();
		expect(screen.queryByText(/Use the text body/)).not.toBeInTheDocument();
	});

	it("renders a secret answer without the stored text", () => {
		renderUserMessage(MockSecretAnswer);

		expect(screen.getByText("Answer")).toBeInTheDocument();
		expect(
			screen.getByText(
				"Secret answer given. The value is stored outside the chat.",
			),
		).toBeInTheDocument();
		expect(screen.queryByText(/secret report/)).not.toBeInTheDocument();
	});

	it("renders a declined answer", () => {
		renderUserMessage(MockDeclinedAnswer);

		expect(screen.getByText("Declined to answer.")).toBeInTheDocument();
	});

	it("renders an inline comment with its quote", () => {
		renderUserMessage(MockInlineComment);

		expect(screen.getByText("Comment on a quote")).toBeInTheDocument();
		expect(screen.getByText("Use staging.")).toBeInTheDocument();
		expect(screen.getByText("Why not prod?")).toBeInTheDocument();
		expect(screen.queryByText(/Comment on message/)).not.toBeInTheDocument();
	});

	it.each([
		["the experiment is off", MockPlainAnswer, ["fork-family-messages"]],
		["the version is unknown", MockUnknownVersionAnswer, undefined],
		["the block differs from the part's text", MockMismatchedAnswer, undefined],
	] as const)("renders the text once when %s", (_, message, experiments) => {
		renderUserMessage(message, experiments && [...experiments]);

		expect(screen.getByText("Answer")).toBeInTheDocument();
		expect(screen.getByText(/Use the text body\./)).toBeInTheDocument();
		expect(screen.queryByText("Use the payload body.")).not.toBeInTheDocument();
	});

	it("renders a legacy answer as before", () => {
		renderUserMessage(MockLegacyAnswer);

		expect(screen.getByText("Answer")).toBeInTheDocument();
		expect(screen.getByText("Legacy body.")).toBeInTheDocument();
		expect(screen.queryByText(/From an/)).not.toBeInTheDocument();
	});

	it.each([
		["an agent", MockAgentOriginAnswer, "From an agent"],
		["an unknown origin", MockUnknownOriginAnswer, "From an integration"],
	])("does not label text from %s as an answer", (_, message, label) => {
		renderUserMessage(message);

		expect(screen.queryByText("Answer")).not.toBeInTheDocument();
		expect(screen.getByText(label)).toBeInTheDocument();
		expect(
			screen.getByText(/Answer to ask_user_question call call_1:/),
		).toBeInTheDocument();
	});

	it("hides the origin label with the experiment off", () => {
		renderUserMessage(MockAgentOriginAnswer, ["fork-family-messages"]);

		expect(screen.queryByText("Answer")).not.toBeInTheDocument();
		expect(screen.queryByText("From an agent")).not.toBeInTheDocument();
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
		expect(screen.queryByText("From an agent")).not.toBeInTheDocument();
	});

	it("renders each fixture's block from the part's text", () => {
		const parsed = parseMessageContent(MockPlainAnswer.content);
		const state = deriveMessageDisplayState({
			message: MockPlainAnswer,
			parsed,
			hideActions: false,
			hasActiveStream: false,
			isAwaitingFirstStreamChunk: false,
		});

		expect(state.userInlineContent[0]).toEqual({
			type: "response",
			text: firstText(MockPlainAnswer.content),
		});
	});
});
