import { cn } from "cn";
import { useFormik } from "formik";
import { CompassIcon, XIcon } from "lucide-react";
import { useId, useRef, useState } from "react";
import { useMutation } from "react-query";
import { askForkDashboardGuideMutation } from "#/api/queries/forkDashboardGuide";
import { ForkDashboardGuideMaxQuestionRunes } from "#/api/typesGenerated";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { Button } from "#/components/Button/Button";
import { Label } from "#/components/Label/Label";
import { Spinner } from "#/components/Spinner/Spinner";
import { Textarea } from "#/components/Textarea/Textarea";
import { useAuthenticated } from "#/hooks/useAuthenticated";
import {
	getMemberOrganizations,
	useDashboard,
} from "#/modules/dashboard/useDashboard";

/**
 * The guide only answers how-to questions. It creates no chat, binds no
 * workspace and takes no action.
 */
export const ForkDashboardGuide: React.FC = () => {
	const { experiments } = useDashboard();
	if (!experiments.includes("fork-dashboard-guide")) {
		return null;
	}
	return <ForkDashboardGuidePanel />;
};

const ForkDashboardGuidePanel: React.FC = () => {
	const { user, permissions } = useAuthenticated();
	const { organizations } = useDashboard();
	const memberOrganizations = getMemberOrganizations(organizations, user);
	const organization =
		memberOrganizations.find((org) => org.is_default) ??
		memberOrganizations.at(0);
	const [isOpen, setIsOpen] = useState(false);
	const ask = useMutation(askForkDashboardGuideMutation());
	const form = useFormik({
		initialValues: { question: "" },
		onSubmit: ({ question }) => {
			if (organization && !ask.isPending) {
				ask.mutate({
					organizationId: organization.id,
					question: question.trim(),
				});
			}
		},
	});
	const triggerRef = useRef<HTMLButtonElement>(null);
	const questionId = useId();
	const titleId = useId();

	const close = () => {
		setIsOpen(false);
		triggerRef.current?.focus();
	};
	const trimmed = form.values.question.trim();

	return (
		// The offset keeps the guide above the deployment banner, as
		// UpdateCheckNotice does.
		<div
			className={cn(
				"fixed left-6 z-40 flex flex-col items-start gap-2",
				permissions.viewDeploymentStats ? "bottom-15" : "bottom-6",
			)}
		>
			{isOpen && (
				// oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- Escape closes the panel from any control inside it.
				<aside
					aria-labelledby={titleId}
					className="flex max-h-[calc(100dvh-9rem)] w-96 max-w-[calc(100vw-3rem)] flex-col overflow-y-auto gap-3 rounded-md border border-border bg-surface-primary p-4 shadow-lg"
					onKeyDown={(event) => {
						if (event.key === "Escape") {
							close();
						}
					}}
				>
					<div className="flex items-center justify-between">
						<h2 id={titleId} className="m-0 text-sm font-semibold">
							Dashboard guide
						</h2>
						<Button
							variant="subtle"
							size="icon"
							aria-label="Close dashboard guide"
							onClick={close}
						>
							<XIcon />
						</Button>
					</div>
					<form className="flex flex-col gap-2" onSubmit={form.handleSubmit}>
						<Label htmlFor={questionId}>How do I...</Label>
						<Textarea
							id={questionId}
							// oxlint-disable-next-line jsx-a11y/no-autofocus -- Opening the guide places focus in its question field.
							autoFocus
							name="question"
							value={form.values.question}
							maxLength={ForkDashboardGuideMaxQuestionRunes}
							onChange={form.handleChange}
						/>
						<Button
							type="submit"
							className="self-end"
							disabled={!organization || trimmed === ""}
							// aria-disabled, not disabled, while a question is pending:
							// the browser moves focus off a disabled button, and Escape
							// would no longer reach the panel.
							aria-disabled={ask.isPending || undefined}
						>
							<Spinner loading={ask.isPending} />
							Ask
						</Button>
					</form>
					{!organization && (
						<p className="m-0 text-sm text-content-secondary">
							You are not a member of an organization, so the guide cannot
							answer.
						</p>
					)}
					{ask.isError && <ErrorAlert error={ask.error} />}
					{ask.data && (
						<p className="m-0 whitespace-pre-wrap text-sm">{ask.data.answer}</p>
					)}
				</aside>
			)}
			<Button
				ref={triggerRef}
				variant="outline"
				aria-expanded={isOpen}
				onClick={() => (isOpen ? close() : setIsOpen(true))}
			>
				<CompassIcon />
				Dashboard guide
			</Button>
		</div>
	);
};
