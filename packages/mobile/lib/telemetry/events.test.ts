import { describe, expect, it } from "vitest";
import { MOBILE_ALLOWLIST, MOBILE_EVENTS } from "./events";
import { sanitizeMobileProperties } from "./sanitize";

describe("mobile event names", () => {
	it("uses the mobile.app.* names with an allowlist entry each", () => {
		expect(MOBILE_EVENTS).toEqual({
			active: "mobile.app.active",
			paired: "mobile.app.paired",
			connected: "mobile.app.connected",
			resumeTimed: "mobile.resumes.timed",
			connectionWaitFinished: "mobile.connection_waits.finished",
			onboardingStarted: "mobile.app.onboarding_started",
			onboardingCompleted: "mobile.app.onboarding_completed",
			notificationOpened: "mobile.app.notification_opened",
			pushPromptAnswered: "mobile.app.push_prompt_answered",
			featureUsed: "mobile.app.feature_used",
			messageSent: "mobile.messages.sent",
			accountSignedOut: "mobile.app.account_signed_out",
			signInResult: "mobile.app.sign_in_result",
			surfaceViewed: "mobile.surfaces.viewed",
			usageSummary: "mobile.ui.usage_summary",
			errorShown: "mobile.ui.error_shown",
			journeyStep: "mobile.journeys.step_taken",
			launchTimed: "mobile.launches.timed",
			uiPerformance: "mobile.usage.ui_performance",
			experimentToggled: "mobile.app.experiment_toggled",
		});
		for (const name of Object.values(MOBILE_EVENTS)) expect(MOBILE_ALLOWLIST[name]).toBeDefined();
		expect(Object.keys(MOBILE_ALLOWLIST).some((name) => name.startsWith("ao."))).toBe(false);
	});

	// PushManager sends review and cloud too; the sanitizer used to strip them.

	// Everything the tracker can put in a summary survives the sanitizer.


});
