import type { BrowserWindow, IpcMainEvent, WebContents } from "electron";
import type { TrayController } from "./tray";
import { TRAY_OPEN_SESSION_CHANNEL, type TrayAttentionState, type TrayOpenSessionTarget } from "../shared/tray";
import { OPEN_SETTINGS_SHORTCUT_CHANNEL } from "../shared/shortcuts";

export function isTrayEnabled(platform: NodeJS.Platform): boolean {
	return platform === "darwin" || platform === "win32" || platform === "linux";
}

export type TrayLifecycleDeps = {
	getWindow: () => BrowserWindow | null;
	getContents?: () => WebContents | null;
	getTrayController: () => TrayController | null;
	focusWindow: () => void;
};

export type TrayLifecycle = {
	openSession(target: TrayOpenSessionTarget): void;
	openProtectedSides(): void;
	clearRendererReady(): void;
	handleSetAttentionState(event: IpcMainEvent, state: TrayAttentionState): void;
	handleRendererReady(event: IpcMainEvent): void;
	clearPendingTarget(): void;
	clear(): void;
	dispose(): void;
};

export function createTrayLifecycle(deps: TrayLifecycleDeps): TrayLifecycle {
	let pendingTarget: TrayOpenSessionTarget | null = null;
	let pendingProtectedSides = false;
	let readyContents: WebContents | null = null;

	function getContents(): WebContents | null {
		return deps.getContents?.() ?? deps.getWindow()?.webContents ?? null;
	}

	function isFromMainWindow(event: IpcMainEvent): boolean {
		const contents = getContents();
		return contents !== null && event.sender === contents;
	}

	function clearPendingTarget(): void {
		pendingTarget = null;
	}

	function flushProtectedSides(): void {
		const contents = getContents();
		if (!pendingProtectedSides || !contents || contents !== readyContents) return;
		pendingProtectedSides = false;
		contents.send(OPEN_SETTINGS_SHORTCUT_CHANNEL, "protectedSides");
	}

	return {
		openProtectedSides() {
			pendingProtectedSides = true;
			deps.focusWindow();
			flushProtectedSides();
		},
		clearRendererReady() { readyContents = null; },
		openSession(target) {
			const contents = getContents();
			deps.focusWindow();
			if (contents && !contents.isLoading()) {
				contents.send(TRAY_OPEN_SESSION_CHANNEL, target);
				return;
			}
			pendingTarget = target;
		},
		handleSetAttentionState(event, state) {
			const tray = deps.getTrayController();
			if (!tray || !isFromMainWindow(event)) return;
			tray.setState(state);
		},
		handleRendererReady(event) {
			if (!isFromMainWindow(event)) return;
			readyContents = event.sender;
			flushProtectedSides();
			const target = pendingTarget;
			pendingTarget = null;
			if (target) getContents()?.send(TRAY_OPEN_SESSION_CHANNEL, target);
		},
		clear() {
			clearPendingTarget();
			deps.getTrayController()?.clear();
		},
		clearPendingTarget,
		dispose() {
			deps.getTrayController()?.dispose();
		},
	};
}
