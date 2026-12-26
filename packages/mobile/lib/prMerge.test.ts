import { describe, expect, it } from "vitest";
import type { SessionPRSummary } from "./api";
import { mergeReadiness } from "./prMerge";

const ready = (): Parameters<typeof mergeReadiness>[0] => ({
	state: "open",
	url: "https://github.com/acme/repo/pull/12",
	headSha: "a".repeat(40),
	ci: { state: "passing", failingChecks: [] },
	mergeability: { state: "mergeable", reasons: [] },
	review: { decision: "approved", hasUnresolvedHumanComments: false, unresolvedBy: [] } as SessionPRSummary["review"],
});

describe("merge readiness", () => {
	it("allows an open, green, mergeable, approved PR like desktop", () => {
		expect(mergeReadiness(ready())).toMatchObject({ canMerge: true, tone: "green", label: "Ready to merge" });
		expect(mergeReadiness({ ...ready(), review: { ...ready().review, decision: "none" } }).canMerge).toBe(true);
	});

	it("blocks with desktop's label and sentence", () => {
		expect(mergeReadiness({ ...ready(), review: { ...ready().review, hasUnresolvedHumanComments: true } })).toMatchObject({ canMerge: false, tone: "amber", label: "Unresolved threads", blockReason: "threads", reason: "Merging opens once the open review threads are resolved." });
		expect(mergeReadiness({ ...ready(), review: { ...ready().review, decision: "changes_requested" } })).toMatchObject({ canMerge: false, tone: "amber", label: "Changes requested", reason: "Merging opens once the requested changes are addressed." });
		expect(mergeReadiness({ ...ready(), review: { ...ready().review, decision: "review_required" } })).toMatchObject({ canMerge: false, tone: "amber", label: "Review required" });
		expect(mergeReadiness({ ...ready(), ci: { state: "failing", failingChecks: [] } })).toMatchObject({ canMerge: false, tone: "red", label: "Checks failing", reason: "Merging opens once the failing checks pass." });
		expect(mergeReadiness({ ...ready(), mergeability: { state: "conflicting", reasons: [] } })).toMatchObject({ canMerge: false, tone: "red", label: "Merge conflict" });
		expect(mergeReadiness({ ...ready(), ci: { state: "pending", failingChecks: [] } })).toMatchObject({ canMerge: false, tone: "muted", label: "Checks running", blockReason: "checking" });
		expect(mergeReadiness({ ...ready(), state: "draft" })).toMatchObject({ canMerge: false, tone: "muted", label: "Draft", reason: "Mark it ready for review to merge." });
	});






	it("never merges without the head commit the merge is fenced to", () => {
		expect(mergeReadiness({ ...ready(), headSha: undefined }).canMerge).toBe(false);
	});

	it("reports merged and closed PRs without a merge action", () => {
		expect(mergeReadiness({ ...ready(), state: "merged", targetBranch: "main" })).toEqual({ canMerge: false, tone: "purple", label: "Merged", reason: "This pull request was merged into main." });
		expect(mergeReadiness({ ...ready(), state: "closed" })).toMatchObject({ canMerge: false, tone: "muted", label: "Closed" });
	});
});
