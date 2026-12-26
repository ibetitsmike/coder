// This file is fork code: the fork-chat-stored-files experiment's section in
// the deployment settings of Coder Agents.

import { useMutation, useQuery, useQueryClient } from "react-query";
import {
	forkChatStoredFilesConfig,
	updateForkChatStoredFilesConfig,
} from "#/api/queries/forkChatStoredFiles";
import { useForkExperiment } from "#/pages/AgentsPage/components/ChatElements/tools/forkToolUtils";
import { ForkStoredFilesSettings } from "./components/ForkStoredFilesSettings";

/** Render it only for a user who may change the deployment settings. */
export const ForkStoredFiles: React.FC = () => {
	const queryClient = useQueryClient();
	const enabled = useForkExperiment("fork-chat-stored-files");
	const settingQuery = useQuery({ ...forkChatStoredFilesConfig(), enabled });
	const saveMutation = useMutation(
		updateForkChatStoredFilesConfig(queryClient),
	);

	if (!enabled) {
		return null;
	}
	return (
		<ForkStoredFilesSettings
			setting={settingQuery.data}
			isLoading={settingQuery.isLoading}
			loadError={settingQuery.error}
			onSave={saveMutation.mutate}
			isSaving={saveMutation.isPending}
			saveError={saveMutation.error}
		/>
	);
};
