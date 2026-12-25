// This file is fork code: settings nav items for fork experiments, so
// SettingsPanel.tsx, an upstream file, needs one line.

import {
	BotIcon,
	HistoryIcon,
	ScrollTextIcon,
	StarIcon,
	WorkflowIcon,
} from "lucide-react";
import { useDashboard } from "#/modules/dashboard/useDashboard";
import { SettingsNavItem } from "./SettingsNavItem";

type ForkSettingsNavItemsProps = {
	readonly settingsSection: string | undefined;
	readonly state: unknown;
};

export const ForkSettingsNavItems: React.FC<ForkSettingsNavItemsProps> = ({
	settingsSection,
	state,
}) => {
	const { experiments } = useDashboard();
	return (
		<>
			{experiments.includes("fork-agent-definitions") && (
				<>
					<SettingsNavItem
						icon={WorkflowIcon}
						label="Agent definitions"
						active={settingsSection === "agent-definitions"}
						to="/agents/settings/agent-definitions"
						state={state}
					/>
					<SettingsNavItem
						icon={BotIcon}
						label="Available agents"
						active={settingsSection === "available-agents"}
						to="/agents/settings/available-agents"
						state={state}
					/>
				</>
			)}
			{experiments.includes("fork-workflows") && (
				<SettingsNavItem
					icon={ScrollTextIcon}
					label="Workflows"
					active={settingsSection === "workflows"}
					to="/agents/settings/workflows"
					state={state}
				/>
			)}
			{experiments.includes("fork-model-preferences") && (
				<SettingsNavItem
					icon={StarIcon}
					label="Model preferences"
					active={settingsSection === "model-preferences"}
					to="/agents/settings/model-preferences"
					state={state}
				/>
			)}
			{experiments.includes("fork-chat-recall") && (
				<SettingsNavItem
					icon={HistoryIcon}
					label="Chat recall"
					active={settingsSection === "recall"}
					to="/agents/settings/recall"
					state={state}
				/>
			)}
		</>
	);
};
