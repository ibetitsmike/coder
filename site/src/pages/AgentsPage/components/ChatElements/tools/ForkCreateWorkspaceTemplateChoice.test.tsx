// This file is fork code: tests for the fork-project-templates experiment's
// template choice on the create_workspace card.

import { describe, expect, it } from "vitest";
import { forkTemplateChoice } from "./ForkCreateWorkspaceTemplateChoice";

describe("forkTemplateChoice", () => {
	it("prefers the display name and keeps the override reason", () => {
		expect(
			forkTemplateChoice({
				template_name: "gpu",
				template_display_name: "GPU",
				template_source: "override",
				template_reason: "Needs a GPU.",
			}),
		).toEqual({ template: "GPU", source: "Override", reason: "Needs a GPU." });
	});

	it("falls back to the template name", () => {
		expect(
			forkTemplateChoice({
				template_name: "docker",
				template_source: "project_default",
			}),
		).toEqual({ template: "docker", source: "Project default", reason: "" });
	});

	it("returns null without a known template source", () => {
		expect(forkTemplateChoice({ created: true })).toBeNull();
		expect(forkTemplateChoice({ template_source: "other" })).toBeNull();
		expect(forkTemplateChoice(null)).toBeNull();
	});
});
