
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {  fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it,  vi } from "vitest";
import claudeCodeLogo from "../../assets/agents/claude-code.svg";
import codexLogo from "../../assets/agents/codex.svg";
import { forgetLastModels } from "../../lib/last-models";
import { useUiStore } from "../../stores/ui-store";
import { AgentModelPicker,  type AccountChoice, type PendingAgentSwitch, type PickerSource } from "./AgentSwitchPicker";

const unavailableGet = vi.hoisted(() => vi.fn());
const readiness = vi.hoisted(() => ({ agents: [] as unknown[] }));
vi.mock("../../lib/host-clients", () => ({ clientForSessionHost: () => ({ GET: unavailableGet }) }));
vi.mock("../../hooks/useAgentReadinessQuery", () => ({ useAgentReadinessQuery: () => ({ data: { agents: readiness.agents } }) }));
const hostSettings = vi.hoisted(() => ({ value: undefined as { chatHarnesses: string[] } | undefined }));
vi.mock("../../hooks/useSettings", () => ({ useSettings: () => ({ settings: hostSettings.value }) }));
const cloudModels = vi.hoisted(() => vi.fn());
vi.mock("../../hooks/useCloudCp", () => ({
	useCloudCp: () => ({ ready: true, baseUrl: "https://cp.test", userId: "user-1", client: { listUserAgentModels: cloudModels } }),
}));
vi.mock("../../hooks/useProviderConnections", () => ({ useProviderConnections: () => ({ data: [], isError: false }) }));
vi.mock("../../hooks/useAgentModelsQuery", () => ({
	agentModelsQueryOptions: (agent: string) => ({
		queryKey: ["agent-models", agent],
		queryFn: async () => agent === "droid" ? {
			models: [], refreshState: "error",
			refreshError: "droid failed to start: Cannot find module 'tree-sitter'\n    at Module._resolveFilename",
		} : ({
			models: agent === "codex"
				? [{ id: "gpt-x", label: "GPT X", isDefault: true, efforts: ["low", "high"], defaultEffort: "high" }, { id: "gpt-y", label: "GPT Y", efforts: ["low", "high"], defaultEffort: "high" }]
				: agent === "cursor"
					? ["claude-opus-4-8-high", "claude-opus-4-8-thinking-high"].map((id) => ({ id, label: id }))
					: agent === "agy"
						? [
							{ id: "gemini-3-pro-high", label: "gemini-3-pro-high" },
							{ id: "gemini-3-pro-low", label: "gemini-3-pro-low", unavailableReason: "Needs a newer AGY" },
						]
					: agent === "opencode"
						? [
							{ id: "fireworks/accounts/fireworks/models/kimi", label: "kimi" },
							{ id: "fireworks/accounts/team/models/kimi", label: "team/kimi" },
						]
						: agent === "claude-code"
						? [{ id: "opus", label: "Opus", isDefault: true, efforts: ["high", "xhigh", "max"], defaultEffort: "high" }]
						: [],
		}),
	}),
}));

function open(pending?: PendingAgentSwitch, terminal = false, harness = "claude-code", extra: Partial<PickerSource> = {}, loading = false, loadingModels = false, savedModel?: string, account?: AccountChoice) {
	const onPendingChange = vi.fn();
	const current: PickerSource = {
		models: [{ id: "opus", label: "Opus" }, { id: "sonnet", label: "Sonnet" }],
		modelId: "opus",
		modelLabel: "Opus",
		onPickModel: vi.fn(),
		efforts: [{ value: "high", label: "High" }, { value: "max", label: "Max" }],
		effort: "high",
		onPickEffort: vi.fn(),
		...extra,
	};
	render(
		<QueryClientProvider client={new QueryClient()}>
			<AgentModelPicker
				currentHarness={harness}
				current={current}
				terminal={terminal}
				loading={loading}
				loadingModels={loadingModels}
				savedModel={savedModel}
				agentSwitch={{ projectId: "p", pending, onPendingChange, account }}
			/>
		</QueryClientProvider>,
	);
	return { current, onPendingChange };
}

describe("AgentModelPicker", () => {
	beforeEach(() => {
		useUiStore.setState({ developerMode: false });
		unavailableGet.mockReset().mockResolvedValue({ data: { agents: [] }, error: undefined });
		readiness.agents = [];
		hostSettings.value = undefined;
		window.localStorage.clear();
		forgetLastModels();
	});

	it("keeps a running Cursor chat's own effort and thinking", async () => {
		const user = userEvent.setup();
		open(undefined, false, "cursor", { thinking: true, onToggleThinking: vi.fn() });
		await user.click(screen.getByRole("button", { name: /Agent, model and reasoning effort/ }));
		expect(screen.getByRole("menuitem", { name: /Effort.*High/ })).toBeInTheDocument();
		expect(screen.getByText("Thinking")).toBeInTheDocument();
	});

	it("keeps the settings in place while the agent answers a change", async () => {
		const user = userEvent.setup();
		open(undefined, false, "cursor", { thinking: true, onToggleThinking: vi.fn() }, true);
		await user.click(screen.getByRole("button", { name: /Agent, model and reasoning effort/ }));
		expect(screen.queryByText("Loading settings")).not.toBeInTheDocument();
		expect(screen.getByRole("menuitem", { name: /Effort/ })).toBeInTheDocument();
		expect(screen.getByText("Thinking")).toBeInTheDocument();
	});

	it("shows the settings as loading while the agent has none to show yet", async () => {
		const user = userEvent.setup();
		open(undefined, false, "codex", { efforts: [] }, true);
		await user.click(screen.getByRole("button", { name: /Agent, model and reasoning effort/ }));
		expect(screen.getByText("Loading settings")).toBeInTheDocument();
		expect(screen.queryByText("Thinking")).not.toBeInTheDocument();
	});

	it("offers Claude Code's auto-compact window on a chat switch to it", async () => {
		const user = userEvent.setup();
		const { onPendingChange } = open({ harness: "claude-code", model: "opus" }, false, "codex");
		await user.click(screen.getByRole("button", { name: /Agent, model and reasoning effort/ }));
		await user.click(screen.getByRole("radio", { name: "1M" }));
		expect(onPendingChange).toHaveBeenCalledWith(expect.objectContaining({ harness: "claude-code", autoCompactWindow: "1m" }));
	});

	it("names no model while the agent starts again", () => {
		open(undefined, false, "claude-code", {}, false, true);
		expect(screen.getByRole("button", { name: /Agent, model and reasoning effort/ })).toHaveTextContent("Loading models…");
	});

	it("names the saved model instead of loading when the agent's list knows it", async () => {
		open(undefined, false, "codex", { modelLabel: "Codex" }, false, true, "gpt-x");
		const trigger = screen.getByRole("button", { name: /Agent, model and reasoning effort/ });
		expect(await screen.findByText("GPT X")).toBeInTheDocument();
		expect(trigger).not.toHaveTextContent("Loading models…");
	});

	it("names the agent's default model while loading a chat that saved none", async () => {
		open(undefined, false, "codex", { modelLabel: "Codex" }, false, true);
		expect(await screen.findByText("GPT X")).toBeInTheDocument();
	});

	it("lists the agent's models while it starts, checked on the saved one, until it reports its own", async () => {
		const user = userEvent.setup();
		const { current } = open(undefined, false, "codex", { models: [], modelId: undefined, modelLabel: "Codex" }, false, true, "gpt-x");
		await screen.findByText("GPT X");
		await user.click(screen.getByRole("button", { name: /Agent, model and reasoning effort/ }));
		const row = await screen.findByRole("menuitemradio", { name: /GPT X/ });
		expect(row).toHaveAttribute("aria-checked", "true");
		expect(row).toHaveAttribute("aria-disabled", "true");
		expect(current.onPickModel).not.toHaveBeenCalled();
	});

	it("shows the pending agent's logo on the chat picker", () => {
		open({ harness: "codex" });
		const trigger = screen.getByRole("button", { name: /Agent, model and reasoning effort/ });
		expect(trigger.querySelector("img")).toHaveAttribute("src", codexLogo);
		expect(trigger.querySelector("img")).not.toHaveAttribute("src", claudeCodeLogo);
	});

	it("searches every agent's models and picks one with its agent", async () => {
		const user = userEvent.setup();
		const { onPendingChange } = open();
		await user.click(screen.getByRole("button", { name: /Agent, model and reasoning effort/ }));
		await user.type(screen.getByPlaceholderText("Search agents and models"), "gpt");
		await user.click(await screen.findByRole("menuitemradio", { name: /GPT X.*Codex/ }));
		expect(onPendingChange).toHaveBeenCalledWith(expect.objectContaining({ harness: "codex", model: "gpt-x" }));
	});

	it("lists Cloud's models for the account for a Cloud task, not this computer's", async () => {
		cloudModels.mockResolvedValue({ source: "worker", cliVersion: "0.165.0", models: [{ id: "gpt-cloud", displayName: "GPT Cloud", default: true }] });
		const onPendingChange = vi.fn();
		render(
			<QueryClientProvider client={new QueryClient()}>
				<AgentModelPicker
					currentHarness="claude-code"
					current={{ models: [{ id: "opus", label: "Opus" }], modelId: "opus", modelLabel: "Opus", onPickModel: vi.fn(), efforts: [], onPickEffort: vi.fn() }}
					agentSwitch={{ projectId: "", cloudOrgId: "org-1", pending: { harness: "codex" }, onPendingChange }}
				/>
			</QueryClientProvider>,
		);
		const user = userEvent.setup();
		await user.click(screen.getByRole("button", { name: /Agent, model and reasoning effort/ }));
		const row = await screen.findByRole("menuitemradio", { name: /GPT Cloud/ });
		expect(screen.queryByRole("menuitemradio", { name: /GPT X/ })).not.toBeInTheDocument();
		expect(cloudModels).toHaveBeenCalledWith("org-1", "codex", expect.anything());
		fireEvent.click(row);
		expect(onPendingChange).toHaveBeenCalledWith(expect.objectContaining({ harness: "codex", model: "gpt-cloud" }));
	});

	it("says why the pending agent has no models", async () => {
		const user = userEvent.setup();
		open({ harness: "droid" });
		await user.click(screen.getByRole("button", { name: /Agent, model and reasoning effort/ }));
		expect(await screen.findByText("Couldn't load Droid's models: droid failed to start: Cannot find module 'tree-sitter'")).toBeInTheDocument();
	});

	it("offers Cursor's thinking when a terminal switches to it", async () => {
		const user = userEvent.setup();
		const { onPendingChange } = open({ harness: "cursor", model: "claude-opus-4-8-high" }, true);
		await user.click(screen.getByRole("button", { name: "Agent running in this terminal" }));
		await user.click(await screen.findByText("Thinking"));
		expect(onPendingChange).toHaveBeenCalledWith(expect.objectContaining({ harness: "cursor", model: "claude-opus-4-8-thinking-high" }));
	});

	it("offers other agents with Developer Mode off", async () => {
		const user = userEvent.setup();
		open();
		await user.click(screen.getByRole("button", { name: /Agent, model and reasoning effort/ }));
		expect(screen.getByRole("radio", { name: "Claude Code" })).toHaveAttribute("aria-checked", "true");
		expect(screen.getByRole("radio", { name: "Codex" })).toBeInTheDocument();
		expect(await screen.findByRole("menuitemradio", { name: /^Opus/ })).toBeInTheDocument();
	});
});
