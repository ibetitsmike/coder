import { cn } from "cn";
import { CompassIcon, XIcon } from "lucide-react";
import {
	createContext,
	useContext,
	useEffect,
	useId,
	useLayoutEffect,
	useRef,
	useState,
	useSyncExternalStore,
} from "react";
import { useMutation } from "react-query";
import { useLocation, useNavigate } from "react-router";
import { askForkDashboardGuideMutation } from "#/api/queries/forkDashboardGuide";
import {
	type ForkDashboardGuideID,
	ForkDashboardGuideMaxQuestionRunes,
} from "#/api/typesGenerated";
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
import { ForkDashboardGuideAction } from "./ForkDashboardGuideAction";
import {
	findForkDashboardGuideControl,
	forkDashboardGuideStepAt,
	forkDashboardGuides,
} from "./forkDashboardGuideCatalog";

/** How long "Show me" waits for the control to render on its page. */
const forkDashboardGuideControlTimeoutMs = 3000;

type ShowMeRequest = {
	guideId: ForkDashboardGuideID;
	attempt: number;
	denied: boolean;
	/** The furthest step the user reached, so "Show me" never moves back. */
	furthestStep: number;
};

// The control lives in another page's DOM, so the panel watches the
// document while a request is active. Attribute changes can disable or
// hide the control.
const subscribeToDocument = (onChange: () => void) => {
	const observer = new MutationObserver(onChange);
	observer.observe(document.body, {
		childList: true,
		subtree: true,
		attributes: true,
	});
	return () => observer.disconnect();
};
const subscribeToNothing = () => () => {};

const SetHasTriggerContext = createContext<(hasTrigger: boolean) => void>(
	() => {},
);

/**
 * Shows the guide trigger while the layout that renders this is mounted.
 * The panel lives above the layouts, so an open panel and its "Show me"
 * request survive a move to a page outside the dashboard layout, such as
 * Agents.
 */
export const ForkDashboardGuideTriggerSlot: React.FC = () => {
	const setHasTrigger = useContext(SetHasTriggerContext);
	// A layout effect hides the trigger in the same commit that leaves the
	// layout, so it never shows on a page without the layout.
	useLayoutEffect(() => {
		setHasTrigger(true);
		return () => setHasTrigger(false);
	}, [setHasTrigger]);
	return null;
};

/** Wraps the authenticated pages with the dashboard guide, shown only with the fork-dashboard-guide experiment. */
export const ForkDashboardGuide: React.FC<React.PropsWithChildren> = ({
	children,
}) => {
	const { experiments } = useDashboard();
	const [hasTrigger, setHasTrigger] = useState(false);
	return (
		<SetHasTriggerContext value={setHasTrigger}>
			{children}
			{experiments.includes("fork-dashboard-guide") && (
				<ForkDashboardGuidePanel hasTrigger={hasTrigger} />
			)}
		</SetHasTriggerContext>
	);
};

const ForkDashboardGuidePanel: React.FC<{ hasTrigger: boolean }> = ({
	hasTrigger,
}) => {
	const { user, permissions } = useAuthenticated();
	const { organizations } = useDashboard();
	const memberOrganizations = getMemberOrganizations(organizations, user);
	const organization =
		memberOrganizations.find((org) => org.is_default) ??
		memberOrganizations.at(0);
	const navigate = useNavigate();
	const { pathname } = useLocation();
	const [isOpen, setIsOpen] = useState(false);
	const [question, setQuestion] = useState("");
	const [showMe, setShowMe] = useState<ShowMeRequest>();
	const [attempts, setAttempts] = useState(0);
	const [timedOutKey, setTimedOutKey] = useState("");
	const ask = useMutation(askForkDashboardGuideMutation());
	const triggerRef = useRef<HTMLButtonElement>(null);
	const questionId = useId();
	const titleId = useId();

	// The request follows the user through the guide's pages.
	const stepIndex = showMe
		? forkDashboardGuideStepAt(showMe.guideId, pathname)
		: -1;
	if (showMe && stepIndex > showMe.furthestStep) {
		setShowMe({ ...showMe, furthestStep: stepIndex });
	}

	const guideId = ask.data?.guide_id;
	const step =
		showMe && !showMe.denied && stepIndex >= 0
			? forkDashboardGuides[showMe.guideId].steps[stepIndex]
			: undefined;
	// Each attempt on each step gets its own highlight and timeout.
	const stepKey = showMe && step ? `${showMe.attempt}:${stepIndex}` : "";
	const subscribe = step ? subscribeToDocument : subscribeToNothing;
	const control = useSyncExternalStore(subscribe, () =>
		step ? findForkDashboardGuideControl(step.target).control : null,
	);
	const problem = useSyncExternalStore(subscribe, () =>
		step ? findForkDashboardGuideControl(step.target).problem : undefined,
	);

	useEffect(() => {
		if (!control || !stepKey) {
			return;
		}
		const previousOutline = control.style.outline;
		control.style.outline = "2px solid var(--color-content-link)";
		control.scrollIntoView({ block: "center" });
		control.focus();
		return () => {
			control.style.outline = previousOutline;
		};
	}, [control, stepKey]);

	useEffect(() => {
		if (!stepKey) {
			return;
		}
		const timeout = setTimeout(
			() => setTimedOutKey(stepKey),
			forkDashboardGuideControlTimeoutMs,
		);
		return () => clearTimeout(timeout);
	}, [stepKey]);

	const showGuide = (id: ForkDashboardGuideID) => {
		const guide = forkDashboardGuides[id];
		const attempt = attempts + 1;
		const denied = Boolean(
			guide.denial && !guide.denial.isAllowed(permissions),
		);
		const currentStep = forkDashboardGuideStepAt(id, pathname);
		const furthestStep = Math.max(
			currentStep,
			showMe?.guideId === id ? showMe.furthestStep : 0,
		);
		setAttempts(attempt);
		setShowMe({ guideId: id, attempt, denied, furthestStep });
		// On a step's page, "Show me" highlights again without moving.
		if (denied || currentStep >= 0) {
			return;
		}
		const href = guide.steps
			.slice(0, furthestStep + 1)
			.findLast((reachable) => reachable.href)?.href;
		if (href) {
			void navigate(href);
		}
	};

	const showMeStatus = (): string | undefined => {
		if (!showMe) {
			return undefined;
		}
		const guide = forkDashboardGuides[showMe.guideId];
		if (showMe.denied) {
			return guide.denial?.reason;
		}
		if (!step) {
			return 'This page is not part of the guide. Select "Show me" to continue.';
		}
		const prefix =
			guide.steps.length > 1
				? `Step ${stepIndex + 1} of ${guide.steps.length}: `
				: "";
		if (control) {
			return `${prefix}${step.instruction} ${step.label} is highlighted.`;
		}
		if (problem) {
			return `${prefix}${step.label} is ${problem}, so the guide did not focus it.`;
		}
		if (timedOutKey === stepKey) {
			return `${prefix}${step.label} is not on this page. ${step.missingReason}`;
		}
		return `${prefix}Looking for the control on this page.`;
	};

	const close = () => {
		setIsOpen(false);
		setShowMe(undefined);
		triggerRef.current?.focus();
	};
	const trimmed = question.trim();
	const answeredGuide = guideId ? forkDashboardGuides[guideId] : undefined;

	if (!hasTrigger && !isOpen) {
		return null;
	}
	return (
		// The offset keeps the guide above the deployment banner, as
		// UpdateCheckNotice does. Only the dashboard layout has the banner.
		<div
			className={cn(
				"fixed left-6 z-40 flex flex-col items-start gap-2",
				hasTrigger && permissions.viewDeploymentStats
					? "bottom-15"
					: "bottom-6",
			)}
		>
			{isOpen && (
				// oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- Escape closes the panel from any control inside it.
				<aside
					aria-labelledby={titleId}
					className="flex max-h-[calc(100dvh-9rem)] w-96 max-w-[calc(100vw-3rem)] flex-col overflow-y-auto gap-3 rounded-md border border-border bg-surface-primary p-4 shadow-lg"
					onKeyDown={(event) => {
						// The confirm dialog is portaled out of the panel, but its
						// events still bubble here. Its Escape closes only the dialog.
						if (
							event.key === "Escape" &&
							event.target instanceof Node &&
							event.currentTarget.contains(event.target)
						) {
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
					<form
						className="flex flex-col gap-2"
						onSubmit={(event) => {
							event.preventDefault();
							if (organization) {
								setShowMe(undefined);
								ask.mutate({
									organizationId: organization.id,
									question: trimmed,
								});
							}
						}}
					>
						<Label htmlFor={questionId}>How do I...</Label>
						<Textarea
							id={questionId}
							// oxlint-disable-next-line jsx-a11y/no-autofocus -- Opening the guide places focus in its question field.
							autoFocus
							value={question}
							maxLength={ForkDashboardGuideMaxQuestionRunes}
							onChange={(event) => setQuestion(event.target.value)}
						/>
						<Button
							type="submit"
							className="self-end"
							disabled={!organization || trimmed === "" || ask.isPending}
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
						<div className="flex flex-col gap-2 text-sm">
							<p className="m-0 whitespace-pre-wrap">{ask.data.answer}</p>
							{answeredGuide && guideId && (
								<div className="flex flex-col gap-2 rounded border border-border p-3">
									<p className="m-0 font-semibold">{answeredGuide.title}</p>
									<p className="m-0 text-content-secondary">
										{answeredGuide.explanation}
									</p>
									<Button
										variant="outline"
										size="sm"
										className="self-start"
										onClick={() => showGuide(guideId)}
									>
										Show me
									</Button>
									{organization && (
										<ForkDashboardGuideAction
											key={guideId}
											guideId={guideId}
											organizations={memberOrganizations}
											defaultOrganizationId={organization.id}
										/>
									)}
								</div>
							)}
							<p role="status" className="m-0 text-content-secondary">
								{showMeStatus()}
							</p>
						</div>
					)}
				</aside>
			)}
			{hasTrigger && (
				<Button
					ref={triggerRef}
					variant="outline"
					aria-expanded={isOpen}
					onClick={() => (isOpen ? close() : setIsOpen(true))}
				>
					<CompassIcon />
					Dashboard guide
				</Button>
			)}
		</div>
	);
};
