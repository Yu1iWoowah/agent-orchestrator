import { fireEvent, render, screen } from "@testing-library/react";
import { createRef } from "react";
import { describe, expect, it, vi } from "vitest";
import { SessionInspectorRail, inspectorSizing } from "./SessionInspectorRail";

describe("SessionInspectorRail", () => {
	const splitRef = createRef<HTMLDivElement>();
	const rail = (sessionKey: string, isOpen: boolean) => <SessionInspectorRail
		sessionKey={sessionKey}
		isOpen={isOpen}
		settledClosed={!isOpen}
		sizing={inspectorSizing("summary")}
		splitRef={splitRef}
	><input aria-label="Inspector draft" defaultValue="preserved" /></SessionInspectorRail>;

	it.each([[false, true], [true, false], [true, true], [false, false]])(
		"restores %s → %s across sessions without animating or remounting content",
		(from, to) => {
			const { rerender, container } = render(rail("first", from));
			const draft = screen.getByLabelText("Inspector draft");
			rerender(rail("second", to));
			expect(screen.getByTestId("panel-inspector")).toHaveAttribute("data-motion", "instant");
			expect(container.querySelector('[data-slot="inspector-gap"]')).toHaveAttribute("data-motion", "instant");
			expect(screen.getByLabelText("Inspector draft")).toBe(draft);
			expect(draft).toHaveValue("preserved");
			rerender(rail("second", to));
			expect(screen.getByTestId("panel-inspector")).toHaveAttribute("data-motion", "instant");
		},
	);

	it.each(["blur", "pointercancel", "unmount"] as const)("preserves the Inspector drag width on %s", (end) => {
		window.localStorage.removeItem("ao.inspector.widthPx");
		const view = render(rail("interrupted-drag", true));
		const handle = screen.getByTestId("inspector-resize-handle");
		fireEvent.pointerDown(handle, { clientX: 500, pointerId: 7 });
		fireEvent.pointerMove(window, { clientX: 460, pointerId: 7 });
		if (end === "unmount") view.unmount();
		else if (end === "blur") fireEvent(window, new Event("blur"));
		else fireEvent.pointerCancel(window, { pointerId: 7 });
		expect(window.localStorage.getItem("ao.inspector.widthPx")).toBe("540");
		expect(document.body).not.toHaveClass("is-resizing-x");
	});

	it("toggles open and closed instantly within the current session and across navigation", () => {
		const { rerender, container } = render(rail("first", false));
		const gap = container.querySelector<HTMLElement>('[data-slot="inspector-gap"]')!;
		const panel = screen.getByTestId("panel-inspector");
		expect(gap.style.width).toBe("0px");
		expect(panel).toHaveAttribute("data-motion", "instant");

		rerender(rail("first", true));
		expect(panel).toHaveAttribute("data-motion", "instant");
		expect(gap).toHaveAttribute("data-motion", "instant");
		expect(gap.style.width).toBe("var(--ao-inspector-w, 500px)");
		expect(panel.style.clipPath).toBe("");
		expect(panel.style.transform).toBe("");

		rerender(rail("first", false));
		expect(panel).toHaveAttribute("data-motion", "instant");
		expect(gap.style.width).toBe("0px");

		rerender(rail("second", true));
		expect(panel).toHaveAttribute("data-motion", "instant");
		expect(gap.style.width).toBe("var(--ao-inspector-w, 500px)");
	});

	it("settles a close before paint for both navigation and in-session toggles", () => {
		const onClose = vi.fn();
		const closing = (sessionKey: string, isOpen: boolean) => <SessionInspectorRail
			sessionKey={sessionKey}
			isOpen={isOpen}
			settledClosed={false}
			onCloseAnimationComplete={onClose}
			sizing={inspectorSizing("summary")}
			splitRef={splitRef}
		>content</SessionInspectorRail>;
		const { rerender } = render(closing("first", true));
		rerender(closing("first", false));
		expect(onClose).toHaveBeenCalledTimes(1);

		rerender(closing("second", true));
		rerender(closing("third", false));
		expect(onClose).toHaveBeenCalledTimes(2);
	});

});
