import { describe, expect, it } from "vitest";
import type { AccountState } from "./account";
import { accountSignedIn, shouldOnboard } from "./onboarding";

describe("shouldOnboard", () => {
	it("onboards a fresh install", () => {
		expect(shouldOnboard({ configured: false, skipped: false, signedIn: false })).toBe(true);
	});

	it("does not onboard once a server is configured", () => {
		expect(shouldOnboard({ configured: true, skipped: false, signedIn: false })).toBe(false);
	});

	it("does not onboard after the user skipped", () => {
		expect(shouldOnboard({ configured: false, skipped: true, signedIn: false })).toBe(false);
	});

	it("does not onboard when configured and skipped", () => {
		expect(shouldOnboard({ configured: true, skipped: true, signedIn: false })).toBe(false);
	});

	// All three load asynchronously. Acting on half-loaded state would bounce a
	// paired user onto the welcome screen for a frame on every cold start.
	it("waits while the config is still loading", () => {
		expect(shouldOnboard({ configured: null, skipped: false, signedIn: false })).toBe(false);
	});

	it("waits while the skip flag is still loading", () => {
		expect(shouldOnboard({ configured: false, skipped: null, signedIn: false })).toBe(false);
	});

	it("waits while all three are still loading", () => {
		expect(shouldOnboard({ configured: null, skipped: null, signedIn: null })).toBe(false);
	});
});
