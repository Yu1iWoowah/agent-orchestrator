import { describe, expect, it } from "vitest";
import { canonicalLanguage } from "./code-highlight";

describe("canonicalLanguage", () => {

	it("is case-insensitive, because a fence label is free text", () => {
		expect(canonicalLanguage("Go")).toBe("go");
		expect(canonicalLanguage("JSON")).toBe("json");
	});
});
