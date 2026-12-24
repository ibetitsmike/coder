import { useFormik } from "formik";
import { CompassIcon, XIcon } from "lucide-react";
import { useContext, useEffect, useId, useRef, useState } from "react";
import { useMutation } from "react-query";
import { askForkDashboardGuideMutation } from "#/api/queries/forkDashboardGuide";
import { ForkDashboardGuideMaxQuestionRunes } from "#/api/typesGenerated";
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

const openEvent = "fork-dashboard-guide-open";

/**
 * Opens the guide panel from a navbar menu, so the guide adds no width to
 * the navbar and covers no page content while it is closed.
 */
type ForkDashboardGuideMenuItemProps = {
	className?: string;
	showIcon?: boolean;
};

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
	const { user } = useAuthenticated();
	const { organizations } = useDashboard();
	const memberOrganizations = getMemberOrganizations(organizations, user);
	const organization =
		memberOrganizations.find((org) => org.is_default) ??
		memberOrganizations.at(0);
	// Counts open requests, so choosing the menu item again refocuses the panel.
	const [openCount, setOpenCount] = useState(0);
	const isOpen = openCount > 0;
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
	const questionRef = useRef<HTMLTextAreaElement>(null);
	const returnFocusRef = useRef<HTMLElement | null>(null);
	const menuRef = useRef<Element | null>(null);
	const questionId = useId();
	const titleId = useId();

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
		returnFocusRef.current?.focus();
	};

	if (!isOpen) {
		return null;
	}
	return (
		// oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- Escape closes the panel from any control inside it.
		<aside
			aria-labelledby={titleId}
			className="fixed top-20 right-6 z-40 flex max-h-[calc(100dvh-9rem)] w-96 max-w-[calc(100vw-3rem)] flex-col overflow-y-auto gap-3 rounded-md border border-border bg-surface-primary p-4 shadow-lg"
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
				<p className="m-0 whitespace-pre-wrap text-sm">{ask.data.answer}</p>
			)}
		</aside>
	);
};
