import { useFormik } from "formik";
import { CompassIcon, XIcon } from "lucide-react";
import {
	useContext,
	useEffect,
	useId,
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
import { DropdownMenuItem } from "#/components/DropdownMenu/DropdownMenu";
import { Label } from "#/components/Label/Label";
import { Spinner } from "#/components/Spinner/Spinner";
import { Textarea } from "#/components/Textarea/Textarea";
import { useAuthenticated } from "#/hooks/useAuthenticated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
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

const openEvent = "fork-dashboard-guide-open";

type ForkDashboardGuideMenuItemProps = {
	className?: string;
	showIcon?: boolean;
};

/**
 * Opens the guide panel from a navbar menu, so the guide adds no width to
 * the navbar and covers no page content while it is closed.
 */
export const ForkDashboardGuideMenuItem: React.FC<
	ForkDashboardGuideMenuItemProps
> = ({ className, showIcon = true }) => {
	// The mobile menu also renders outside a DashboardProvider in stories.
	const dashboard = useContext(DashboardContext);
	if (!dashboard?.experiments.includes("fork-dashboard-guide")) {
		return null;
	}
	return (
		<DropdownMenuItem
			className={className}
			onSelect={(event) => {
				const menu =
					event.target instanceof Element
						? event.target.closest("[role=menu]")
						: null;
				window.dispatchEvent(new CustomEvent(openEvent, { detail: menu }));
			}}
		>
			{showIcon && <CompassIcon />}
			<span>Dashboard guide</span>
		</DropdownMenuItem>
	);
};

/**
 * Wraps the authenticated pages with the guide panel, so an open panel and
 * its "Show me" request survive a move to a page outside the dashboard
 * layout, such as Agents. The guide answers how-to questions and points at
 * controls. It starts a chat only after the user confirms its exact target,
 * binds no workspace and presses nothing.
 */
export const ForkDashboardGuide: React.FC<React.PropsWithChildren> = ({
	children,
}) => {
	const { experiments } = useDashboard();
	return (
		<>
			{children}
			{experiments.includes("fork-dashboard-guide") && (
				<ForkDashboardGuidePanel />
			)}
		</>
	);
};

const ForkDashboardGuidePanel: React.FC = () => {
	const { user, permissions } = useAuthenticated();
	const { organizations } = useDashboard();
	const memberOrganizations = getMemberOrganizations(organizations, user);
	const organization =
		memberOrganizations.find((org) => org.is_default) ??
		memberOrganizations.at(0);
	const navigate = useNavigate();
	const { pathname } = useLocation();
	// Counts open requests, so choosing the menu item again refocuses the panel.
	const [openCount, setOpenCount] = useState(0);
	const isOpen = openCount > 0;
	const [showMe, setShowMe] = useState<ShowMeRequest>();
	const [attempts, setAttempts] = useState(0);
	const [timedOutKey, setTimedOutKey] = useState("");
	const [focusedKey, setFocusedKey] = useState("");
	const ask = useMutation(askForkDashboardGuideMutation());
	const form = useFormik({
		initialValues: { question: "" },
		onSubmit: ({ question }) => {
			if (organization && !ask.isPending) {
				setShowMe(undefined);
				ask.mutate({
					organizationId: organization.id,
					question: question.trim(),
				});
			}
		},
	});
	const questionRef = useRef<HTMLTextAreaElement>(null);
	const returnFocusRef = useRef<HTMLElement | null>(null);
	const menuRef = useRef<Element | null>(null);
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
		// The status claims focus only when the control has it.
		setFocusedKey(document.activeElement === control ? stepKey : "");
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
			const state =
				focusedKey === stepKey ? "highlighted and focused" : "highlighted";
			return `${prefix}${step.instruction} ${step.label} is ${state}.`;
		}
		if (problem) {
			return `${prefix}${step.label} is ${problem}, so the guide did not focus it.`;
		}
		if (timedOutKey === stepKey) {
			return `${prefix}${step.label} is not on this page. ${step.missingReason}`;
		}
		return `${prefix}Looking for the control on this page.`;
	};

	useEffect(() => {
		const open = (event: Event) => {
			const menu =
				event instanceof CustomEvent && event.detail instanceof Element
					? event.detail
					: null;
			menuRef.current = menu;
			// The menu is labelled by its trigger, which takes focus back on Escape.
			const label = menu?.getAttribute("aria-labelledby");
			const trigger = label && document.getElementById(label);
			if (trigger) {
				returnFocusRef.current = trigger;
			}
			setOpenCount((count) => count + 1);
		};
		window.addEventListener(openEvent, open);
		return () => window.removeEventListener(openEvent, open);
	}, []);

	useEffect(() => {
		if (openCount === 0) {
			return;
		}
		// The menu item opens the panel before the menu closes. The closing
		// menu traps focus until it unmounts, then moves focus in a timeout of
		// its own. Focus the question one timeout after the menu is gone.
		let frame = 0;
		let timeout: ReturnType<typeof setTimeout> | undefined;
		const focusWhenMenuIsGone = () => {
			if (menuRef.current?.isConnected) {
				frame = requestAnimationFrame(focusWhenMenuIsGone);
				return;
			}
			timeout = setTimeout(() => questionRef.current?.focus());
		};
		frame = requestAnimationFrame(focusWhenMenuIsGone);
		return () => {
			cancelAnimationFrame(frame);
			clearTimeout(timeout);
		};
	}, [openCount]);

	const close = () => {
		setOpenCount(0);
		setShowMe(undefined);
		returnFocusRef.current?.focus();
	};

	const answeredGuide = guideId ? forkDashboardGuides[guideId] : undefined;

	if (!isOpen) {
		return null;
	}
	return (
		// oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- Escape closes the panel from any control inside it.
		<aside
			aria-labelledby={titleId}
			className="fixed top-20 right-6 z-40 flex max-h-[calc(100dvh-9rem)] w-96 max-w-[calc(100vw-3rem)] flex-col overflow-y-auto gap-3 rounded-md border border-border bg-surface-primary p-4 shadow-lg"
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
			<form className="flex flex-col gap-2" onSubmit={form.handleSubmit}>
				<Label htmlFor={questionId}>How do I...</Label>
				<Textarea
					id={questionId}
					ref={questionRef}
					name="question"
					value={form.values.question}
					maxLength={ForkDashboardGuideMaxQuestionRunes}
					onChange={form.handleChange}
				/>
				<Button
					type="submit"
					className="self-end"
					disabled={!organization || form.values.question.trim() === ""}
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
					You are not a member of an organization, so the guide cannot answer.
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
							{organization &&
								(guideId === "start_chat" ||
									guideId === "create_workspace") && (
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
	);
};
