import { useSettings } from "./useSettings";

export type OrchestratorMode = "v1" | "v2";

/**
 * Which interface the app shows over the same projects: V1 (projects) or V2
 * (bots). It is this desktop's choice and covers every local and self-hosted
 * project. It fails closed to V1: settings still loading, or a daemon that
 * predates the setting, read as V1.
 */
export function useOrchestratorMode(enabled = true): OrchestratorMode {
	const { settings } = useSettings(undefined, enabled);
	return enabled && settings?.orchestratorMode === "v2" ? "v2" : "v1";
}

/** V2 from the settings already loaded, without a fetch of its own. */
export function useOrchestratorV2Cached(): boolean {
	return useSettings(undefined, false).settings?.orchestratorMode === "v2";
}

/** Whether this daemon knows the setting at all. */
export function useOrchestratorModeSupported(): boolean {
	const { settings } = useSettings();
	return settings?.orchestratorMode === "v1" || settings?.orchestratorMode === "v2";
}
