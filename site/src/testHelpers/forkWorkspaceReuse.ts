import type {
	ChatWorkspaceReusePolicy,
	ChatWorkspaceReuseSettings,
} from "#/api/typesGenerated";

/** The user is asked about each workspace, which is the default. */
export const MockWorkspaceReuseOff: ChatWorkspaceReuseSettings = {
	skip_confirmation: false,
};

/** The user chose to use their own workspaces without a question. */
export const MockWorkspaceReuseOn: ChatWorkspaceReuseSettings = {
	skip_confirmation: true,
};

/** The deployment leaves the choice to each user, which is the default. */
export const MockWorkspaceReusePolicyOff: ChatWorkspaceReusePolicy = {
	require_confirmation: false,
};

/** The deployment requires the question for every workspace. */
export const MockWorkspaceReusePolicyOn: ChatWorkspaceReusePolicy = {
	require_confirmation: true,
};
