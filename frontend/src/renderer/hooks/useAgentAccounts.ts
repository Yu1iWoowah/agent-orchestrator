import { useQuery, useQueryClient } from "@tanstack/react-query";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";
import type { components } from "../../api/schema";
import { appI18n } from "../i18n";
import { apiErrorCode, apiErrorDetails, apiErrorMessage } from "../lib/api-client";

import { clientForSessionHost } from "../lib/host-clients";
import { LOCAL_HOST, type HostId } from "../lib/hosts";
import type { AgentReadinessSnapshot } from "./useAgentReadinessQuery";
import { sessionInterfaceTransitionQueryKey } from "./useSessionInterfaceTransition";

export type AgentAccount = components["schemas"]["AgentAccountResponse"];
export type AgentAccountProvider = AgentAccount["provider"];
export type AgentAccountColor = NonNullable<AgentAccount["color"]>;
export type AgentAccountLimitWindow = components["schemas"]["AgentAccountLimitWindow"];
export type AgentAccountLogin = components["schemas"]["StartAgentAccountLoginResponse"];

export type AgentAccountUsageOwner = components["schemas"]["AgentAccountUsageOwner"];

export const agentAccountsQueryKey = ["agent-accounts"] as const;
const remoteHost = (hostId?: HostId) => (hostId && hostId !== LOCAL_HOST ? hostId : undefined);
export const agentAccountsQueryKeyFor = (hostId?: HostId) => {
	const host = remoteHost(hostId);
	return host ? [...agentAccountsQueryKey, "host", host] : agentAccountsQueryKey;
};
const usageQueryKey = (hostId?: HostId) => [...agentAccountsQueryKeyFor(hostId), "usage"];
const sessionAccountsKey = (sessionId: string, hostId?: HostId) => [...agentAccountsQueryKeyFor(hostId), "session", sessionId];
const client = (hostId?: HostId) => clientForSessionHost(remoteHost(hostId));

/** The harness whose CLI each account provider signs in. */
export const agentAccountProviderHarness = { claude: "claude-code", codex: "codex", agy: "agy" } as const satisfies Record<AgentAccountProvider, string>;

/** The account a harness signs in with, or null when it has none. */
export function agentAccountProviderFor(harness: string | undefined): AgentAccountProvider | null {
	return (Object.keys(agentAccountProviderHarness) as AgentAccountProvider[]).find((provider) => agentAccountProviderHarness[provider] === harness) ?? null;
}

/** New sessions start on a saved account, so readiness is that account's
 * sign-in; the CLI's own login is read from its row in the accounts list. */
export function followsSavedAccount(agent: AgentReadinessSnapshot | undefined): boolean {
	return Boolean(agent?.authentication.diagnostics?.some((step) => step.code === "saved_default_account"));
}

export function agentAccountErrorMessage(error: unknown, accountEmail?: string): string {
	const code = typeof error === "string" ? error : apiErrorCode(error);
	switch (code) {
		case "AGENT_ACCOUNT_IN_USE": {
			const details = apiErrorDetails(error);
			if (details?.scheduled !== true) return appI18n.t("settings.agentAccounts.inUse");
			const name = details.reviewerSessionName;
			return typeof name === "string" && name !== ""
				? appI18n.t("settings.agentAccounts.cleanupScheduledReviewer", { name })
				: appI18n.t("settings.agentAccounts.cleanupScheduled");
		}
		case "AGENT_ACCOUNT_LEGACY_IDENTITY_CONFLICT":
		case "account_legacy_identity_conflict":
			return appI18n.t("settings.agentAccounts.legacyIdentityConflict");
		case "account_identity_mismatch":
			return accountEmail
				? appI18n.t("settings.agentAccounts.loginMismatch", { email: accountEmail })
				: appI18n.t("settings.agentAccounts.identityMismatch");
		case "account_provider_unavailable":
			return appI18n.t("settings.agentAccounts.providerUnavailable");
		case "AGENT_ACCOUNT_CREDENTIAL_STORE_UNSUPPORTED":
		case "account_credential_store_unsupported":
			return appI18n.t("settings.agentAccounts.credentialStoreUnsupported");
		case "AGENT_ACCOUNT_UNAVAILABLE_HOME_OCCUPIED":
		case "account_unavailable_home_occupied":
			return appI18n.t("settings.agentAccounts.unavailableHomeOccupied");
		case "AGENT_ACCOUNT_STORAGE_UNSAFE":
		case "account_storage_unsafe":
			return appI18n.t("settings.agentAccounts.storageUnsafe");
		case "AGENT_ACCOUNT_STORAGE_UNAVAILABLE":
		case "account_storage_unavailable":
			return appI18n.t("settings.agentAccounts.storageUnavailable");
		case "AGENT_ACCOUNT_STORAGE_UNSUPPORTED":
		case "account_storage_unsupported":
			return appI18n.t("settings.agentAccounts.storageUnsupported");
		default:
			return apiErrorMessage(error);
	}
}

function unwrap<T>({ data, error }: { data?: T; error?: unknown }): T {
	if (error) throw new Error(agentAccountErrorMessage(error));
	return data as T;
}

export async function fetchAgentAccounts(refresh = false, hostId?: HostId, cached = false) {
	return unwrap(await client(hostId).GET("/api/v1/agents/accounts", { params: { query: refresh ? { refresh: true } : cached ? { cached: true } : {} } }))?.accounts ?? [];
}

/** Every account with its limits. The daemon reuses a reading for five minutes. */
export function useAgentAccounts(enabled = true, hostId?: HostId) {
	return useQuery({
		queryKey: agentAccountsQueryKeyFor(hostId),
		queryFn: () => fetchAgentAccounts(false, hostId, true),
		refetchInterval: (query) => query.state.data?.some((account) => account.refreshing) ? 2_000 : 60_000,
		refetchOnWindowFocus: true,
		enabled,
	});
}

export const agentAccountProviderNames: Record<AgentAccountProvider, string> = { claude: "Claude Code", codex: "Codex", agy: "AGY" };

type AccountNameT = (key: "settings.agentAccounts.cliLoginOf" | "settings.agentAccounts.oauthToken" | "settings.agentAccounts.apiKeyDefaultName", options?: { provider: string }) => string;

/** Whether an account bills per token (an API key): it has no limits and
 * never moves at a usage limit. */
export function agentAccountPerToken(account: { kind?: AgentAccount["kind"] }): boolean {
	return account.kind === "api_key";
}

/** Whether new work can start on an account: a subscription signed in as its
 * own login, or a per-token account that is logged in. */
export function agentAccountUsable(account: Pick<AgentAccount, "signedIn" | "loggedIn"> & { kind?: AgentAccount["kind"] }): boolean {
	return agentAccountPerToken(account) ? account.loggedIn : account.signedIn;
}

/** An account's name: its email, or the label of an API key account. A
 * Claude login without an email is a CLAUDE_CODE_OAUTH_TOKEN login, which
 * reports no identity. */
export function agentAccountName(account: Pick<AgentAccount, "email" | "provider"> & { signedIn?: boolean; kind?: AgentAccount["kind"]; name?: string }, t: AccountNameT): string {
	if (account.kind === "api_key") return account.name || t("settings.agentAccounts.apiKeyDefaultName");
	// A name the user gave leads, so two logins of one provider tell apart at a glance.
	if (account.email) return account.name && account.name !== account.email ? `${account.name} · ${account.email}` : account.email;
	// A login that reports no email: its label stands in.
	if (account.name) return account.name;
	return account.provider === "claude" && account.signedIn
		? t("settings.agentAccounts.oauthToken")
		: t("settings.agentAccounts.cliLoginOf", { provider: agentAccountProviderNames[account.provider] });
}

/** An account as the session and new-task pickers list it: its label plus what its badge shows.
 * `letters` is accountLetters over every account of the provider, not only the listed ones, so a
 * badge shows the same letters here as in Settings. */
export function agentAccountChoiceOption(account: AgentAccount, peers: readonly AgentAccount[], t: AccountNameT, letters: ReadonlyMap<string, string>) {
	return {
		id: account.id,
		label: agentAccountLabel(account, peers, t),
		disabled: !agentAccountUsable(account),
		name: account.name || undefined,
		email: account.email || undefined,
		color: account.color,
		letters: letters.get(account.id),
	};
}

export function withoutSameLogins<T extends Pick<AgentAccount, "id" | "sameLoginAs">>(accounts: T[], keepId?: string): T[] {
	const ids = new Set(accounts.map((account) => account.id));
	const twinOf = (account: T) => account.sameLoginAs && ids.has(account.sameLoginAs) ? account.sameLoginAs : undefined;
	return accounts.filter((account) => account.id === keepId || !twinOf(account));
}

export function agentAccountLabel(account: Pick<AgentAccount, "id" | "email" | "provider" | "device" | "orgId" | "orgName"> & { signedIn?: boolean; kind?: AgentAccount["kind"]; name?: string }, peers: readonly Pick<AgentAccount, "id" | "email" | "orgId" | "orgName">[], t: AccountNameT): string {
	const name = agentAccountName(account, t);
	const email = account.email?.toLowerCase();
	const orgKnown = (peer: Pick<AgentAccount, "orgId" | "orgName">) => Boolean(peer.orgId || peer.orgName);
	const twins = email ? peers.filter((peer) => peer.id !== account.id && peer.email?.toLowerCase() === email && orgKnown(peer) === orgKnown(account)) : [];
	if (twins.length === 0) return name;
	const org = (peer: Pick<AgentAccount, "orgId" | "orgName">) => peer.orgId ?? `name:${peer.orgName ?? ""}`;
	const otherOrgs = twins.filter((twin) => org(twin) !== org(account));
	const parts = [name];
	if (otherOrgs.length > 0 && account.orgName) parts.push(account.orgName);
	if (account.orgId && otherOrgs.some((twin) => (twin.orgName ?? "") === (account.orgName ?? ""))) parts.push(account.orgId.slice(0, 8));
	if (account.device && twins.some((twin) => org(twin) === org(account))) parts.push(t("settings.agentAccounts.cliLoginOf", { provider: agentAccountProviderNames[account.provider] }));
	return parts.join(" · ");
}

/** A failed check of an account, said plainly. `detail` is the CLI's own
 * error, kept for a Details tooltip; `actionable` needs the user, the rest
 * clears on a later check. */
export type AgentAccountProblem = { text: string; detail: string | null; actionable: boolean };

export function describeAccountProblem(account: Pick<AgentAccount, "problem" | "problemKind" | "provider">, t: TFunction): AgentAccountProblem | null {
	const detail = account.problem?.trim() || null;
	if (!detail && !account.problemKind) return null;
	const provider = agentAccountProviderNames[account.provider];
	// A daemon from before problem kinds sends only the error text.
	switch (account.problemKind ?? "unavailable") {
		case "slow": return { text: t("settings.agentAccounts.problem.slow", { provider }), detail, actionable: false };
		case "rate_limited": return { text: t("settings.agentAccounts.problem.rateLimited", { provider }), detail, actionable: false };
		case "cli_missing": return { text: t("settings.agentAccounts.problem.cliMissing", { provider }), detail, actionable: true };
		case "other_login": return { text: t("settings.agentAccounts.problem.otherLogin"), detail, actionable: true };
		case "other_org": return { text: t("settings.agentAccounts.problem.otherOrg"), detail, actionable: true };
		default: return { text: t("settings.agentAccounts.problem.unavailable"), detail, actionable: false };
	}
}

/** Names an account by id in status text, such as "Moved from … to …". */
export function useAgentAccountLabel(enabled = true, hostId?: HostId) {
	const { t } = useTranslation();
	const accounts = useAgentAccounts(enabled, hostId);
	return (id: string | undefined) => {
		const account = accounts.data?.find((candidate) => candidate.id === id);
		return account ? agentAccountName(account, t) : t("settings.agentAccounts.removedAccount");
	};
}

export function useAgentAccountUsage(days = 30, hostId?: HostId) {
	return useQuery({
		queryKey: [...usageQueryKey(hostId), days],
		queryFn: async () => unwrap(await client(hostId).GET("/api/v1/agents/accounts/usage", { params: { query: { days } } }))?.usage ?? [],
		refetchInterval: 60_000,
	});
}

/** The account a session runs on, for each provider. */
export async function fetchSessionAgentAccounts(sessionId: string, hostId?: HostId) {
	return unwrap(await client(hostId).GET("/api/v1/agents/accounts/sessions/{sessionId}", { params: { path: { sessionId } } })) ?? {};
}

export function useSessionAgentAccounts(sessionId: string | undefined, hostId?: HostId) {
	return useQuery({
		queryKey: sessionAccountsKey(sessionId ?? "", hostId),
		refetchInterval: 15_000,
		enabled: Boolean(sessionId),
		queryFn: () => fetchSessionAgentAccounts(sessionId ?? "", hostId),
	});
}

export function useAgentAccountActions(hostId?: HostId) {
	const queryClient = useQueryClient();
	const setAccounts = (accounts: AgentAccount[]) => queryClient.setQueryData(agentAccountsQueryKeyFor(hostId), accounts);
	return {
		refresh: async () => setAccounts(await fetchAgentAccounts(true, hostId)),
		startLogin: async (provider: AgentAccountProvider) =>
			unwrap(await client(hostId).POST("/api/v1/agents/accounts/login", { body: { provider } })),
		/** Signs a saved account in again in its own folder; verify and cancel are the same as a new sign-in. */
		signInAgain: async (accountId: string) => {
			const result = await client(hostId).POST("/api/v1/agents/accounts/{accountId}/login", { params: { path: { accountId } } });
			if (result.error && apiErrorCode(result.error) === "AGENT_ACCOUNT_IN_USE") {
				const details = apiErrorDetails(result.error);
				const rows = Array.isArray(details?.usageOwners) ? details.usageOwners : [];
				const blockers = rows.flatMap((row: unknown) => {
					if (!row || typeof row !== "object" || !("blocking" in row) || row.blocking !== true || !("kind" in row)) return [];
					if (row.kind === "reviewer" && "reviewId" in row && typeof row.reviewId === "string") return ["reviewer " + row.reviewId];
					if (row.kind === "transition" && "transitionId" in row && typeof row.transitionId === "string") return ["transition " + row.transitionId];
					if (row.kind === "session" && "sessionId" in row && typeof row.sessionId === "string") return ["session " + row.sessionId];
					return [];
				});
				const summary = details?.contention ? apiErrorMessage(result.error) : agentAccountErrorMessage(result.error);
				throw new Error([summary, accountId, ...blockers].join(" · "));
			}
			return unwrap(result);
		},
		verifyLogin: async (operationId: string) => {
			const result = unwrap(await client(hostId).POST("/api/v1/agents/accounts/login/{operationId}/verify", { params: { path: { operationId } } }));
			if (result.status === "complete") await queryClient.invalidateQueries({ queryKey: agentAccountsQueryKeyFor(hostId) });
			return result;
		},
		cancelLogin: async (operationId: string) => {
			const { error } = await client(hostId).POST("/api/v1/agents/accounts/login/{operationId}/cancel", { params: { path: { operationId } } });
			if (error) throw new Error(agentAccountErrorMessage(error));
			return unwrap(await client(hostId).GET("/api/v1/agents/accounts/operations/{operationId}", { params: { path: { operationId } } }));
		},
		logout: async (accountId: string) => {
			unwrap(await client(hostId).POST("/api/v1/agents/accounts/{accountId}/logout", { params: { path: { accountId } } }));
			await queryClient.invalidateQueries({ queryKey: agentAccountsQueryKeyFor(hostId) });
		},
		makeDefault: async (accountId: string) => {
			setAccounts(unwrap(await client(hostId).POST("/api/v1/agents/accounts/{accountId}/default", { params: { path: { accountId } } })).accounts);
			await queryClient.invalidateQueries({ queryKey: ["agent-models"] });
		},
		/** Renames an account and sets its color; an empty color takes the first one no other account of the provider uses. */
		update: async (accountId: string, change: { name?: string; color?: AgentAccountColor | "" }) => {
			const updated = unwrap(await client(hostId).PATCH("/api/v1/agents/accounts/{accountId}", { params: { path: { accountId } }, body: change }));
			await queryClient.invalidateQueries({ queryKey: agentAccountsQueryKeyFor(hostId) });
			return updated;
		},
		replaceApiKey: async (accountId: string, apiKey: string) =>
			setAccounts(unwrap(await client(hostId).PUT("/api/v1/agents/accounts/{accountId}/api-key", { params: { path: { accountId } }, body: { apiKey } })).accounts),
		remove: async (accountId: string) =>
			setAccounts(unwrap(await client(hostId).DELETE("/api/v1/agents/accounts/{accountId}", { params: { path: { accountId } } })).accounts),
		useReset: async (accountId: string) => {
			const result = unwrap(await client(hostId).POST("/api/v1/agents/accounts/{accountId}/reset-credit", {
				params: { path: { accountId } }, body: { idempotencyKey: crypto.randomUUID() },
			}));
			await queryClient.invalidateQueries({ queryKey: agentAccountsQueryKeyFor(hostId) });
			return result.outcome;
		},
		/** Starts the durable move; the shared interface-transition status shows its progress. */
		switchSession: async (sessionId: string, accountId: string, stopTurn = false) => {
			const result = unwrap(await client(hostId).PUT("/api/v1/agents/accounts/sessions/{sessionId}", {
				params: { path: { sessionId } }, body: { accountId, ...(stopTurn ? { stopTurn: true } : {}) },
			}));
			await queryClient.invalidateQueries({ queryKey: sessionInterfaceTransitionQueryKey(sessionId, remoteHost(hostId)) });
			return result.transition;
		},
		refreshSession: (sessionId: string) => queryClient.invalidateQueries({ queryKey: sessionAccountsKey(sessionId, hostId) }),
	};
}

export function useAgentAccountUsageOwners(accountId: string | undefined) {
 return useQuery({queryKey:["agent-accounts","owners",accountId],enabled:Boolean(accountId),queryFn:async()=>unwrap(await client(undefined).GET("/api/v1/agents/accounts/{accountId}/usage-owners",{params:{path:{accountId:accountId??""}}})).owners});
}
