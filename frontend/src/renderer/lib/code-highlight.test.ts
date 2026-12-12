// @vitest-environment node
import { describe, expect, it } from "vitest";
import { canonicalLanguage } from "./code-highlight";

describe("canonicalLanguage", () => {

	it("is case-insensitive, because a fence label is free text", () => {
		expect(canonicalLanguage("Go")).toBe("go");
		expect(canonicalLanguage("JSON")).toBe("json");
	});
	it("returns nothing for a label with no grammar, so no chunk is fetched", () => {
		expect(canonicalLanguage("brainfuck")).toBeUndefined();
		expect(canonicalLanguage("text")).toBeUndefined();
		expect(canonicalLanguage("log")).toBeUndefined();
		expect(canonicalLanguage("constructor")).toBeUndefined();
		expect(canonicalLanguage("__proto__")).toBeUndefined();
		expect(canonicalLanguage(undefined)).toBeUndefined();
	});

});
