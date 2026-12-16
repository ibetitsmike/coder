// This file is fork code: the fork-secret-warnings checks that run before
// chat text leaves the editor. Upstream files call these hooks with one line
// each. Every check runs in the browser and returns a boolean, so no matched
// value reaches storage, logs, telemetry or the network through them.

import { useForkExperiment } from "../components/ChatElements/tools/forkToolUtils";
import { parseStoredDraft } from "../utils/draftStorage";
import { hasForkSecret } from "../utils/forkSecretScan";

export const useForkSecretWarningsEnabled = (): boolean =>
	useForkExperiment("fork-secret-warnings");

/**
 * Returns a check for a draft about to go to local storage, a serialized
 * editor state or plain text. A draft that looks like it holds a credential
 * must not be stored; the caller keeps the last draft it stored instead.
 */
export const useForkSecretDraftGuard = (): ((draft: string) => boolean) => {
	const enabled = useForkSecretWarningsEnabled();
	return (draft) => enabled && hasForkSecret(parseStoredDraft(draft).text);
};

/**
 * Returns a check for pasted text that would become a file attachment. Text
 * that looks like it holds a credential pastes inline instead, where the
 * composer highlights it and asks before it is sent or uploaded.
 */
export const useForkSecretPasteGuard = (): ((text: string) => boolean) => {
	const enabled = useForkSecretWarningsEnabled();
	return (text) => enabled && hasForkSecret(text);
};
