import { afterEach, describe, expect, it, vi } from "vitest";
import { boundedListTarget, isListNavigationKey, listNavigationTarget, measureVisibleRows, mountLimitForTarget } from "./list-navigation";

describe("listNavigationTarget", () => {
	const move = (key: Parameters<typeof listNavigationTarget>[0], index: number, pageRows = 1) =>
		listNavigationTarget(key, index, 10, pageRows);

	it("moves up and down one row, clamped to the first and last rows", () => {
		expect(move("ArrowDown", 1)).toBe(2);
		expect(move("ArrowUp", 2)).toBe(1);
		expect(move("ArrowUp", 0)).toBe(0);
		expect(move("ArrowDown", 9)).toBe(9);
	});

	it("goes to the first and last items with Home and End", () => {
		expect(move("Home", 6)).toBe(0);
		expect(move("End", 1)).toBe(9);
	});

	it("pages by whole rows, then to the first or last item", () => {
		expect(move("PageDown", 1, 2)).toBe(3);
		expect(move("PageDown", 0, 1)).toBe(1);
		expect(move("PageDown", 3, 5)).toBe(8);
		expect(move("PageDown", 9, 2)).toBe(9);
		expect(move("PageUp", 9, 1)).toBe(8);
		expect(move("PageUp", 6, 5)).toBe(1);
		expect(move("PageUp", 2, 1)).toBe(1);
	});

	it("treats an empty list as nothing", () => {
		expect(listNavigationTarget("ArrowDown", 0, 0, 1)).toBe(-1);
		expect(listNavigationTarget("ArrowUp", 7, 3, 1)).toBe(1);
	});

	it("knows its keys", () => {
		expect(isListNavigationKey("PageDown")).toBe(true);
		expect(isListNavigationKey("Enter")).toBe(false);
	});
});

describe("boundedListTarget", () => {
	it("lets a move mount at most a bounded number of items past those mounted", () => {
		// End in 5,000 items with 24 mounted stops on the 120th, not the 5,000th.
		expect(boundedListTarget(4999, 24, 96)).toBe(119);
		// Pressing End again goes on from the larger window.
		expect(boundedListTarget(4999, 144, 96)).toBe(239);
		// Within the bound, the move is unchanged.
		expect(boundedListTarget(30, 24, 96)).toBe(30);
		expect(boundedListTarget(5, 24, 96)).toBe(5);
		expect(boundedListTarget(-1, 24, 96)).toBe(-1);
	});
});

describe("mountLimitForTarget", () => {
	it("keeps the page past the target inside the per-press budget", () => {
		// End from 24 mounted: target 119 fills the 96-row budget exactly; no page past it.
		const end = mountLimitForTarget(boundedListTarget(4999, 24, 96), 24, 24, 96);
		expect(end).toBe(120);
		expect(end - 24).toBeLessThanOrEqual(96);
		// Room left in the budget: the target and a page past it.
		expect(mountLimitForTarget(30, 24, 24, 96)).toBe(55);
		// Part of a page fits.
		expect(mountLimitForTarget(100, 24, 24, 96)).toBe(120);
		// The target itself is always mounted.
		expect(mountLimitForTarget(200, 24, 24, 96)).toBe(201);
	});
});

describe("list measurement", () => {
	afterEach(() => vi.restoreAllMocks());

	const listOf = (heights: number[]) => {
		const list = document.createElement("div");
		let top = 0;
		for (const height of heights) {
			const item = document.createElement("div");
			const rowTop = top;
			vi.spyOn(item, "getBoundingClientRect").mockReturnValue({ top: rowTop, bottom: rowTop + height } as DOMRect);
			list.append(item);
			top += height;
		}
		return list;
	};

	it("counts the whole rows that fit from the current row, by their positions", () => {
		const viewport = document.createElement("div");
		Object.defineProperty(viewport, "clientHeight", { value: 250 });
		// Rows 190, 190, 30 and 30 px tall with no gap.
		const list = listOf([190, 190, 30, 30]);
		// From the first row only it fits; the average height would say two.
		expect(measureVisibleRows(viewport, list, 0)).toBe(1);
		// From the second row: 190 + 30 + 30 fill the 250 px exactly.
		expect(measureVisibleRows(viewport, list, 1)).toBe(3);
		expect(measureVisibleRows(viewport, list, 2)).toBe(2);
	});

	it("counts the rows above for PageUp, from the last row", () => {
		const viewport = document.createElement("div");
		Object.defineProperty(viewport, "clientHeight", { value: 100 });
		// Four rows of 30 px.
		const list = listOf([30, 30, 30, 30]);
		// From the last row, three rows (90 px) fit going up; nothing is below it.
		expect(measureVisibleRows(viewport, list, 3, -1)).toBe(3);
		expect(measureVisibleRows(viewport, list, 3, 1)).toBe(1);
		// PageUp from the last row then moves those three rows.
		expect(listNavigationTarget("PageUp", 3, 4, measureVisibleRows(viewport, list, 3, -1))).toBe(0);
		expect(measureVisibleRows(viewport, list, 0, 1)).toBe(3);
	});

	it("measures one row without a viewport, items or layout", () => {
		const viewport = document.createElement("div");
		const list = document.createElement("div");
		expect(measureVisibleRows(null, list, 0)).toBe(1);
		expect(measureVisibleRows(viewport, list, 0)).toBe(1);
		list.append(document.createElement("div"), document.createElement("div"));
		// jsdom lays nothing out: every rect is zero.
		expect(measureVisibleRows(viewport, list, 0)).toBe(1);
	});
});
