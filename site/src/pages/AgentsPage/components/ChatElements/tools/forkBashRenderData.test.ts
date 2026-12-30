import { expect, it } from "vitest";
import { MockPngBase64 } from "#/testHelpers/files";
import { getForkBashRenderData } from "./forkBashRenderData";

const args = { command: "coder tool view_image", description: "Look at it" };
const outdatedNote = "This workspace agent is older than this server.";
const handoffNote = "Tool access ended when the bash call returned.";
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
			note: handoffNote,
			job: { process_id, shell: "bash", pid: 4242 },
		},
		false,
	);
	expect(data).toMatchObject({
		transcriptBlocks: [],
		isBackgrounded: true,
		note: handoffNote,
	});
});

const notes = `${outdatedNote}\n${handoffNote}`;

it.each([
	["with output", { output: "ok", exit_code: 0, note: outdatedNote }, "ok"],
	["without output", { output: "", exit_code: 0, note: outdatedNote }, null],
	["that failed", { output: "no", exit_code: 1, note: outdatedNote }, "no"],
	["with two notes", { output: "ok", exit_code: 0, note: notes }, "ok"],
])("reads the note of a command %s", (_, result, output) => {
	expect(getForkBashRenderData(args, result, false)).toMatchObject({
		transcriptBlocks: output ? [{ kind: "output", text: output }] : [],
		note: result.note,
	});
});

it("reads the note of a command that returned an image", () => {
	const text = JSON.stringify({ exit_code: 0, note: outdatedNote });
	expect(getForkBashRenderData(args, { ...image, text }, true)).toMatchObject({
		transcriptBlocks: [],
		media: { data: MockPngBase64 },
		note: outdatedNote,
	});
});

it("reads no note from a command without one", () => {
	const result = { output: "ok", exit_code: 0 };
	expect(getForkBashRenderData(args, result, false).note).toBe("");
});

it("leaves the note of a server tool in its output", () => {
	const data = getForkBashRenderData(args, { note: "No agents yet." }, false);
	expect(data).toMatchObject({
		transcriptBlocks: [
			{ kind: "output", text: expect.stringContaining("No agents yet.") },
		],
		note: "",
	});
});
