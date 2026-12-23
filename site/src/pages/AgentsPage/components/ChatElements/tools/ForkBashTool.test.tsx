import { afterEach, expect, it, vi } from "vitest";
import { MockPngBase64 } from "#/testHelpers/files";
import { renderComponent } from "#/testHelpers/renderHelpers";
import * as executeModule from "./ExecuteTool";
import { ForkBashToolRenderer } from "./ForkBashTool";
import * as mediaModule from "./ToolResultMedia";

afterEach(() => {
	vi.restoreAllMocks();
});

const renderBash = (result: unknown, isMedia: boolean) => {
	const execute = vi
		.spyOn(executeModule, "ExecuteTool")
		.mockImplementation(() => null);
	const media = vi
		.spyOn(mediaModule, "ToolResultMedia")
		.mockImplementation(() => null);
	renderComponent(
		<ForkBashToolRenderer
			fallback={() => null}
			organizationId="organization-id"
			name="bash"
			toolCallId="call-bash"
			status="completed"
			isError={false}
			args={{ command: "coder tool view_image", description: "Look at it" }}
			result={result}
			isMedia={isMedia}
			subagentTitles={new Map()}
			subagentVariants={new Map()}
			mcpServers={[]}
			shellToolDisplayMode="auto"
			codeDiffDisplayMode="auto"
		/>,
	);
	return { execute: execute.mock.lastCall?.[0], media };
};

const image = { data: MockPngBase64, mime_type: "image/png" };

it.each([
	[
		"a command",
		'{"output":"chart.png, 640x480","exit_code":0,"wall_duration_ms":120}',
		{ text: "chart.png, 640x480", durationMs: 120 },
	],
	["plain text", "a chart", { text: "a chart", durationMs: undefined }],
])("shows the image and the output of %s", (_, text, want) => {
	const { execute, media } = renderBash({ ...image, text }, true);
	expect(execute).toMatchObject({
		transcriptBlocks: [{ kind: "output", text: want.text }],
		durationMs: want.durationMs,
	});
	expect(media.mock.lastCall?.[0]).toEqual({
		media: { data: MockPngBase64, mimeType: "image/png", text: "" },
	});
});

it("shows no image for a command that printed the same fields", () => {
	const { media } = renderBash({ ...image, text: "a chart" }, false);
	expect(media).not.toHaveBeenCalled();
});

it("shows no output for a command that started in the background", () => {
	const process_id = "7c702260-3a5a-5506-8d38-91c7df232b87";
	const { execute } = renderBash(
		{
			success: true,
			exit_code: 0,
			backgrounded: true,
			background_process_id: process_id,
			note: "Tool access ended when the bash call returned.",
			job: {
				process_id,
				shell: "bash",
				pid: 4242,
				tracking: "process_group",
				log: { path: "/home/coder/.coder/jobs/job.log", bytes: 0, lines: 0 },
			},
		},
		false,
	);
	expect(execute).toMatchObject({ transcriptBlocks: [], isBackgrounded: true });
});
