import { expect, it } from "vitest";
import { MockPngBase64 } from "#/testHelpers/files";
import { getForkBashRenderData } from "./forkBashRenderData";

const args = { command: "coder tool view_image", description: "Look at it" };
const image = { data: MockPngBase64, mime_type: "image/png" };

it.each([
	[
		"a command",
		'{"output":"chart.png, 640x480","exit_code":0,"wall_duration_ms":120}',
		{ text: "chart.png, 640x480", durationMs: 120 },
	],
	["plain text", "a chart", { text: "a chart", durationMs: undefined }],
])("splits an image from the output of %s", (_, text, want) => {
	expect(getForkBashRenderData(args, { ...image, text }, true)).toMatchObject({
		transcriptBlocks: [{ kind: "output", text: want.text }],
		durationMs: want.durationMs,
		media: { data: MockPngBase64, mimeType: "image/png", text: "" },
	});
});

it("reads no image from a command that printed the same fields", () => {
	const data = getForkBashRenderData(
		args,
		{ ...image, text: "a chart" },
		false,
	);
	expect(data.media).toBeNull();
});

it("reads no output from a command that started in the background", () => {
	const process_id = "7c702260-3a5a-5506-8d38-91c7df232b87";
	const data = getForkBashRenderData(
		args,
		{
			success: true,
			exit_code: 0,
			backgrounded: true,
			background_process_id: process_id,
			note: "Tool access ended when the bash call returned.",
			job: { process_id, shell: "bash", pid: 4242 },
		},
		false,
	);
	expect(data).toMatchObject({ transcriptBlocks: [], isBackgrounded: true });
});
