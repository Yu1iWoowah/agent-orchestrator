export const ONBOARDING_STEPS = ["welcome", "github_auth"] as const;
export type OnboardingStep = (typeof ONBOARDING_STEPS)[number];

export function onboardingStepIndex(step: OnboardingStep): number {
	return ONBOARDING_STEPS.indexOf(step);
}
