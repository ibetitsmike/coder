import { describe, expect, it } from "vitest";
import { forkTemplateChoice } from "./ForkWorkspaceTemplateChoice";

const result = {
	created: true,
	template_id: "template-id",
	template_name: "docker",
	template_source: "chosen",
	template_reason: "The task needs Docker.",
};

describe("forkTemplateChoice", () => {
	it.each([
		["chosen", "Chosen"],
		["project_default", "Project default"],
	])("labels the source %s", (template_source, source) => {
		expect(forkTemplateChoice({ ...result, template_source })).toEqual({
			template: "docker",
			source,
			reason: "The task needs Docker.",
		});
	});

	it("uses the ID of a template without a name", () => {
		expect(
			forkTemplateChoice({ ...result, template_name: undefined })?.template,
		).toBe("template-id");
	});

	it("cuts a long reason", () => {
		expect(
			forkTemplateChoice({ ...result, template_reason: "a".repeat(301) })
				?.reason,
		).toBe(`${"a".repeat(300)}…`);
	});

	it.each([
		["no source", { ...result, template_source: undefined }],
		["an unknown source", { ...result, template_source: "other" }],
		["no template", { template_source: "chosen" }],
		["no result", undefined],
	])("returns nothing for %s", (_, value) => {
		expect(forkTemplateChoice(value)).toBeNull();
	});
});
