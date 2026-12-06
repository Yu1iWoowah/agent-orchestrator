import fs from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";
import { harnessInitial, hasLogo } from "./harnessLogo";

const repo = path.join(__dirname, "..", "..", "..");

// The harnesses the daemon accepts, read from the daemon itself so a new one
// cannot ship without a mark here.
const daemonHarnesses = [
	...fs.readFileSync(path.join(repo, "backend", "internal", "domain", "harness.go"), "utf8")
		.matchAll(/^\s*Harness\w+\s+AgentHarness = "([^"]+)"$/gm),
].map(([, id]) => id);

// The fake harness exists only for tests and intentionally has no brand asset.
// mastra-code is accepted by the daemon but its mark is not shipped yet: the
// desktop has no logo for it in this fork (its spawn/delegate wire is pending).
const NO_ASSET = ["fake", "mastra-code"];

describe("logo registry", () => {
	it("has a mark for every harness the daemon accepts", () => {
		expect(daemonHarnesses.length).toBeGreaterThan(40);
		for (const h of daemonHarnesses.filter((h) => !NO_ASSET.includes(h))) {
			expect(hasLogo(h), h).toBe(true);
		}
	});

	it("has no mark for the harnesses that ship none, rather than a stand-in", () => {
		for (const h of NO_ASSET) expect(hasLogo(h), h).toBe(false);
	});

	// Desktop's toAgentProvider() funnels anything unrecognised into "codex", so
	// an unknown agent renders as the Codex logo — confidently wrong.
	it("does not claim a mark for an unknown harness", () => {
		expect(hasLogo("some-new-agent")).toBe(false);
		expect(hasLogo(undefined)).toBe(false);
		expect(hasLogo(null)).toBe(false);
		expect(hasLogo("  ")).toBe(false);
	});

	it("is case- and whitespace-insensitive", () => {
		expect(hasLogo("Claude-Code")).toBe(true);
		expect(hasLogo(" codex ")).toBe(true);
	});
});

describe("harnessInitial", () => {
	it("gives the uppercase initial", () => {
		expect(harnessInitial("unknown-agent")).toBe("U");
		expect(harnessInitial("fake")).toBe("F");
	});

	it("falls back to a question mark rather than rendering nothing", () => {
		expect(harnessInitial("")).toBe("?");
		expect(harnessInitial("   ")).toBe("?");
		expect(harnessInitial(undefined)).toBe("?");
	});
});
