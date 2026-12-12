import { useState, type ReactElement } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render as rtlRender, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { agentReadiness } from "../test/agent-readiness-fixtures";
import { TooltipProvider } from "./ui/tooltip";

function render(ui: ReactElement) {
	return rtlRender(<TooltipProvider>{ui}</TooltipProvider>);
}

const {
	getMock,
	patchMock,
	postMock,
	navigateMock,
	closeSettingsMock,
	openGlobalSettingsMock,
	setOrchestratorReplacementErrorMock,
	captureOrchestratorReplacementFailureMock,
	ensureAgentReadinessMock,
	trackerIntakeGate,
} = vi.hoisted(() => ({
	getMock: vi.fn(),
	patchMock: vi.fn(),
	postMock: vi.fn(),
	navigateMock: vi.fn(),
	closeSettingsMock: vi.fn(),
	openGlobalSettingsMock: vi.fn(),
	setOrchestratorReplacementErrorMock: vi.fn(),
	captureOrchestratorReplacementFailureMock: vi.fn(),
	ensureAgentReadinessMock: vi.fn(),
	trackerIntakeGate: { enabled: true },
}));

vi.mock("../hooks/useAgentReadinessQuery", async (importOriginal) => {
	const actual = await importOriginal<typeof import("../hooks/useAgentReadinessQuery")>();
	return { ...actual, useEnsureAgentReadiness: ensureAgentReadinessMock };
});

vi.mock("@tanstack/react-router", async (importOriginal) => {
	const actual = await importOriginal<typeof import("@tanstack/react-router")>();
	return {
		...actual,
		useNavigate: () => navigateMock,
	};
});

vi.mock("../stores/ui-store", () => ({
	useUiStore: (selector: (state: Record<string, unknown>) => unknown) =>
		selector({
			closeSettings: closeSettingsMock,
			openGlobalSettings: openGlobalSettingsMock,
			setOrchestratorReplacementError: setOrchestratorReplacementErrorMock,
		}),
}));

vi.mock("../lib/orchestrator-replacement-telemetry", () => ({
	captureOrchestratorReplacementFailure: captureOrchestratorReplacementFailureMock,
}));

vi.mock("../hooks/useSettings", () => ({
	useSettings: () => ({ settings: { trackerIntakeEnabled: trackerIntakeGate.enabled }, isLoading: false, error: undefined }),
}));

vi.mock("../lib/api-client", () => ({
	apiClient: {
		GET: getMock,
		PATCH: patchMock,
		POST: postMock,
	},
	apiErrorCode: (error: unknown) =>
		typeof error === "object" && error !== null && "code" in error
			? String((error as { code: unknown }).code)
			: undefined,
	apiErrorRequestId: (error: unknown) =>
		typeof error === "object" && error !== null && "requestId" in error
			? String((error as { requestId: unknown }).requestId)
			: undefined,
	apiErrorDetails: (error: unknown) =>
		typeof error === "object" && error !== null && "details" in error
			? (error as { details: Record<string, unknown> }).details
			: undefined,
	apiErrorMessage: (error: unknown) => {
		if (error instanceof Error) return error.message;
		if (typeof error === "object" && error !== null && "message" in error) {
			return String((error as { message: unknown }).message);
		}
		return "Request failed";
	},
}));

import { ProjectSettingsForm, type ProjectSettingsSaveState, type ProjectSettingsSection } from "./ProjectSettingsForm";
import { workspaceQueryKey } from "../hooks/useWorkspaceQuery";
import type { WorkspaceSummary } from "../types/workspace";

async function beginEdit(label: string) {
	await userEvent.click(await screen.findByRole("button", { name: `Edit ${label}` }));
	return screen.getByLabelText(label);
}

function TestProjectSettings({
	projectId,
	section,
}: {
	projectId: string;
	section?: ProjectSettingsSection;
}) {
	const [saveState, setSaveState] = useState<ProjectSettingsSaveState>({
		phase: "idle",
	});
	return (
		<>
			<ProjectSettingsForm projectId={projectId} section={section} onSaveState={setSaveState} />
			{saveState.error && <span>{saveState.error}</span>}
			{saveState.phase === "saved" && <span>{"Saved"}</span>}
		</>
	);
}

function renderSettings(projectId = "proj-1", workspaces?: WorkspaceSummary[], section?: ProjectSettingsSection) {
	const queryClient = new QueryClient({
		defaultOptions: {
			queries: { retry: false },
			mutations: { retry: false },
		},
	});
	if (workspaces) {
		queryClient.setQueryData(workspaceQueryKey, workspaces);
	}
	render(
		<QueryClientProvider client={queryClient}>
			<TestProjectSettings projectId={projectId} section={section} />
		</QueryClientProvider>,
	);
	return queryClient;
}

async function chooseOption(trigger: HTMLElement, optionName: string) {
	await userEvent.click(trigger);
	const escaped = optionName.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
	await userEvent.click(await screen.findByRole("menuitem", { name: new RegExp(`^${escaped}$`, "i") }));
}

async function chooseCustomModel(label: string, model: string) {
	await userEvent.click(screen.getByRole("button", { name: label }));
	await userEvent.type(screen.getByRole("searchbox", { name: `Search ${label.toLowerCase()}` }), model);
	await userEvent.click(screen.getByRole("menuitem", { name: `Use “${model}” as a custom model` }));
}

function submitSettings() {
	fireEvent.submit(document.getElementById("project-settings-form")!);
}

async function expectSaveWithoutReplacement() {
	await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
	expect(postMock.mock.calls.filter((call) => call[0] === "/api/v1/orchestrators")).toEqual([]);
	expect(navigateMock).not.toHaveBeenCalled();
	expect(closeSettingsMock).not.toHaveBeenCalled();
}

const agentCatalogResponse = {
	data: {
		agents: [
			agentReadiness("claude-code", "Claude Code"),
			agentReadiness("codex", "Codex"),
			agentReadiness("copilot", "GitHub Copilot"),
			agentReadiness("cursor", "Cursor"),
			agentReadiness("goose", "Goose"),
			agentReadiness("kilocode", "Kilo Code"),
			agentReadiness("kiro", "Kiro", { authentication: "unknown" }),
			agentReadiness("opencode", "OpenCode"),
			agentReadiness("pi", "Pi"),
		],
	},
	error: undefined,
};

function mockProject(project: Record<string, unknown>, agentResponse = agentCatalogResponse) {
	getMock.mockImplementation(async (path: string) => {
		if (path === "/api/v1/agents/readiness") return agentResponse;
		if (path === "/api/v1/agents/{agent}/models") {
			return {
				data: {
					agentId: "test-agent",
					selectionMode: "text",
					models: [],
					allowCustom: true,
					source: "manual",
					fetchedAt: "2026-07-31T00:00:00Z",
					stale: false,
				},
				error: undefined,
			};
		}
		return {
			data: {
				status: "ok",
				project,
			},
			error: undefined,
		};
	});
}

// Model the daemon's object merge at the mocked HTTP boundary; arrays replace.
function mergeConfig(before: Record<string, unknown>, patch: object): Record<string, unknown> {
	const result = { ...before };
	for (const [key, value] of Object.entries(patch)) {
		if (value === null) delete result[key];
		else if (typeof value === "object" && !Array.isArray(value))
			result[key] = mergeConfig(
				typeof result[key] === "object" && result[key] !== null ? Object.fromEntries(Object.entries(result[key])) : {},
				value,
			);
		else result[key] = value;
	}
	return result;
}

beforeEach(() => {
	getMock.mockReset();
	patchMock.mockReset();
	postMock.mockReset();
	navigateMock.mockReset();
	closeSettingsMock.mockReset();
	openGlobalSettingsMock.mockReset();
	setOrchestratorReplacementErrorMock.mockReset();
	captureOrchestratorReplacementFailureMock.mockReset();
	ensureAgentReadinessMock.mockReset();
	trackerIntakeGate.enabled = true;
	patchMock.mockImplementation(
		async (_path: string, request: { body: { displayName?: string; defaultBranch?: string; config?: object } }) => {
			const response = await getMock("/api/v1/projects/{id}");
			const current = response.data.project;
			return {
				data: {
					project: {
						...current,
						...(request.body.displayName ? { name: request.body.displayName } : {}),
						...(request.body.defaultBranch ? { defaultBranch: request.body.defaultBranch } : {}),
						config: mergeConfig(current.config ?? {}, request.body.config ?? {}),
					},
				},
			};
		},
	);
	postMock.mockResolvedValue({
		data: { orchestrator: { id: "proj-1-orch-2" } },
		error: undefined,
		response: { status: 200 },
	});
});

describe("ProjectSettingsForm", () => {
	it("waits for explicit Save before PATCHing a changed project setting", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
				autoReview: false,
			},
		});

		renderSettings();
		await userEvent.click(await screen.findByRole("switch", { name: "Auto review PRs" }));
		await new Promise((resolve) => setTimeout(resolve, 2000));
		expect(patchMock).not.toHaveBeenCalled();
		submitSettings();
		await waitFor(() => expect(patchMock).toHaveBeenCalledWith("/api/v1/projects/{id}/settings", expect.objectContaining({
			body: expect.objectContaining({ config: expect.objectContaining({ autoReview: true }) }),
		})));
	});

	it.each([
		{ field: "Worker agent", selectedAgent: "codex", selectedLabel: "Codex" },
		{ field: "Orchestrator agent", selectedAgent: "claude-code", selectedLabel: "Claude Code" },
	])("shows the New Task agent list and opens management from $field", async ({ field, selectedAgent, selectedLabel }) => {
		const project = {
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
				reviewers: [{ harness: "codex" }],
			},
		};
		mockProject(project, {
			data: {
				agents: [
					agentReadiness("claude-code", "Claude Code", { authentication: "unauthorized" }),
					agentReadiness("codex", "Codex", { authentication: "unauthorized" }),
					agentReadiness("cursor", "Cursor"),
					agentReadiness("opencode", "OpenCode"),
				],
			},
			error: undefined,
		});

		renderSettings("proj-1", undefined, "agents");
		const trigger = await screen.findByRole("button", { name: field });
		await userEvent.click(trigger);
		expect((await screen.findAllByRole("menuitem")).map((option) => option.textContent)).toEqual([
			"Cursor",
			"OpenCode",
			"Manage agents…",
		]);
		await userEvent.click(screen.getByRole("menuitem", { name: "Manage agents…" }));
		await waitFor(() => expect(openGlobalSettingsMock).toHaveBeenCalled());

		expect(openGlobalSettingsMock).toHaveBeenCalledWith("harness", { focusAgentId: selectedAgent, harnessView: "local", preserveProject: true });
		expect(trigger).toHaveTextContent(selectedLabel);
	});

	it("ensures agent readiness in the background without manual refresh buttons", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings("proj-1", undefined, "agents");

		await waitFor(() =>
			expect(ensureAgentReadinessMock).toHaveBeenCalledWith(
				expect.objectContaining({
					agentIds: ["codex", "claude-code", ""],
					enabled: true,
				}),
			),
		);
		expect(ensureAgentReadinessMock).toHaveBeenCalledWith({ hostId: undefined });
		expect(screen.getByRole("button", { name: "Worker approval" })).toHaveTextContent("Auto");
		expect(screen.queryByRole("button", { name: "Refresh agents" })).not.toBeInTheDocument();
		expect(screen.queryByRole("button", { name: "Refresh worker model list" })).not.toBeInTheDocument();
		expect(screen.queryByRole("button", { name: "Refresh orchestrator model list" })).not.toBeInTheDocument();
	});

	it("does not have its own close button (dialog handles closing)", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings();
		await screen.findByRole("button", { name: "Edit Project name" });

		// Close button is now in SettingsDialog, not in the form itself
		expect(screen.queryByRole("button", { name: "Close settings" })).not.toBeInTheDocument();
		expect(navigateMock).not.toHaveBeenCalled();
	});

	it("shows the project name as text with a pencil until edit is clicked", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings();

		expect(await screen.findByRole("button", { name: "Edit Project name" })).toHaveTextContent("Project One");
		expect(screen.queryByRole("textbox", { name: "Project name" })).not.toBeInTheDocument();

		await userEvent.click(screen.getByRole("button", { name: "Edit Project name" }));
		expect(screen.getByRole("textbox", { name: "Project name" })).toHaveValue("Project One");
		expect(screen.queryByRole("button", { name: "Edit Project name" })).not.toBeInTheDocument();

		await userEvent.keyboard("{Escape}");
		expect(await screen.findByRole("button", { name: "Edit Project name" })).toBeInTheDocument();
		expect(screen.queryByRole("textbox", { name: "Project name" })).not.toBeInTheDocument();
	});

	it("does not navigate on Escape (dialog handles closing)", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings();
		await screen.findByRole("button", { name: "Edit Project name" });

		await userEvent.keyboard("{Escape}");

		// Escape is handled by the Radix Dialog in SettingsDialog, not the form
		expect(navigateMock).not.toHaveBeenCalled();
	});

	it("preserves workspace repository detail when the settings response omits it", async () => {
		const project = {
			id: "workspace", name: "Workspace", kind: "workspace", path: "/repo/workspace", repo: "", defaultBranch: "main",
			config: { worker: { agent: "codex" }, orchestrator: { agent: "claude-code" } },
		};
		const workspaceRepos = [{ name: "API backend", relativePath: "services/api", repo: "https://github.com/acme/api" }];
		mockProject({ ...project, workspaceRepos });
		// PATCH returns projectFromRow; only GET enriches workspaceRepos.
		patchMock.mockResolvedValueOnce({ data: { project: { ...project, name: "Renamed workspace" } } });
		const client = renderSettings("workspace");
		expect(await screen.findByText("API backend")).toBeInTheDocument();
		const name = await beginEdit("Project name");
		await userEvent.clear(name);
		await userEvent.type(name, "Renamed workspace");
		submitSettings();
		await screen.findByText("Saved");
		expect(screen.queryByText("API backend")).not.toBeNull();
		expect(client.getQueryData(["project", "workspace"])).toMatchObject({ name: "Renamed workspace", workspaceRepos });
		expect(patchMock).toHaveBeenCalledExactlyOnceWith("/api/v1/projects/{id}/settings", {
			params: { path: { id: "workspace" } },
			body: { displayName: "Renamed workspace", expected: { displayName: "Workspace" } },
		});
		await expectSaveWithoutReplacement();
	});

	it("atomically saves the project display name and config without changing its stable ID", async () => {
		mockProject({
			id: "tg_content_factory_5863f66be3",
			name: "tg_content_factory_5863f66be3",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings("tg_content_factory_5863f66be3");

		const projectName = await beginEdit("Project name");
		await userEvent.clear(projectName);
		await userEvent.type(projectName, "TG Content Factory");
		submitSettings();

		await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
		expect(patchMock).toHaveBeenCalledWith("/api/v1/projects/{id}/settings", {
			params: { path: { id: "tg_content_factory_5863f66be3" } },
			body: expect.objectContaining({ displayName: "TG Content Factory" }),
		});
		expect(screen.getByLabelText("Project name")).toHaveValue("TG Content Factory");
	});

	it("renders git scp-style remotes as clickable https links", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "git@github.com:acme/project-one.git",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings();

		const repoLink = await screen.findByRole("link", { name: "git@github.com:acme/project-one.git" });
		expect(repoLink).toHaveAttribute("href", "https://github.com/acme/project-one");
	});

	it("renders self-managed GitLab nested-group remotes with host and full namespace", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "git@gitlab.company.com:eng/platform/agent-ops.git",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings();

		const repoLink = await screen.findByRole("link", {
			name: "git@gitlab.company.com:eng/platform/agent-ops.git",
		});
		expect(repoLink).toHaveAttribute("href", "https://gitlab.company.com/eng/platform/agent-ops");
	});

	it("renders ssh remotes as clickable https links", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "ssh://git@github.com/acme/project-one.git",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings();

		const repoLink = await screen.findByRole("link", { name: "ssh://git@github.com/acme/project-one.git" });
		expect(repoLink).toHaveAttribute("href", "https://github.com/acme/project-one");
	});

	it("saves Codex effort from the effort chip beside the model picker", async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents") return agentCatalogResponse;
			if (path === "/api/v1/agents/{agent}/models") return { data: {
				agent: "codex", selectionMode: "catalog", allowCustom: false,
				models: [{ id: "gpt-test", label: "GPT Test", isDefault: true, efforts: ["low", "high"] }],
			} };
			return { data: { status: "ok", project: {
				id: "proj-1", name: "Project One", kind: "single_repo", path: "/repo/project-one",
				repo: "", defaultBranch: "main", config: {
					worker: { agent: "codex", agentConfig: { model: "gpt-test", effort: "high" } },
					orchestrator: { agent: "claude-code" },
				},
			} } };
		});
		renderSettings("proj-1", undefined, "agents");
		const picker = await screen.findByRole("button", { name: "Worker model" });
		await waitFor(() => expect(picker).toHaveTextContent("GPT Test"));
		expect(picker).not.toHaveTextContent("High");
		const effort = screen.getByRole("button", { name: "Worker Effort" });
		expect(effort).toHaveTextContent("High");
		await userEvent.click(effort);
		await userEvent.click(screen.getByRole("menuitemradio", { name: "Low" }));
		submitSettings();
		await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
		expect(patchMock.mock.calls[0][1].body).toEqual({
			config: { worker: { agentConfig: { effort: "low" } } },
			expected: { config: { worker: { agentConfig: { effort: "high" } } } },
		});
	});

 it("does not pin an implicit reviewer when changing a worker with saved model and effort", async () => {
  mockProject({id:"proj-1",name:"Project One",kind:"single_repo",path:"/repo/project-one",repo:"",config:{worker:{agent:"codex",agentConfig:{model:"gpt-test",effort:"high"}},orchestrator:{agent:"claude-code"}}});
  const get=getMock.getMockImplementation()!;
  getMock.mockImplementation(async(path:string)=>path==="/api/v1/agents/{agent}/models"?{data:{selectionMode:"catalog",allowCustom:true,models:[{id:"gpt-test",label:"GPT Test",efforts:["low","high"],defaultEffort:"high"}]}}:get(path));
  renderSettings("proj-1",undefined,"agents");
  await screen.findByRole("button",{name:"Worker model"});
  await chooseCustomModel("Worker model","my-model");
  await waitFor(()=>expect(screen.getByRole("button",{name:"Reviewer model"})).toHaveTextContent("my-model"));
  submitSettings();await waitFor(()=>expect(patchMock).toHaveBeenCalledOnce());
  expect(patchMock.mock.calls[0][1].body.config).not.toHaveProperty("reviewers");
 });

	it("saves Claude effort from the effort chip beside the model picker", async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents") return agentCatalogResponse;
			if (path === "/api/v1/agents/{agent}/models") return { data: {
				agent: "claude-code", selectionMode: "catalog", allowCustom: false,
				models: [{ id: "claude-opus", label: "Claude Opus", isDefault: true, efforts: ["medium", "high"] }],
			} };
			return { data: { status: "ok", project: {
				id: "proj-1", name: "Project One", kind: "single_repo", path: "/repo/project-one",
				repo: "", defaultBranch: "main", config: {
					worker: { agent: "claude-code", agentConfig: { model: "claude-opus" } },
					orchestrator: { agent: "codex" },
				},
			} } };
		});
		renderSettings("proj-1", undefined, "agents");
		const picker = await screen.findByRole("button", { name: "Worker model" });
		await waitFor(() => expect(picker).toHaveTextContent("Opus"));
		expect(picker).not.toHaveTextContent("Claude");
		expect(picker).not.toHaveTextContent("Medium");
		await userEvent.click(picker);
		expect(screen.getByRole("menuitem", { name: "Opus" })).toBeInTheDocument();
		expect(screen.queryByRole("menuitem", { name: /Reasoning effort/ })).not.toBeInTheDocument();
		await userEvent.keyboard("{Escape}");
		const effort = screen.getByRole("button", { name: "Worker Effort" });
		expect(effort).toHaveTextContent("Medium");
		await userEvent.click(effort);
		await userEvent.click(screen.getByRole("menuitemradio", { name: "High" }));
		submitSettings();
		await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
		expect(patchMock.mock.calls[0][1].body.config.worker.agentConfig).toEqual({ effort: "high" });
	});

	it("keeps a saved effort the model no longer lists visible and clearable", async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents") return agentCatalogResponse;
			if (path === "/api/v1/agents/{agent}/models") return { data: {
				agent: "claude-code", selectionMode: "catalog", allowCustom: false,
				models: [{ id: "claude-haiku", label: "Claude Haiku", isDefault: true, efforts: [] }],
			} };
			return { data: { status: "ok", project: {
				id: "proj-1", name: "Project One", kind: "single_repo", path: "/repo/project-one",
				repo: "", defaultBranch: "main", config: {
					worker: { agent: "claude-code", agentConfig: { model: "claude-haiku", effort: "max" } },
					orchestrator: { agent: "codex" },
				},
			} } };
		});
		renderSettings("proj-1", undefined, "agents");
		await screen.findByText(/Worker model tuning is no longer supported/);
		const effort = screen.getByRole("button", { name: "Worker Effort" });
		expect(effort).toHaveTextContent("Max");
		await userEvent.click(effort);
		expect(screen.getByRole("menuitem", { name: "Max (unavailable)" })).toHaveAttribute("aria-disabled", "true");
		await userEvent.click(screen.getByRole("menuitem", { name: "Clear effort" }));
		await waitFor(() => expect(screen.queryByText(/Worker model tuning is no longer supported/)).not.toBeInTheDocument());
		submitSettings();
		await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
		expect(patchMock.mock.calls[0][1].body.config.worker.agentConfig?.effort).toBeNull();
	});

	it("keeps a saved effort as current when the listed model reports no efforts", async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents") return agentCatalogResponse;
			if (path === "/api/v1/agents/{agent}/models") return { data: {
				agent: "claude-code", selectionMode: "catalog", allowCustom: false,
				models: [{ id: "claude-haiku", label: "Claude Haiku", isDefault: true }],
			} };
			return { data: { status: "ok", project: {
				id: "proj-1", name: "Project One", kind: "single_repo", path: "/repo/project-one",
				repo: "", defaultBranch: "main", config: {
					worker: { agent: "claude-code", agentConfig: { model: "claude-haiku", effort: "max" } },
					orchestrator: { agent: "codex" },
				},
			} } };
		});
		renderSettings("proj-1", undefined, "agents");
		await waitFor(() => expect(screen.getByRole("button", { name: "Worker model" })).toHaveTextContent("Haiku"));
		expect(screen.queryByText(/Worker model tuning is no longer supported/)).not.toBeInTheDocument();
		const effort = screen.getByRole("button", { name: "Worker Effort" });
		expect(effort).toHaveTextContent("Max");
		await userEvent.click(effort);
		expect(screen.getByRole("menuitem", { name: "Current effort: Max" })).toHaveAttribute("aria-disabled", "true");
		expect(screen.queryByRole("menuitem", { name: "Max (unavailable)" })).not.toBeInTheDocument();
	});

	it("shows Claude's permission setting and preserves saved permission modes", async () => {
		mockProject({
			id: "proj-1", name: "Project One", kind: "single_repo", path: "/repo/project-one",
			repo: "", defaultBranch: "main", config: {
				worker: { agent: "codex", agentConfig: { permissions: "default" } },
				orchestrator: { agent: "claude-code", agentConfig: { permissions: "default" } },
			},
		});
		renderSettings("proj-1", undefined, "agents");
		const worker = await screen.findByRole("button", { name: "Worker approval" });
		const orchestrator = screen.getByRole("button", { name: "Orchestrator approval" });
		expect(worker).toHaveTextContent("Bypass permissions");
		expect(orchestrator).toHaveTextContent("Use Claude permissions");
		await userEvent.click(worker);
		expect(screen.getAllByRole("menuitem").map((item) => item.textContent)).toEqual([
			"Auto", "Accept edits", "Bypass permissions",
		]);
		await userEvent.keyboard("{Escape}");
		await userEvent.click(orchestrator);
		expect(screen.getAllByRole("menuitem").map((item) => item.textContent)).toEqual([
			"Use Claude permissions", "Auto", "Accept edits", "Bypass permissions",
		]);
		await userEvent.keyboard("{Escape}");
		submitSettings();
		expect(patchMock).not.toHaveBeenCalled();
	});

	it("can switch back to Claude's own permission setting", async () => {
		mockProject({
			id: "proj-1", name: "Project One", kind: "single_repo", path: "/repo/project-one",
			repo: "", defaultBranch: "main", config: {
				worker: { agent: "claude-code", agentConfig: { permissions: "accept-edits" } },
				orchestrator: { agent: "claude-code" },
			},
		});
		renderSettings("proj-1", undefined, "agents");
		const worker = await screen.findByRole("button", { name: "Worker approval" });
		expect(worker).toHaveTextContent("Accept edits");
		await userEvent.click(worker);
		await userEvent.click(screen.getByRole("menuitem", { name: "Use Claude permissions" }));
		expect(worker).toHaveTextContent("Use Claude permissions");
		submitSettings();
		await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
		expect(patchMock.mock.calls[0][1].body.config.worker.agentConfig.permissions).toBe("default");
	});

	it("shows Auto for unset permissions without saving an override", async () => {
		mockProject({
			id: "proj-1", name: "Project One", kind: "single_repo", path: "/repo/project-one",
			repo: "", defaultBranch: "main", config: {
				worker: { agent: "claude-code" },
				orchestrator: { agent: "claude-code" },
			},
		});
		renderSettings("proj-1", undefined, "agents");
		expect(await screen.findByRole("button", { name: "Worker approval" })).toHaveTextContent("Auto");
		submitSettings();
		expect(patchMock).not.toHaveBeenCalled();
	});

	it("resolves a legacy mode value to the catalog's marked mode", async () => {
		const project = {
			id: "proj-1", name: "Project One", kind: "single_repo", path: "/repo/project-one",
			repo: "", defaultBranch: "main", config: {
				worker: { agent: "amp", agentConfig: { mode: "default" } },
				orchestrator: { agent: "claude-code" },
			},
		};
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents/readiness") return agentCatalogResponse;
			if (path === "/api/v1/agents/{agent}/models") return { data: {
				agentId: "amp", selectionMode: "mode", models: [
					{ id: "low", label: "Low", isDefault: true },
					{ id: "high", label: "High" },
				],
			} };
			return { data: { status: "ok", project } };
		});
		renderSettings("proj-1", undefined, "agents");
		expect(await screen.findByRole("button", { name: "Worker mode" })).toHaveTextContent("Low");
	});

	function mockAmpWorker(agentConfig: Record<string, string>, models: Array<{ id: string; label: string; isDefault?: boolean }>) {
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents" || path === "/api/v1/agents/readiness") return agentCatalogResponse;
			if (path === "/api/v1/agents/{agent}/models") return { data: { agentId: "amp", selectionMode: "mode", models } };
			return { data: { status: "ok", project: {
				id: "proj-1", name: "Project One", kind: "single_repo", path: "/repo/project-one",
				repo: "", defaultBranch: "main", config: {
					worker: { agent: "amp", agentConfig },
					orchestrator: { agent: "claude-code" },
				},
			} } };
		});
	}

	it("shows Amp's model as Auto and saves its marked mode as unset", async () => {
		mockAmpWorker({ mode: "high", model: "stale-model" }, [
			{ id: "low", label: "Low", isDefault: true },
			{ id: "high", label: "High" },
		]);
		renderSettings("proj-1", undefined, "agents");
		const mode = await screen.findByRole("button", { name: "Worker mode" });
		expect(mode).toHaveTextContent("High");
		expect(mode.parentElement).toHaveTextContent(/^Auto/);
		await userEvent.click(mode);
		expect(screen.getAllByRole("menuitemradio").map((item) => item.textContent)).toEqual(["Low", "High"]);
		expect(screen.queryByRole("menuitem", { name: "Use agent mode" })).not.toBeInTheDocument();
		await userEvent.click(screen.getByRole("menuitemradio", { name: "Low" }));
		submitSettings();
		await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
		const saved = patchMock.mock.calls[0][1].body.config.worker.agentConfig;
		expect(saved?.mode).toBeNull();
		expect(saved?.model).toBeNull();
	});

	it("names Amp's own default when no mode is marked and can return to it", async () => {
		mockAmpWorker({ mode: "high" }, [
			{ id: "low", label: "Low" },
			{ id: "high", label: "High" },
		]);
		renderSettings("proj-1", undefined, "agents");
		const mode = await screen.findByRole("button", { name: "Worker mode" });
		expect(mode).toHaveTextContent("High");
		await userEvent.click(mode);
		await userEvent.click(screen.getByRole("menuitem", { name: "Use agent mode" }));
		await waitFor(() => expect(screen.getByRole("button", { name: "Worker mode" })).toHaveTextContent("Agent default"));
		await userEvent.click(screen.getByRole("button", { name: "Worker mode" }));
		expect(screen.getByRole("menuitemradio", { name: "Low" })).toHaveAttribute("aria-checked", "false");
		expect(screen.getByRole("menuitemradio", { name: "High" })).toHaveAttribute("aria-checked", "false");
		expect(screen.queryByRole("menuitem", { name: "Use agent mode" })).not.toBeInTheDocument();
		await userEvent.keyboard("{Escape}");
		submitSettings();
		await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
		expect(patchMock.mock.calls[0][1].body.config.worker.agentConfig?.mode).toBeNull();
	});

	it("keeps a Cursor model's effort inside the model menu", async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents" || path === "/api/v1/agents/readiness") return agentCatalogResponse;
			if (path === "/api/v1/agents/{agent}/models") return { data: {
				agent: "cursor", selectionMode: "catalog", allowCustom: false,
				models: [
					{ id: "claude-opus-4-8-high", label: "Claude Opus 4.8 High", isDefault: true },
					{ id: "claude-opus-4-8-low", label: "Claude Opus 4.8 Low" },
				],
			} };
			return { data: { status: "ok", project: {
				id: "proj-1", name: "Project One", kind: "single_repo", path: "/repo/project-one",
				repo: "", defaultBranch: "main", config: {
					worker: { agent: "cursor", agentConfig: { model: "claude-opus-4-8-high" } },
					orchestrator: { agent: "claude-code" },
				},
			} } };
		});
		renderSettings("proj-1", undefined, "agents");
		const picker = await screen.findByRole("button", { name: "Worker model" });
		await waitFor(() => expect(picker).toBeEnabled());
		expect(screen.queryByRole("button", { name: "Worker Effort" })).not.toBeInTheDocument();
		await userEvent.click(picker);
		expect(screen.getByRole("menuitem", { name: /Reasoning effort/ })).toBeInTheDocument();
	});

	it("loads agents fields and saves without dropping hidden workflow config", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "git@github.com:acme/project-one.git",
			defaultBranch: "main",
			config: {
				canonicalRepoURL: "https://github.com/upstream/project-one",
				defaultBranch: "develop",
				sessionPrefix: "po",
				env: { FOO: "bar" },
				symlinks: [".env"],
				postCreate: ["npm install"],
				worker: {
					agent: "codex",
					agentConfig: { model: "worker-model" },
				},
				orchestrator: { agent: "claude-code" },
				agentConfig: {
					model: "claude-opus-4-5",
					permissions: "auto",
				},
				reviewers: [{ harness: "claude-code" }],
			},
		});

		renderSettings("proj-1", undefined, "agents");

		expect(screen.queryByLabelText("Default branch")).not.toBeInTheDocument();
		expect(await screen.findByRole("button", { name: "Worker model" })).toHaveTextContent("worker-model");
		expect(screen.getByRole("button", { name: "Orchestrator model" })).toHaveTextContent("claude-opus-4-5");

		const workerAgent = screen.getByRole("button", { name: "Worker agent" });
		const orchestratorAgent = screen.getByRole("button", { name: "Orchestrator agent" });
		const permissionMode = screen.getByRole("button", { name: "Worker approval" });
		// The trigger shows the raw harness id until the agent catalog resolves,
		// then its label ("codex" -> "Codex"). Both prove the configured value;
		// exactly which one is on screen depends on unrelated query timing.
		expect(workerAgent).toHaveTextContent(/^codex$/i);
		expect(orchestratorAgent).toHaveTextContent(/^claude[- ]code$/i);
		expect(permissionMode).toHaveTextContent("Auto");

		await chooseOption(workerAgent, "OpenCode");
		await chooseOption(orchestratorAgent, "Goose");
		await chooseCustomModel("Worker model", "openai/gpt-5.4");
		await chooseCustomModel("Orchestrator model", "anthropic/claude-sonnet");

		submitSettings();

		await waitFor(() => expect(patchMock).toHaveBeenCalled());
		expect(patchMock.mock.calls[0][1].body).toEqual({
			config: {
				worker: { agent: "opencode", agentConfig: { model: "openai/gpt-5.4" } },
				orchestrator: { agent: "goose", agentConfig: { model: "anthropic/claude-sonnet" } },
			},
			expected: {
				config: {
					worker: { agent: "codex", agentConfig: { model: "worker-model" } },
					orchestrator: { agent: "claude-code", agentConfig: { model: null } },
				},
			},
		});
		expect(postMock).not.toHaveBeenCalled();
		expect(await screen.findByText("Saved")).toBeInTheDocument();
	}, 20_000);

	it("loads workflow fields correctly", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "git@github.com:acme/project-one.git",
			defaultBranch: "main",
			config: {
				defaultBranch: "develop",
				sessionPrefix: "po",
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
				reviewers: [{ harness: "claude-code" }],
			},
		});

		renderSettings("proj-1", undefined, "general");

		expect(await beginEdit("Default branch")).toHaveValue("develop");
		await userEvent.keyboard("{Escape}");
		expect(await beginEdit("Session prefix")).toHaveValue("po");
	});

	it("loads and saves the project auto review setting", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "git@github.com:acme/project-one.git",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
				autoReview: true,
			},
		});

		renderSettings("proj-1", undefined, "general");

		const toggle = await screen.findByRole("switch", { name: "Auto review PRs" });
		expect(toggle).toBeChecked();

		await userEvent.click(toggle);
		expect(toggle).not.toBeChecked();

		submitSettings();

		await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
		const request = patchMock.mock.calls[0]?.[1];
		expect(request?.body.config.autoReview).toBe(false);
	});

	it("loads and saves whether workers request an AO review", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "git@github.com:acme/project-one.git",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings("proj-1", undefined, "general");

		const toggle = await screen.findByRole("switch", { name: "Workers request a built-in review" });
		expect(toggle).not.toBeChecked();

		await userEvent.click(toggle);
		expect(toggle).toBeChecked();

		submitSettings();

		await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
		const request = patchMock.mock.calls[0]?.[1];
		expect(request?.body.config.workersRequestReview).toBe(true);
		expect(request?.body.config.reviewers).toBeUndefined();
	});

	// With no reviewer configured the daemon reviews with the default worker
	// agent and its model, so the reviewer row must show that model.
	it("shows the default worker model as the inherited reviewer model", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex", agentConfig: { model: "worker-model" } },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings("proj-1", undefined, "agents");

		expect(await screen.findByRole("button", { name: "Reviewer agent" })).toHaveTextContent("Codex");
		expect(await screen.findByRole("button", { name: "Reviewer model" })).toHaveTextContent("worker-model");
	});

	it("keeps the automatic default branch unpinned when saving other settings", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "git@github.com:acme/project-one.git",
			defaultBranch: "trunk",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings("proj-1", undefined, "general");

		expect(await beginEdit("Default branch")).toHaveValue("auto");
		await userEvent.keyboard("{Escape}");
		await userEvent.type(await beginEdit("Session prefix"), "new-prefix");
		submitSettings();

		await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
		const request = patchMock.mock.calls[0]?.[1];
		expect(request?.body.config.defaultBranch).toBeUndefined();
	});

	it("shows the full model catalog again after selecting a model", async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents/readiness") return agentCatalogResponse;
			if (path === "/api/v1/agents/{agent}/models") {
				return {
					data: {
						agentId: "codex",
						selectionMode: "catalog",
						models: [
							{ id: "gpt-5.6-sol", label: "GPT-5.6 Sol", isDefault: true },
							{ id: "gpt-5.5", label: "GPT-5.5" },
							{ id: "gpt-5.4", label: "GPT-5.4" },
						],
						allowCustom: true,
						source: "official-catalog",
						fetchedAt: "2026-07-31T00:00:00Z",
						stale: false,
					},
					error: undefined,
				};
			}
			return {
				data: {
					status: "ok",
					project: {
						id: "proj-1",
						name: "Project One",
						kind: "single_repo",
						path: "/repo/project-one",
						repo: "",
						defaultBranch: "main",
						config: {
							worker: { agent: "codex" },
							orchestrator: { agent: "codex" },
						},
					},
				},
				error: undefined,
			};
		});

		renderSettings("proj-1", undefined, "agents");

		const workerModel = await screen.findByRole("button", { name: "Worker model" });
		await userEvent.click(workerModel);
		expect(screen.getByRole("searchbox", { name: "Search worker model" })).toBeInTheDocument();
		expect(screen.queryByRole("menuitem", { name: "Enter model ID…" })).not.toBeInTheDocument();
		await userEvent.click(screen.getByRole("menuitem", { name: /GPT-5\.4/ }));
		expect(workerModel).toHaveTextContent("GPT-5.4");

		await userEvent.click(workerModel);
		expect(await screen.findByRole("menuitem", { name: /GPT-5\.6 Sol/ })).toBeInTheDocument();
		expect(screen.getByRole("menuitem", { name: /GPT-5\.5/ })).toBeInTheDocument();
		expect(screen.getByRole("menuitem", { name: /GPT-5\.4/ })).toBeInTheDocument();
		expect(screen.getByRole("searchbox", { name: "Search worker model" })).toBeInTheDocument();
	});

	it("does not allow arbitrary model text for configured-only agents", async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents") return agentCatalogResponse;
			if (path === "/api/v1/agents/{agent}/models") {
				return {
					data: {
						agentId: "opencode",
						selectionMode: "catalog",
						models: [],
						customModelEntry: "configured",
						allowCustom: false,
						source: "manual",
						fetchedAt: "2026-08-29T00:00:00Z",
						stale: false,
					},
					error: undefined,
				};
			}
			return {
				data: {
					status: "ok",
					project: {
						id: "proj-1",
						name: "Project One",
						kind: "single_repo",
						path: "/repo/project-one",
						repo: "",
						defaultBranch: "main",
						config: { worker: { agent: "opencode" }, orchestrator: { agent: "opencode" } },
					},
				},
				error: undefined,
			};
		});

		renderSettings("proj-1", undefined, "agents");

		const workerModel = await screen.findByRole("button", { name: "Worker model" });
		expect(screen.queryByRole("textbox", { name: "Worker model" })).not.toBeInTheDocument();
		await userEvent.click(workerModel);
		expect(screen.getByText("Configure the model in opencode, then refresh.")).toBeInTheDocument();
	});


	it("preserves existing reviewer-only config fields when saving project settings", async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents/readiness") return agentCatalogResponse;
			return {
				data: {
					status: "ok",
					project: {
						id: "proj-1",
						name: "Project One",
						kind: "single_repo",
						path: "/repo/project-one",
						repo: "",
						defaultBranch: "main",
						config: {
							worker: { agent: "codex" },
							orchestrator: { agent: "claude-code" },
							reviewers: [
								{ harness: "codex", agentConfig: { model: "gpt-5", permissions: "bypass-permissions" } },
							],
						},
					},
				},
				error: undefined,
			};
		});

		const client = renderSettings("proj-1");
		const name = await beginEdit("Project name");
		await userEvent.clear(name);
		await userEvent.type(name, "Renamed");
		submitSettings();
		await waitFor(() => expect(patchMock).toHaveBeenCalledOnce());
		expect(patchMock.mock.calls[0][1].body).toEqual({ displayName: "Renamed", expected: { displayName: "Project One" } });
		expect(client.getQueryData(["project", "proj-1"])).toMatchObject({
			config: { reviewers: [{ harness: "codex", agentConfig: { model: "gpt-5", permissions: "bypass-permissions" } }] },
		});
	});

	it("clears the saved reviewer model and reviewer-only config when switching the project reviewer harness", async () => {
		getMock.mockImplementation(async (path: string, init?: { params?: { path?: { agent?: string } } }) => {
			if (path === "/api/v1/agents/readiness") return agentCatalogResponse;
			if (path === "/api/v1/agents/{agent}/models") {
				const agent = init?.params?.path?.agent;
				if (agent === "codex") {
					return {
						data: {
							agentId: "codex",
							selectionMode: "catalog",
							models: [
								{ id: "gpt-5", label: "GPT-5", isDefault: true },
								{ id: "gpt-5-mini", label: "GPT-5 Mini" },
							],
							allowCustom: true,
							source: "official-catalog",
							fetchedAt: "2026-08-30T00:00:00Z",
							stale: false,
						},
						error: undefined,
					};
				}
				return {
					data: {
						agentId: agent ?? "unknown",
						selectionMode: "text",
						models: [],
						allowCustom: true,
						source: "manual",
						fetchedAt: "2026-08-30T00:00:00Z",
						stale: false,
					},
					error: undefined,
				};
			}
			return {
				data: {
					status: "ok",
					project: {
						id: "proj-1",
						name: "Project One",
						kind: "single_repo",
						path: "/repo/project-one",
						repo: "",
						defaultBranch: "main",
						config: {
							worker: { agent: "codex" },
							orchestrator: { agent: "claude-code" },
							reviewers: [
								{ harness: "codex", agentConfig: { permissions: "bypass-permissions" } },
							],
						},
					},
				},
				error: undefined,
			};
		});

		renderSettings("proj-1", undefined, "agents");

		const reviewer = await screen.findByRole("button", { name: "Reviewer agent" });
		await userEvent.click(reviewer);
		const codexOption = (await screen.findAllByRole("menuitem")).find((option) => option.textContent?.includes("Codex"));
		expect(codexOption).toBeTruthy();
		await userEvent.click(codexOption!);
		await userEvent.click(await screen.findByRole("button", { name: "Reviewer model" }));
		await userEvent.click(await screen.findByRole("menuitem", { name: /GPT-5 Mini/i }));
		expect(reviewer).toHaveTextContent("Codex");
		expect(screen.getByRole("button", { name: "Reviewer model" })).toHaveTextContent("GPT-5 Mini");

		await chooseOption(reviewer, "OpenCode");
		expect(reviewer).toHaveTextContent("OpenCode");

		submitSettings();

		await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
		expect(patchMock).toHaveBeenCalledWith("/api/v1/projects/{id}/settings", {
			params: { path: { id: "proj-1" } },
			body: expect.objectContaining({
				config: expect.objectContaining({
					reviewers: [
						expect.objectContaining({
							harness: "opencode",
							agentConfig: undefined,
						}),
					],
				}),
			}),
		});
	});

	it("shows a warning when background model revalidation fails", async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents/readiness") return agentCatalogResponse;
			if (path === "/api/v1/agents/{agent}/models") {
				return {
					data: {
						agentId: "codex",
						selectionMode: "catalog",
						models: [{ id: "gpt-5.6-sol", label: "GPT-5.6 Sol" }],
						allowCustom: true,
						source: "official-catalog",
						fetchedAt: "2026-07-31T00:00:00Z",
						validatedAt: "2026-07-31T00:00:00Z",
						refreshRecommended: true,
						stale: false,
					},
					error: undefined,
				};
			}
			return {
				data: {
					status: "ok",
					project: {
						id: "proj-1",
						name: "Project One",
						kind: "single_repo",
						path: "/repo/project-one",
						repo: "",
						defaultBranch: "main",
						config: {
							worker: { agent: "codex" },
							orchestrator: { agent: "codex" },
						},
					},
				},
				error: undefined,
			};
		});
		postMock.mockResolvedValue({ data: undefined, error: { message: "model refresh unavailable" } });

		renderSettings("proj-1", undefined, "agents");

		await waitFor(() => expect(screen.getAllByText("model refresh unavailable")).toHaveLength(3));
		expect(screen.getByRole("button", { name: "Worker model" })).toHaveTextContent("Select model");
	});

	it("keeps cached models visible while revalidating each account role independently", async () => {
		const cachedCatalog = {
			agentId: "codex",
			selectionMode: "catalog" as const,
			models: [{ id: "gpt-5.6-sol", label: "GPT-5.6 Sol" }],
			allowCustom: true,
			source: "official-catalog",
			fetchedAt: "2026-07-31T00:00:00Z",
			validatedAt: "2026-07-31T00:00:00Z",
			refreshRecommended: true,
			stale: false,
		};
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents/readiness") return agentCatalogResponse;
			if (path === "/api/v1/agents/{agent}/models") return { data: cachedCatalog, error: undefined };
			return {
				data: {
					status: "ok",
					project: {
						id: "proj-1",
						name: "Project One",
						kind: "single_repo",
						path: "/repo/project-one",
						repo: "",
						defaultBranch: "main",
						config: {
							worker: { agent: "codex" },
							orchestrator: { agent: "codex" },
						},
					},
				},
				error: undefined,
			};
		});
		postMock.mockResolvedValue({
			data: { ...cachedCatalog, refreshRecommended: false, validatedAt: "2026-08-03T00:00:00Z" },
			error: undefined,
		});

		renderSettings("proj-1", undefined, "agents");

		expect(await screen.findByRole("button", { name: "Worker model" })).toHaveTextContent("Select model");
        await waitFor(() => expect(postMock).toHaveBeenCalledTimes(3));
        for (const role of ["worker", "orchestrator", "reviewer"]) {
            expect(postMock).toHaveBeenCalledWith("/api/v1/agents/{agent}/models/refresh", {
                params: { path: {agent:"codex"}, query: { projectId: role === "orchestrator" ? "proj-1" : undefined, role, agentAccountId:undefined, revalidate:true } },
            });
        }
    });

	it("shows the daemon validation message when the atomic settings save fails", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});
		patchMock.mockResolvedValue({
			data: undefined,
			error: { message: "invalid permissions" },
		});

		renderSettings();

		const projectName = await beginEdit("Project name");
		await userEvent.clear(projectName);
		await userEvent.type(projectName, "Updated Project");
		submitSettings();

		expect(await screen.findByText("invalid permissions")).toBeInTheDocument();
		expect(screen.queryByText("Saved")).not.toBeInTheDocument();
		expect(postMock).not.toHaveBeenCalled();
	});

	it("rejects a blank project name before sending the settings update", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings();

		const projectName = await beginEdit("Project name");
		await userEvent.clear(projectName);
		await userEvent.type(projectName, "   ");
		submitSettings();

		expect(await screen.findByText("Project name is required.")).toBeInTheDocument();
		expect(patchMock).not.toHaveBeenCalled();
	});

	it("requires worker and orchestrator agents for existing projects missing role config", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {},
		});

		renderSettings("proj-1", undefined, "agents");

		expect(await screen.findByText("Worker and orchestrator agents are required.")).toBeInTheDocument();
		expect(screen.getByRole("button", { name: "Worker agent" })).toHaveTextContent("Select worker agent");
		expect(screen.getByRole("button", { name: "Orchestrator agent" })).toHaveTextContent(
			"Select orchestrator agent",
		);

		submitSettings();

		expect(await screen.findByText("Worker and orchestrator agents are required.")).toBeInTheDocument();
		expect(patchMock).not.toHaveBeenCalled();
	});

	it("shows the resolved reviewer agent without an inherited placeholder", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings("proj-1", undefined, "agents");

		const reviewerAgent = await screen.findByRole("button", { name: "Reviewer agent" });
		expect(reviewerAgent).toHaveTextContent("Codex");
		expect(reviewerAgent).not.toHaveTextContent("default");

		await userEvent.click(reviewerAgent);
		expect(await screen.findByRole("menuitem", { name: /Codex/ })).toBeInTheDocument();
	});

	it("disables agent selectors while the initial agent catalog is loading", async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents/readiness") {
				return new Promise(() => {});
			}
			return {
				data: {
					status: "ok",
					project: {
						id: "proj-1",
						name: "Project One",
						kind: "single_repo",
						path: "/repo/project-one",
						repo: "",
						defaultBranch: "main",
						config: {
							worker: { agent: "codex" },
							orchestrator: { agent: "claude-code" },
						},
					},
				},
				error: undefined,
			};
		});

		renderSettings("proj-1", undefined, "agents");

		expect(await screen.findByRole("button", { name: "Worker agent" })).toBeDisabled();
		expect(screen.getByRole("button", { name: "Orchestrator agent" })).toBeDisabled();
	});

	it("offers ready Pi reviewers and hides Kiro until authorized", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings("proj-1", undefined, "agents");
		const reviewer = await screen.findByRole("button", { name: "Reviewer agent" });
		await userEvent.click(reviewer);
		const labels = (await screen.findAllByRole("menuitem")).map((option) => option.textContent);
		expect(labels).not.toContain("Kiro");
		expect(labels).toContain("Pi");
	});

	it("offers Muse Code as a reviewer", async () => {
		const muse = agentReadiness("muse", "Muse Code");
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "muse" },
				orchestrator: { agent: "claude-code" },
			},
		});
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents/readiness") {
				return {
					data: {
						agents: [...agentCatalogResponse.data.agents, muse],
					},
					error: undefined,
				};
			}
			return {
				data: {
					status: "ok",
					project: {
						id: "proj-1",
						name: "Project One",
						kind: "single_repo",
						path: "/repo/project-one",
						repo: "",
						defaultBranch: "main",
						config: {
							worker: { agent: "muse" },
							orchestrator: { agent: "claude-code" },
						},
					},
				},
				error: undefined,
			};
		});

		renderSettings("proj-1", undefined, "agents");

		const reviewer = await screen.findByRole("button", { name: "Reviewer agent" });
		await userEvent.click(reviewer);

		expect(await screen.findByRole("menuitem", { name: /Muse Code/ })).toBeInTheDocument();
	});

	it("orders reviewers using the default agent priority", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings("proj-1", undefined, "agents");

		await userEvent.click(await screen.findByRole("button", { name: "Reviewer agent" }));
		const reviewerLabels = (await screen.findAllByRole("menuitem"))
			.map((option) => option.textContent)
			.filter((label) => label !== "Enter model ID…");

		expect(reviewerLabels).toEqual([
			"Codex",
			"Claude Code",
			"Cursor",
			"OpenCode",
			"GitHub Copilot",
			"Kilo Code",
			"Pi",
			"Manage agents…",
		]);
	});

	it("offers the experimental host-trusted reviewer set", async () => {
		const project = {
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: { worker: { agent: "codex" }, orchestrator: { agent: "claude-code" } },
		};
		const devin = agentReadiness("devin", "Devin");
		const droid = agentReadiness("droid", "Droid");
		const kimi = agentReadiness("kimi", "Kimi");
		const aider = agentReadiness("aider", "Aider");
		const amp = agentReadiness("amp", "Amp");
		const experimental = [
			agentReadiness("agy", "Agy"),
			agentReadiness("auggie", "Auggie"),
			agentReadiness("autohand", "Autohand"),
			agentReadiness("cline", "Cline"),
			agentReadiness("crush", "Crush"),
			agentReadiness("grok", "Grok"),
		];
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents/readiness") {
				return {
					data: {
						agents: [...agentCatalogResponse.data.agents, devin, droid, kimi, aider, amp, ...experimental],
					},
					error: undefined,
				};
			}
			return { data: { status: "ok", project }, error: undefined };
		});

		renderSettings("proj-1", undefined, "agents");

		const reviewer = await screen.findByRole("button", { name: "Reviewer agent" });
		await userEvent.click(reviewer);
		const options = await screen.findAllByRole("menuitem");
		const labels = options.map((option) => option.textContent);
		expect(labels).toContain("Agy");
		expect(labels).toContain("Devin");
		expect(labels).toContain("Droid");
		expect(labels).toContain("Kimi");
		expect(labels).toContain("Aider");
		expect(labels).toContain("Amp");
		expect(labels).toContain("Auggie");
		expect(labels).toContain("Autohand");
		expect(labels).toContain("Cline");
		expect(labels).toContain("Crush");
		expect(labels).toContain("Grok");
	});

	it("warns when an experimental reviewer is selected", async () => {
		const kimchi = agentReadiness("kimchi", "Kimchi");
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents/readiness") {
				return {
					data: {
						agents: [...agentCatalogResponse.data.agents, kimchi],
					},
					error: undefined,
				};
			}
			return {
				data: {
					status: "ok",
					project: {
						id: "proj-1",
						name: "Project One",
						kind: "single_repo",
						path: "/repo/project-one",
						repo: "",
						defaultBranch: "main",
						config: { worker: { agent: "codex" }, orchestrator: { agent: "claude-code" } },
					},
				},
				error: undefined,
			};
		});

		renderSettings("proj-1", undefined, "agents");
		await chooseOption(await screen.findByRole("button", { name: "Reviewer agent" }), "Kimchi");
		expect(screen.getByRole("status")).toHaveTextContent("Experimental host-trusted reviewer");
	});

	it("offers unknown-auth agents and management in project settings", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings("proj-1", undefined, "agents");

		const workerAgent = await screen.findByRole("button", { name: "Worker agent" });
		await userEvent.click(workerAgent);
		const options = await screen.findAllByRole("menuitem");
		expect(options.map((option) => option.textContent)).toEqual([
			"Claude Code",
			"Codex",
			"Cursor",
			"OpenCode",
			"GitHub Copilot",
			"Goose",
			"Kilo Code",
			"Pi",
			"Kiro",
			"Manage agents…",
		]);
		expect(options[8]).not.toHaveAttribute("aria-disabled", "true");
	});

	it("shows Copilot as a reviewer option and saves it in the reviewers payload", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings("proj-1", undefined, "agents");

		const reviewer = await screen.findByRole("button", { name: "Reviewer agent" });
		await userEvent.click(reviewer);
		const copilot = await screen.findByRole("menuitem", { name: "GitHub Copilot" });
		expect(copilot).not.toHaveAttribute("aria-disabled", "true");
		await userEvent.click(copilot);
		submitSettings();

		await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
		expect(patchMock).toHaveBeenCalledWith(
			"/api/v1/projects/{id}/settings",
			expect.objectContaining({
				body: expect.objectContaining({
					config: expect.objectContaining({ reviewers: [{ harness: "copilot" }] }),
				}),
			}),
		);
	});

	it("saves a concrete model selected from the inherited reviewer", async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents/readiness") return agentCatalogResponse;
			if (path === "/api/v1/agents/{agent}/models") {
				return {
					data: {
						agentId: "codex",
						selectionMode: "catalog",
						models: [
							{ id: "gpt-5", label: "GPT-5", isDefault: true },
							{ id: "gpt-5-mini", label: "GPT-5 Mini" },
						],
					},
					error: undefined,
				};
			}
			return {
				data: {
					status: "ok",
					project: {
						id: "proj-1",
						name: "Project One",
						kind: "single_repo",
						path: "/repo/project-one",
						repo: "",
						config: { worker: { agent: "codex" }, orchestrator: { agent: "claude-code" } },
					},
				},
				error: undefined,
			};
		});

		renderSettings("proj-1", undefined, "agents");
		const reviewer = await screen.findByRole("button", { name: "Reviewer agent" });
		const reviewerModel = await screen.findByRole("button", { name: "Reviewer model" });
		await userEvent.click(reviewerModel);
		await userEvent.click(await screen.findByRole("menuitem", { name: "GPT-5 Mini" }));
		expect(reviewer).toHaveTextContent("Codex");
		expect(reviewerModel).toHaveTextContent("GPT-5 Mini");

		submitSettings();
		await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
		expect(patchMock).toHaveBeenCalledWith(
			"/api/v1/projects/{id}/settings",
			expect.objectContaining({
				body: expect.objectContaining({
					config: expect.objectContaining({
						reviewers: [{ harness: "codex", agentConfig: { model: "gpt-5-mini" } }],
					}),
				}),
			}),
		);
	});

	it("persists reviewer approval selected from the inherited reviewer after reload", async () => {
		let savedConfig: Record<string, unknown> = {
			worker: { agent: "codex" },
			orchestrator: { agent: "claude-code" },
		};
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents/readiness") return agentCatalogResponse;
			if (path === "/api/v1/agents/{agent}/models") return { data: { agentId: "codex", selectionMode: "text", models: [] } };
			return { data: { status: "ok", project: {
				id: "proj-1", name: "Project One", kind: "single_repo", path: "/repo/project-one",
				repo: "", config: savedConfig,
			} } };
		});
		patchMock.mockImplementation(async (_path: string, request: { body: { config: Record<string, unknown> } }) => {
			savedConfig = mergeConfig(savedConfig, request.body.config);
			return {
				data: {
					project: {
						id: "proj-1",
						name: "Project One",
						kind: "single_repo",
						path: "/repo/project-one",
						repo: "",
						config: savedConfig,
					},
				},
				error: undefined,
			};
		});

		const first = render(
			<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
				<TestProjectSettings projectId="proj-1" section="agents" />
			</QueryClientProvider>,
		);
		const approval = await screen.findByRole("button", { name: "Reviewer approval" });
		expect(approval).toHaveTextContent("Auto");
		await chooseOption(approval, "Accept edits");
		submitSettings();
		await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
		expect(savedConfig.reviewers).toEqual([{ harness: "codex", agentConfig: { permissions: "accept-edits" } }]);

		first.unmount();
		renderSettings("proj-1", undefined, "agents");
		expect(await screen.findByRole("button", { name: "Reviewer approval" })).toHaveTextContent("Accept edits");
	});

	it("hides the Copilot reviewer when its binary is missing", async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents/readiness") {
				return {
					data: {
						agents: [agentReadiness("copilot", "GitHub Copilot", { installation: "not_installed", authentication: "unknown" })],
					},
					error: undefined,
				};
			}
			return {
				data: {
					status: "ok",
					project: {
						id: "proj-1",
						name: "Project One",
						kind: "single_repo",
						path: "/repo/project-one",
						repo: "",
						defaultBranch: "main",
						config: {
							worker: { agent: "codex" },
							orchestrator: { agent: "claude-code" },
						},
					},
				},
				error: undefined,
			};
		});

		renderSettings("proj-1", undefined, "agents");

		await userEvent.click(await screen.findByRole("button", { name: "Reviewer agent" }));
		const copilot = (await screen.findAllByRole("menuitem")).find((option) =>
			option.textContent?.includes("GitHub Copilot"),
		);
		expect(copilot).toBeUndefined();
		expect(screen.getByRole("menuitem", { name: "Manage agents…" })).toBeInTheDocument();
	});

	it("hides an installed Copilot reviewer until authorization is known", async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents/readiness") {
				return {
					data: {
						agents: [agentReadiness("copilot", "GitHub Copilot", { authentication: "unknown" })],
					},
					error: undefined,
				};
			}
			return {
				data: {
					status: "ok",
					project: {
						id: "proj-1",
						name: "Project One",
						kind: "single_repo",
						path: "/repo/project-one",
						repo: "",
						defaultBranch: "main",
						config: {
							worker: { agent: "codex" },
							orchestrator: { agent: "claude-code" },
						},
					},
				},
				error: undefined,
			};
		});

		renderSettings("proj-1", undefined, "agents");

		await userEvent.click(await screen.findByRole("button", { name: "Reviewer agent" }));
		const copilot = (await screen.findAllByRole("menuitem")).find((option) =>
			option.textContent?.includes("GitHub Copilot"),
		);
		expect(copilot).toBeUndefined();
		expect(screen.getByRole("menuitem", { name: "Manage agents…" })).toBeInTheDocument();
	});

	it("offers Kilo Code as a configured reviewer", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
			},
		});

		renderSettings("proj-1", undefined, "agents");

		const reviewer = await screen.findByRole("button", { name: "Reviewer agent" });
		await userEvent.click(reviewer);
		expect(await screen.findByRole("menuitem", { name: "Kilo Code" })).toBeEnabled();
	});

	it("offers the experimental Agy reviewer", async () => {
		const project = {
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			defaultBranch: "main",
			config: { worker: { agent: "agy" }, orchestrator: { agent: "claude-code" } },
		};
		const agy = agentReadiness("agy", "Agy");
		getMock.mockImplementation(async (path: string) => {
			if (path === "/api/v1/agents/readiness") {
				return {
					data: {
						agents: [...agentCatalogResponse.data.agents, agy],
					},
					error: undefined,
				};
			}
			return { data: { status: "ok", project }, error: undefined };
		});

		renderSettings("proj-1", undefined, "agents");

		const reviewerAgent = await screen.findByRole("button", { name: "Reviewer agent" });
		await userEvent.click(reviewerAgent);
		const options = await screen.findAllByRole("menuitem");
		expect(options.map((option) => option.textContent)).toContain("Agy");
	});

	it("shows scratch identity and saves only scratch-supported settings", async () => {
		mockProject({
			id: "scratch",
			name: "Scratch",
			kind: "scratch",
			path: "/home/me/.ao/scratch/default",
			repo: "",
			defaultBranch: "",
			config: {
				defaultBranch: "main",
				sessionPrefix: "ao",
				env: { FOO: "bar" },
				symlinks: [".env"],
				postCreate: ["npm install"],
				agentRules: "keep work small",
				worker: { agent: "codex" },
				orchestrator: { agent: "claude-code" },
				agentConfig: {
					model: "gpt-5-codex",
					permissions: "auto",
				},
				reviewers: [{ harness: "codex" }],
				autoReview: { enabled: true },
				trackerIntake: { enabled: true, provider: "github", assignee: "octocat" },
			},
		});

		renderSettings("scratch");

		expect(await screen.findByText("Project details")).toBeInTheDocument();
		expect(screen.queryByLabelText("Default branch")).not.toBeInTheDocument();
		expect(screen.queryByLabelText("Session prefix")).not.toBeInTheDocument();
		expect(screen.queryByLabelText("Auto-review pull requests")).not.toBeInTheDocument();
		expect(screen.queryByText("Reviewers")).not.toBeInTheDocument();
		expect(screen.queryByText("Tracker intake")).not.toBeInTheDocument();

		const name = await beginEdit("Project name");
		await userEvent.clear(name);
		await userEvent.type(name, "Renamed Scratch");
		submitSettings();
		await waitFor(() => expect(patchMock).toHaveBeenCalledOnce());
		expect(patchMock.mock.calls[0][1].body).toEqual({ displayName: "Renamed Scratch", expected: { displayName: "Scratch" } });
		expect(postMock).not.toHaveBeenCalled();
	});

	it("saves GitHub tracker intake settings, deriving the repo from the project's git origin", async () => {
		getMock.mockResolvedValue({
			data: {
				status: "ok",
				project: {
					id: "proj-1",
					name: "Project One",
					kind: "single_repo",
					path: "/repo/project-one",
					repo: "git@github.com:acme/project-one.git",
					defaultBranch: "main",
					config: {
						worker: { agent: "codex" },
						orchestrator: { agent: "claude-code" },
					},
				},
			},
			error: undefined,
		});

		renderSettings("proj-1", undefined, "general");

		await userEvent.click(await screen.findByLabelText("Enable issue intake"));

		// Repository is display-only, derived from the project's own git origin — no input to
		// fill. Assignee is the only eligibility rule in v1.
		expect(screen.getByRole("link", { name: "acme/project-one" })).toHaveAttribute(
			"href",
			"https://github.com/acme/project-one",
		);
		await userEvent.click(await screen.findByRole("button", { name: "Add assignee" }));
		await userEvent.type(screen.getByLabelText("Assignee"), "octocat");
		await userEvent.keyboard("{Enter}");

		submitSettings();

		await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
		const body = patchMock.mock.calls[0]?.[1]?.body;
		expect(body.config.trackerIntake).toEqual({
			enabled: true,
			assignee: "octocat",
		});
	});

	it("hides the intake section entirely when the daemon gate is off", async () => {
		trackerIntakeGate.enabled = false;
		getMock.mockResolvedValue({
			data: {
				status: "ok",
				project: {
					id: "proj-1",
					name: "Project One",
					kind: "single_repo",
					path: "/repo/project-one",
					repo: "git@github.com:acme/project-one.git",
					defaultBranch: "main",
					config: { worker: { agent: "codex" }, orchestrator: { agent: "claude-code" } },
				},
			},
			error: undefined,
		});

		renderSettings("proj-1", undefined, "general");

		expect(await screen.findByText("Pull requests")).toBeInTheDocument();
		expect(screen.queryByText("Issues")).not.toBeInTheDocument();
		expect(screen.queryByLabelText("Enable issue intake")).not.toBeInTheDocument();
	});

	it("still saves other settings when the gate is off and stored intake lacks an assignee", async () => {
		trackerIntakeGate.enabled = false;
		getMock.mockResolvedValue({
			data: {
				status: "ok",
				project: {
					id: "proj-1",
					name: "Project One",
					kind: "single_repo",
					path: "/repo/project-one",
					repo: "git@github.com:acme/project-one.git",
					defaultBranch: "main",
					config: {
						worker: { agent: "codex" },
						orchestrator: { agent: "claude-code" },
						trackerIntake: { enabled: true },
					},
				},
			},
			error: undefined,
		});

		renderSettings("proj-1", undefined, "general");
		expect(await screen.findByText("Pull requests")).toBeInTheDocument();

		const prefix = await beginEdit("Session prefix");
		await userEvent.clear(prefix);
		await userEvent.type(prefix, "gated");
		submitSettings();

		await waitFor(() => expect(patchMock).toHaveBeenCalledTimes(1));
		expect(patchMock.mock.calls[0]?.[1]?.body.config).toEqual({ sessionPrefix: "gated" });
	});

	it("preserves explicit provider and unmodeled tracker intake fields on save", async () => {
		getMock.mockResolvedValue({
			data: {
				status: "ok",
				project: {
					id: "proj-1",
					name: "Project One",
					kind: "single_repo",
					path: "/repo/project-one",
					repo: "git@gitlab.example.com:acme/project-one.git",
					defaultBranch: "main",
					config: {
						worker: { agent: "codex" },
						orchestrator: { agent: "claude-code" },
						trackerIntake: {
							enabled: true,
							provider: "gitlab",
							repo: "acme/project-one",
							assignee: "octocat",
							labels: ["agent-ready"],
						},
					},
				},
			},
			error: undefined,
		});

		const client = renderSettings("proj-1", undefined, "general");
		const name = await beginEdit("Project name");
		await userEvent.clear(name);
		await userEvent.type(name, "Renamed");
		submitSettings();
		await waitFor(() => expect(patchMock).toHaveBeenCalledOnce());
		expect(patchMock.mock.calls[0][1].body).toEqual({ displayName: "Renamed", expected: { displayName: "Project One" } });
		expect(client.getQueryData(["project", "proj-1"])).toMatchObject({
			config: {
				trackerIntake: {
					enabled: true,
					provider: "gitlab",
					repo: "acme/project-one",
					assignee: "octocat",
					labels: ["agent-ready"],
				},
			},
		});
	});

	it("does not save or show a save error when intake is enabled with no assignee yet", async () => {
		getMock.mockResolvedValue({
			data: {
				status: "ok",
				project: {
					id: "proj-1",
					name: "Project One",
					kind: "single_repo",
					path: "/repo/project-one",
					repo: "git@github.com:acme/project-one.git",
					defaultBranch: "main",
					config: {
						worker: { agent: "codex" },
						orchestrator: { agent: "claude-code" },
					},
				},
			},
			error: undefined,
		});

		renderSettings("proj-1", undefined, "general");

		await userEvent.click(await screen.findByLabelText("Enable issue intake"));
		submitSettings();

		expect(screen.queryByText("Enabling intake requires an assignee.")).not.toBeInTheDocument();
		expect(patchMock).not.toHaveBeenCalled();
	});

	it("does not write an unchanged form even when the running orchestrator differs", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			config: { worker: { agent: "codex" }, orchestrator: { agent: "goose" } },
		});
		renderSettings("proj-1", undefined, "agents");
		expect(await screen.findByRole("button", { name: "Orchestrator agent" })).toHaveTextContent("Goose");
		submitSettings();
		expect(patchMock).not.toHaveBeenCalled();
		expect(postMock).not.toHaveBeenCalled();
	});
	it("saves an orchestrator harness change once without replacement or navigation", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/repo/project-one",
			repo: "",
			config: { worker: { agent: "codex" }, orchestrator: { agent: "claude-code" } },
		});
		renderSettings("proj-1", undefined, "agents");
		await chooseOption(await screen.findByRole("button", { name: "Orchestrator agent" }), "Goose");
		submitSettings();
		await expectSaveWithoutReplacement();
		expect(patchMock.mock.calls[0][1].body).toEqual({
			config: { orchestrator: { agent: "goose" } },
			expected: { config: { orchestrator: { agent: "claude-code" } } },
		});
	});
	it("preserves opaque account references when saving an unrelated model setting", async () => {
		mockProject({
			id: "proj-1",
			name: "Project One",
			kind: "single_repo",
			path: "/fake/repo",
			repo: "",
			defaultBranch: "main",
			config: {
				worker: { agent: "codex", agentAccountId: "worker-A" },
				orchestrator: { agent: "claude-code", agentAccountId: "orchestrator-B" },
				reviewers: [{ harness: "codex", agentAccountId: "reviewer-C" }, { harness: "claude-code", agentAccountId: "reviewer-D", agentConfig: {model:"claude-native"} }],
			},
		});
		const client = renderSettings("proj-1", undefined, "agents");
		await screen.findByRole("button", { name: "Worker model" });
		// Only role account pickers remain: worker, orchestrator, primary and extra reviewer.
		expect(screen.getAllByTestId("agent-account-picker")).toHaveLength(4);
		await chooseCustomModel("Worker model", "custom-native");
		submitSettings();
		await waitFor(() => expect(patchMock).toHaveBeenCalledOnce());
		expect(patchMock.mock.calls[0][1].body).toEqual({
			config: { worker: { agentConfig: { model: "custom-native" } } },
			expected: { config: { worker: { agentConfig: { model: null } } } },
		});
		expect(client.getQueryData(["project", "proj-1"])).toMatchObject({
			config: {
				worker: { agentAccountId: "worker-A" },
				orchestrator: { agentAccountId: "orchestrator-B" },
				reviewers: [
					{ harness: "codex", agentAccountId: "reviewer-C" },
					{ harness: "claude-code", agentAccountId: "reviewer-D", agentConfig: { model: "claude-native" } },
				],
			},
		});
	});

 it("replaces the primary reviewer without displaying or dropping editable phantom accounts", async () => {
  mockProject({
   id: "proj-1", name: "Project One", kind: "single_repo", path: "/fake/repo", repo: "", defaultBranch: "main",
   config: {
    worker: {agent:"codex"}, orchestrator: {agent:"claude-code"},
    reviewers: [
     {harness:"codex",agentAccountId:"reviewer-C"},
     {harness:"claude-code",agentAccountId:"reviewer-D",agentConfig:{model:"claude-native"}},
     {harness:"copilot",agentConfig:{model:"copilot-native"}},
    ],
   },
  });
  renderSettings("proj-1",undefined,"agents");
  await chooseOption(await screen.findByRole("button",{name:"Reviewer agent"}),"Claude Code");
  expect(screen.queryByRole("heading",{name:"Reviewer · codex"})).not.toBeInTheDocument();
  submitSettings();
  await waitFor(()=>expect(patchMock).toHaveBeenCalledWith("/api/v1/projects/{id}/settings",expect.objectContaining({
   body:expect.objectContaining({config:expect.objectContaining({
    reviewers:[expect.objectContaining({harness:"claude-code",agentAccountId:"reviewer-D"}),{harness:"copilot",agentConfig:{model:"copilot-native"}}],
   })}),
  })));
 });

});
