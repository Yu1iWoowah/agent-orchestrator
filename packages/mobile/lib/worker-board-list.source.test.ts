import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";

function source(relativePath: string): string {
	return readFileSync(fileURLToPath(new URL(relativePath, import.meta.url)), "utf8");
}

const list = source("./worker-board-list.tsx");
const board = source("../app/(tabs)/(workers)/index.tsx");

describe("worker board list identity", () => {

	// Memoised rows kept the old text size's measurements after a live change.
	it("rebuilds the list when the text size changes", () => {
		expect(list).toContain("const { fontScale } = useWindowDimensions();");
	});
});

describe("worker row working indicator", () => {
	const ui = source("./ui.tsx");

	// One decision, read inside the primitive, so a new consumer cannot forget
	// Reduce Motion.
	it("drives the dot's pulse off the motion rules", () => {
		expect(ui).toContain("export function useBreathing(");
		expect(ui).toContain("shouldBreathe(reduceMotion, enabled)");
		expect(ui).toContain("const pulse = useBreathing(breathing);");
	});
});

describe("worker row machine", () => {
	const archived = source("./archived-worker-row.tsx");

	// A board whose rows are all on one machine names it once at its head; the
	// same name on every row only crowded the details. Archived rows too.
	it("leaves each row's machine off when the page names the one machine", () => {
		expect(list).toContain("showMachine ? sessionMachineIdentity(session) : undefined");
		expect(archived).toContain("showMachine ? sessionMachineIdentity(session) : undefined");
		expect(list.match(/showMachine=\{showMachine\}/g)).toHaveLength(2);
		expect(board).toContain("showMachine={!boardMachine}");
	});
});
