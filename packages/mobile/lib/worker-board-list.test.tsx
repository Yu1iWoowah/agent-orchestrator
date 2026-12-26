import { act, create, type ReactTestRenderer } from "react-test-renderer";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { DashboardSession } from "./api";
import { View } from "react-native";

const fixtures = vi.hoisted(() => ({
	platform: "ios",
	scrollToOffset: vi.fn(),
	theme: new Proxy({}, { get: (_, key) => `#${String(key)}` }),
	storage: new Map<string, string>(),
}));

vi.mock("expo-router", async () => {
	const React = await import("react");
	return {
		useRouter: () => ({ push: vi.fn() }),
		useFocusEffect: (effect: () => void | (() => void)) => React.useEffect(effect, [effect]),
	};
});
vi.mock("react-native", async () => {
	const React = await import("react");
	// Renders its rows, so the pill and the order are on screen, and hands its
	// ref the one imperative call the board makes.
	const FlatList = React.forwardRef(function FlatList(
		{ data, renderItem, ListHeaderComponent, ...props }: { data: unknown[]; renderItem(info: { item: unknown }): React.ReactNode; ListHeaderComponent?: React.ReactNode },
		ref,
	) {
		React.useImperativeHandle(ref, () => ({ scrollToOffset: fixtures.scrollToOffset }));
		return React.createElement("FlatList", props, ListHeaderComponent, data.map((item, index) => React.createElement(React.Fragment, { key: index }, renderItem({ item }))));
	});
	return {
		Alert: { alert: vi.fn() },
		AppState: { addEventListener: () => ({ remove() {} }) },
		FlatList,
		Platform: { get OS() { return fixtures.platform; }, select: (choices: Record<string, unknown>) => choices[fixtures.platform] ?? choices.default },
		Pressable: "Pressable",
		RefreshControl: "RefreshControl",
		StyleSheet: { create: (styles: object) => styles, absoluteFill: {} },
		Text: "Text",
		View: "View",
		useWindowDimensions: () => ({ fontScale: 1 }),
	};
});
vi.mock("react-native-reanimated", async () => {
	const React = await import("react");
	return { LayoutAnimationConfig: ({ children }: { children: React.ReactNode }) => React.createElement(React.Fragment, null, children) };
});
vi.mock("react-native-keyboard-controller", () => ({
	useKeyboardState: (select: (state: { isVisible: boolean; height: number }) => unknown) => select({ isVisible: false, height: 0 }),
	useWindowDimensions: () => ({ width: 390, height: 844 }),
}));
vi.mock("react-native-safe-area-context", () => ({ SafeAreaListener: "SafeAreaListener" }));
vi.mock("@react-native-async-storage/async-storage", () => ({ default: {
	getItem: async (key: string) => fixtures.storage.get(key) ?? null,
	setItem: async (key: string, value: string) => { fixtures.storage.set(key, value); },
} }));
vi.mock("./orchestrator/useWorkerOwners", () => { const none = () => undefined; return { useWorkerOwners: () => none }; });
vi.mock("./store", () => ({ useApp: () => ({
	projects: [], allProjects: [], currentHostId: "mac", connection: "open", hostStates: [],
	kill: vi.fn(), renameWorker: vi.fn(), setWorkerPinned: vi.fn(), restore: vi.fn(), resumeAgent: vi.fn(),
}) }));
vi.mock("./ThemeProvider", () => ({
	useTheme: () => fixtures.theme,
	useThemedStyles: (factory: (theme: object) => object) => factory(fixtures.theme),
}));
vi.mock("./archive/useArchivedSessions", () => ({
	useArchivedSessions: () => ({ rows: [], total: 0, loading: false, error: null, hasMore: false, retry: vi.fn(), loadMore: vi.fn() }),
}));
vi.mock("./worker-list-row", () => ({ WorkerListRow: "WorkerListRow" }));
vi.mock("./archived-worker-row", () => ({ ArchivedWorkerRow: "ArchivedWorkerRow" }));
vi.mock("./AppSymbol", () => ({ AppSymbol: "AppSymbol" }));
vi.mock("./Spinner", () => ({ Spinner: "Spinner" }));
vi.mock("./ui", () => ({ ListSectionHeader: "ListSectionHeader" }));
vi.mock("./haptics", () => ({ haptics: { success: vi.fn(), error: vi.fn(), warning: vi.fn() } }));
vi.mock("./pressFeedback", () => ({ usePressFeedback: () => ({ android_ripple: undefined, pressed: {} }) }));
vi.mock("./refreshControlColors", () => ({ refreshControlColors: () => ({}) }));

import { WorkerBoardList } from "./worker-board-list";
import { setSectionFolded } from "./boardSectionsStore";
import { fontScaleCap } from "./tokens";

let renderer: ReactTestRenderer;

function worker(id: string, lastEventAt: string, lastInteractionAt = lastEventAt): DashboardSession {
	return {
		id, projectId: "project-1", status: "working", mode: "chat", branch: null,
		issueId: null, issueTitle: null, userPrompt: null, displayName: null, summary: null,
		createdAt: "2026-11-01T00:00:00Z", lastActivityAt: lastEventAt, lastEventAt, lastInteractionAt,
	} as DashboardSession;
}

function board(sessions: DashboardSession[], props: Partial<Parameters<typeof WorkerBoardList>[0]> = {}) {
	return <WorkerBoardList sessions={sessions} contentBottomInset={0} contentInsetAdjustmentBehavior="automatic" refreshing={false} onRefresh={() => {}} {...props} />;
}

function shownOrder(): string[] {
	return renderer.root.findAllByType("WorkerListRow" as never).map((row) => row.props.session.id);
}

const older = worker("older", "2026-11-01T01:00:00Z");
const newer = worker("newer", "2026-11-01T02:00:00Z");

beforeEach(() => {
	fixtures.platform = "ios";
	fixtures.scrollToOffset.mockClear();
	vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
});
afterEach(() => {
	act(() => renderer?.unmount());
	// The folds are the phone's, kept for the life of the app: each case starts open.
	setSectionFolded("pinned", false);
	fixtures.storage.clear();
	vi.unstubAllGlobals();
});

describe("WorkerBoardList's pull to refresh", () => {
	const spinner = () => renderer.root.findByType("FlatList" as never).props.refreshControl.props;

	// UIKit already sets iOS's spinner under the large-title bar. An offset
	// moved it a whole header height lower, onto the rows, and it jumped as the
	// bar's height changed during the pull.
	it("leaves iOS's spinner where UIKit puts it, even under a clear header", () => {
		act(() => { renderer = create(board([older], { overlayTopInset: 152 })); });
		expect(spinner().progressViewOffset).toBeUndefined();
	});

	it("starts Android's spinner below the bar the list runs under", () => {
		fixtures.platform = "android";
		act(() => { renderer = create(board([older], { overlayTopInset: 80 })); });
		expect(spinner().progressViewOffset).toBe(80);
	});
});


