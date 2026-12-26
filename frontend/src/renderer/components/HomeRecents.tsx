import { useNavigate } from "@tanstack/react-router";
import { type RefObject, useLayoutEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { projectAvatarKey, useProjectAvatars } from "../hooks/useProjectAvatars";
import { useSessionShortcut } from "../hooks/useAppShortcut";
import { useSessionMenuAvailable } from "../hooks/useAppMenuCommand";
import { useRemoteWorkspaces, useWorkspaceQuery } from "../hooks/useWorkspaceQuery";
import { formatTimeCompact } from "../lib/format-time";
import { projectNavigateTarget, sessionNavigateTarget } from "../lib/navigate-to-session";
import { getProjectLastOpenedAt } from "../lib/project-history";
import { cn } from "../lib/utils";
import { isOrchestratorSession, isScratchpadWorkspace, newestActiveOrchestrator, type WorkspaceSummary } from "../types/workspace";
import { NAV_ROW_HIGHLIGHT_HOST_CLASS, NavRowHighlight } from "./NavRowHighlight";
import { ProjectIcon } from "./ProjectIcon";
import { Button } from "./ui/button";
import { Pressable } from "./ui/pressable";

export const HOME_RECENTS_DEFAULT = 3;
export const HOME_RECENTS_MAX = 10;

/** When the project's orchestrator was last used: its orchestrator sessions, or this app opening the project. Workers never count. */
function latestActivity(project: WorkspaceSummary): string {
	return [
		getProjectLastOpenedAt(project.id),
		...project.sessions.filter(isOrchestratorSession).flatMap((session) => [session.lastUserMessageAt, session.createdAt]),
	]
		.filter((timestamp): timestamp is string => Boolean(timestamp))
		.sort()
		.at(-1) ?? "";
}

/**
 * A project's orchestrator, one per project: an orchestrator session.
 * Scratchpad and standalone agents have none; workers never count.
 */
function hasOrchestrator(project: WorkspaceSummary): boolean {
	return !isScratchpadWorkspace(project) && project.sessions.some(isOrchestratorSession);
}

function orchestratorRecents(projects: readonly WorkspaceSummary[] | undefined) {
	return (projects ?? [])
		.filter((project) => hasOrchestrator(project))
		.map((project) => ({ project, at: latestActivity(project) }))
		.sort((left, right) => right.at.localeCompare(left.at));
}

/** ⌘⇧O on the new session page: the picked project's orchestrator, else the most recent one, as Home lists them. */
export function useOpenOrchestratorShortcut(projectId: string, hostId?: string) {
	const navigate = useNavigate();
	const local = useWorkspaceQuery().data;
	const remote = useRemoteWorkspaces({ enabled: Boolean(hostId) }).data;
	const picked = (hostId ? remote?.filter((project) => project.hostId === hostId) : local)?.find((project) => project.id === projectId);
	const mostRecent = useMemo(() => orchestratorRecents(local)[0]?.project, [local]);
	const target = picked && hasOrchestrator(picked) ? picked : mostRecent;
	useSessionShortcut("open-orchestrator", () => {
		if (!target) return;
		const orchestrator = newestActiveOrchestrator(target.sessions);
		void navigate(orchestrator
			? sessionNavigateTarget(target.id, orchestrator.id, target.hostId)
			: projectNavigateTarget(target.id, target.hostId));
	}, Boolean(target));
	useSessionMenuAvailable("open-orchestrator", Boolean(target));
}

/**
 * Home's recents under the New session composer: each project's orchestrator,
 * most recent first, with the project's avatar. Three show; Show more opens the
 * list in place to ten.
 */
export function HomeRecents() {
	const { t } = useTranslation();
	const navigate = useNavigate();
	const projects = useWorkspaceQuery().data;
	const [expanded, setExpanded] = useState(false);
	const listRef = useRef<HTMLDivElement>(null);
	const recents = useMemo(() => orchestratorRecents(projects).slice(0, HOME_RECENTS_MAX), [projects]);
	const avatars = useProjectAvatars(useMemo(() => recents.map(({ project }) => project), [recents]));
	useFitColumn(listRef, recents.length > 0);
	if (recents.length === 0) return null;
	const shown = expanded ? recents : recents.slice(0, HOME_RECENTS_DEFAULT);
	// The orchestrator lives on its project page.
	const open = (project: WorkspaceSummary) => {
		void navigate({ to: "/projects/$projectId", params: { projectId: project.id } });
	};

	return (
		<div ref={listRef} className="overflow-y-auto pt-3" data-testid="home-recents">
			{shown.map(({ project, at }) => {
				return <Pressable
					key={`${project.hostId ?? ""}:${project.id}`}
					// Host must use NAV_ROW_HIGHLIGHT_HOST_CLASS: the pill owns the fill.
					className={cn("flex w-full items-center gap-3 rounded-lg px-3 py-1 text-muted-foreground", NAV_ROW_HIGHLIGHT_HOST_CLASS)}
					onClick={() => open(project)}
				>
					<NavRowHighlight className="bg-card" />
					<span className="relative z-[1] grid size-8 shrink-0 place-items-center" aria-hidden="true">
						<ProjectIcon avatarUrl={avatars.get(projectAvatarKey(project))} expanded={false} name={project.name} seed={project.path || project.id} />
					</span>
					<span className="relative z-[1] min-w-0 truncate text-sm font-medium leading-5 text-foreground">
						{project.name}
					</span>
					<span className="relative z-[1] ml-auto shrink-0 text-right text-caption tabular-nums text-muted-foreground">
						{at ? formatTimeCompact(at) : t("home.never")}
					</span>
				</Pressable>;
			})}
			{!expanded && recents.length > HOME_RECENTS_DEFAULT ? (
				<Button className="mt-1 ml-1" size="sm" variant="quiet" onClick={() => setExpanded(true)}>
					{t("home.showMore")}
				</Button>
			) : null}
		</div>
	);
}

/**
 * The composer dock does not scroll, so the list takes only the room its column
 * has left and scrolls within it: the composer and the last row both stay in
 * reach in a short window or under a tall draft.
 */
function useFitColumn(listRef: RefObject<HTMLDivElement | null>, shown: boolean) {
	useLayoutEffect(() => {
		const list = listRef.current;
		const dock = list?.closest<HTMLElement>(".cursor-chat-composer-dock");
		const column = dock?.parentElement;
		if (!list || !dock || !column || typeof ResizeObserver === "undefined") return;
		const fit = () => {
			const style = getComputedStyle(column);
			const others = [...column.children].reduce((sum, child) => (child === dock ? sum : sum + (child as HTMLElement).offsetHeight), 0);
			const room = column.clientHeight - parseFloat(style.paddingTop) - parseFloat(style.paddingBottom) - others - (dock.offsetHeight - list.offsetHeight);
			list.style.maxHeight = `${Math.max(Math.floor(room), 0)}px`;
		};
		const observer = new ResizeObserver(fit);
		observer.observe(column);
		observer.observe(dock);
		fit();
		return () => observer.disconnect();
	}, [listRef, shown]);
}
