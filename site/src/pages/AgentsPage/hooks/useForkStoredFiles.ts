import { useQuery } from "react-query";
import { forkChatStoredFilesConfig } from "#/api/queries/forkChatStoredFiles";
import { useForkExperiment } from "../components/ChatElements/tools/forkToolUtils";
import type { ForkStoredFiles } from "../utils/forkStoredFiles";

/**
 * Undefined while fork-chat-stored-files is off. The limit stays undefined
 * until it loads and when it cannot load, and then only the server checks it.
 */
export const useForkStoredFiles = (): ForkStoredFiles | undefined => {
	const enabled = useForkExperiment("fork-chat-stored-files");
	const config = useQuery({ ...forkChatStoredFilesConfig(), enabled });
	return enabled ? { maxBytes: config.data?.max_bytes } : undefined;
};
