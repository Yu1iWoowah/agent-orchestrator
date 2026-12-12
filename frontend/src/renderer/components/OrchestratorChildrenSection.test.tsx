import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ReactElement } from "react";
import { beforeEach, describe, expect, test, vi } from "vitest";
import type { OrchestratorChildView } from "../hooks/useOrchestratorChildren";
import { resetWorkerListOptionsForTests } from "../lib/worker-list-options";
import type { WorkspaceSession } from "../types/workspace";
import { TooltipProvider } from "./ui/tooltip";

const { captureRendererEvent, navigate, childrenQuery, killMutate, sendMutate } = vi.hoisted(() => ({
	captureRendererEvent: vi.fn(),
	navigate: vi.fn(),
	childrenQuery: {
		data: undefined as OrchestratorChildView[] | undefined,
		isLoading: false,
		isError: false,
	},
	killMutate: vi.fn(),
	sendMutate: vi.fn(),
}));

vi.mock("../lib/telemetry", () => ({ captureRendererEvent }));
vi.mock("@tanstack/react-router", () => ({ useNavigate: () => navigate }));
vi.mock("../hooks/useOrchestratorChildren", async (importOriginal) => ({
	...(await importOriginal<object>()),
	useOrchestratorChildren: () => childrenQuery,
}));
vi.mock("../hooks/useWorkerActions", () => ({
	useWorkerActions: () => ({
		kill: { mutate: killMutate, isPending: false },
		sendMessage: { mutate: sendMutate, isPending: false },
	}),
}));

import { OrchestratorChildrenSection } from "./OrchestratorChildrenSection";

const session = {
	id: "orch-1",
	workspaceId: "project-1",
	kind: "orchestrator",
	cloud: { orgId: "org-1" },
} as unknown as WorkspaceSession;

const recent = () => new Date(Date.now() - 6 * 60_000).toISOString();

const childView = (overrides: Partial<OrchestratorChildView>): OrchestratorChildView => ({
	id: "child-1",
	title: "Fix CI",
	provider: "claude-code",
	status: "working",
	activity: { state: "active", lastActivityAt: "2026-08-30T12:00:00Z" },
	isTerminated: false,
	updatedAt: recent(),
	prs: [],
	branch: "ao/child-1",
	...overrides,
});

const renderSection = (ui: ReactElement = <OrchestratorChildrenSection session={session} />) =>
	render(<TooltipProvider>{ui}</TooltipProvider>);

describe("OrchestratorChildrenSection", () => {
	beforeEach(() => {
		captureRendererEvent.mockClear();
		navigate.mockClear();
		killMutate.mockReset();
		sendMutate.mockReset();
		childrenQuery.data = undefined;
		childrenQuery.isLoading = false;
		childrenQuery.isError = false;
		window.localStorage.clear();
		resetWorkerListOptionsForTests();
	});

	test("renders empty, loading, and error states", () => {
		childrenQuery.isLoading = true;
		const { rerender, unmount } = renderSection();
		expect(screen.getByRole("status", { name: "Loading workers…" })).toHaveAttribute("aria-busy", "true");

		childrenQuery.isLoading = false;
		childrenQuery.data = [];
		rerender(<TooltipProvider><OrchestratorChildrenSection session={session} /></TooltipProvider>);
		expect(screen.getByText("No workers spawned yet.")).toBeInTheDocument();
		expect(screen.queryByRole("textbox", { name: "Search workers" })).not.toBeInTheDocument();

		childrenQuery.data = undefined;
		childrenQuery.isError = true;
		rerender(<TooltipProvider><OrchestratorChildrenSection session={session} /></TooltipProvider>);
		expect(screen.getByRole("status")).toHaveTextContent("Workers are unavailable right now.");
		unmount();
	});

	test("row click navigates to the worker and reports telemetry", async () => {
		childrenQuery.data = [childView({})];
		renderSection();
		await userEvent.click(screen.getByText("Fix CI"));
		expect(navigate).toHaveBeenCalledWith({
			to: "/projects/$projectId/sessions/$sessionId",
			params: { projectId: "project-1", sessionId: "child-1" },
		});
		expect(captureRendererEvent).toHaveBeenCalledWith("ao.renderer.cloud_worker_opened", { has_pr: false });
	});

	test("reports the workers-viewed event once with the count", () => {
		childrenQuery.data = [childView({}), childView({ id: "child-2" })];
		const { rerender } = renderSection();
		rerender(<TooltipProvider><OrchestratorChildrenSection session={session} /></TooltipProvider>);
		const viewed = captureRendererEvent.mock.calls.filter((c) => c[0] === "ao.renderer.cloud_workers_viewed");
		expect(viewed).toEqual([["ao.renderer.cloud_workers_viewed", { worker_count: 2 }]]);
	});
});
