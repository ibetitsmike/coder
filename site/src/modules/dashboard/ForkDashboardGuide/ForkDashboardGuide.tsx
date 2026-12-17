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
import { forkDashboardGuides } from "./forkDashboardGuideCatalog";

/** How long "Show me" waits for the control to render on its page. */
const forkDashboardGuideControlTimeoutMs = 3000;

type ShowMeRequest = {
	guideId: ForkDashboardGuideID;
	attempt: number;
	denied: boolean;
};

// The control lives in another page's DOM, so the panel watches the
// document while a request is active.
const subscribeToDocument = (onChange: () => void) => {
	const observer = new MutationObserver(onChange);
	observer.observe(document.body, { childList: true, subtree: true });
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
	const [timedOutAttempt, setTimedOutAttempt] = useState(0);
	const [previousPathname, setPreviousPathname] = useState(pathname);
	const ask = useMutation(askForkDashboardGuideMutation());
	const triggerRef = useRef<HTMLButtonElement>(null);
	const questionId = useId();
	const titleId = useId();

	// A request ends when the user leaves the page it pointed to.
	if (pathname !== previousPathname) {
		setPreviousPathname(pathname);
		if (showMe && pathname !== forkDashboardGuides[showMe.guideId].route) {
			setShowMe(undefined);
		}
	}

	const guideId = ask.data?.guide_id;
	const activeShowMe =
		showMe &&
		!showMe.denied &&
		pathname === forkDashboardGuides[showMe.guideId].route
			? showMe
			: undefined;
	const activeAttempt = activeShowMe?.attempt ?? 0;
	const control = useSyncExternalStore(
		activeShowMe ? subscribeToDocument : subscribeToNothing,
		() =>
			activeShowMe
				? forkDashboardGuides[activeShowMe.guideId].findControl()
				: null,
	);

	useEffect(() => {
		if (!control || !activeAttempt) {
			return;
		}
		const previousOutline = control.style.outline;
		control.style.outline = "2px solid var(--color-content-link)";
		control.scrollIntoView({ block: "center" });
		control.focus();
		return () => {
			control.style.outline = previousOutline;
		};
	}, [control, activeAttempt]);

	useEffect(() => {
		if (!activeAttempt) {
			return;
		}
		const timeout = setTimeout(
			() => setTimedOutAttempt(activeAttempt),
			forkDashboardGuideControlTimeoutMs,
		);
		return () => clearTimeout(timeout);
	}, [activeAttempt]);

	const showGuide = (id: ForkDashboardGuideID) => {
		const guide = forkDashboardGuides[id];
		const attempt = attempts + 1;
		const denied = Boolean(
			guide.denial && !guide.denial.isAllowed(permissions),
		);
		setAttempts(attempt);
		setShowMe({ guideId: id, attempt, denied });
		if (!denied) {
			void navigate(guide.route);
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
		if (!activeShowMe) {
			return undefined;
		}
		if (control) {
			return "The control is highlighted and focused.";
		}
		if (timedOutAttempt === activeShowMe.attempt) {
			return guide.missingReason;
		}
		return "Looking for the control on this page.";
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
