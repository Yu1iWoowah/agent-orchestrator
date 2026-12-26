import { act, create, type ReactTestInstance, type ReactTestRenderer } from "react-test-renderer";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const fixtures = vi.hoisted(() => ({
	theme: new Proxy({}, { get: (_target, key) => `#${String(key)}` }),
	detent: vi.fn(),
	reduceMotion: false,
	events: new Map<string, () => void>(),
	// When set, a glide leaves the blob where it was for the JS thread, as a
	// glide still under way on the UI thread does.
	midGlide: false,
	glides: [] as number[],
	// The completions of glides left under way, to deliver by hand.
	finishes: [] as ((finished: boolean) => void)[],
	setOptions: vi.fn(),
	os: "ios",
}));

vi.mock("expo-router", () => ({ useNavigation: () => ({ setOptions: fixtures.setOptions }) }));

vi.mock("./ThemeProvider", () => ({ useTheme: () => fixtures.theme, useThemedStyles: (make: (theme: object) => object) => make(fixtures.theme) }));
vi.mock("./haptics", () => ({ haptics: { detent: fixtures.detent, select: () => {} } }));
vi.mock("lucide-react-native/icons/zap", () => ({ default: "Zap" }));
vi.mock("./AppSymbol", () => ({ AppSymbol: "AppSymbol" }));
vi.mock("./effort-slider-veil", () => ({ EffortSliderVeil: "EffortSliderVeil" }));
vi.mock("./gradient-text", async () => {
	const React = await import("react");
	return { GradientText: ({ children, ...props }: { children?: React.ReactNode }) => React.createElement("GradientText", props, children) };
});
vi.mock("./useReducedMotion", () => ({ useReducedMotion: () => fixtures.reduceMotion }));
// Over the keyboard, the overlay is a window of its own; here it is drawn in place.
vi.mock("react-native-keyboard-controller", async () => {
	const React = await import("react");
	return {
		OverKeyboardView: ({ children, ...props }: { children?: React.ReactNode }) => React.createElement("OverKeyboardView", props, children),
		useReanimatedKeyboardAnimation: () => ({ height: { value: 0 }, progress: { value: 0 } }),
	};
});
vi.mock("react-native-safe-area-context", () => ({ useSafeAreaInsets: () => ({ top: 0, bottom: 0, left: 0, right: 0 }) }));
vi.mock("react-native", async () => {
	const React = await import("react");
	const host = (name: string) => ({ children, ...props }: { children?: React.ReactNode }) => React.createElement(name, props, children);
	return { BackHandler: { addEventListener: () => ({ remove: () => {} }) }, DeviceEventEmitter: { addListener: (name: string, handler: () => void) => { fixtures.events.set(name, handler); return { remove: () => fixtures.events.delete(name) }; } }, Keyboard: { isVisible: () => true, addListener: () => ({ remove: () => {} }) }, Platform: { get OS() { return fixtures.os; }, Version: 34 }, StyleSheet: { create: (styles: object) => styles, absoluteFill: {} }, Pressable: host("Pressable"), Text: host("Text"), View: host("View"), useWindowDimensions: () => ({ width: 400, height: 800 }) };
});
// The pan's builder keeps its callbacks, so a test can play a drag through them.
vi.mock("react-native-gesture-handler", async () => {
	const React = await import("react");
	const pan = () => {
		const handlers: Record<string, (event?: { x: number }) => void> = {};
		const builder = {
			handlers,
			runOnJS: () => builder,
			minDistance: (distance: number) => { handlers.minDistance = () => distance; return builder; },
			onBegin: (fn: () => void) => { handlers.begin = fn; return builder; },
			onUpdate: (fn: () => void) => { handlers.update = fn; return builder; },
			onFinalize: (fn: () => void) => { handlers.finalize = fn; return builder; },
		};
		return builder;
	};
	return {
		Gesture: { Pan: pan },
		GestureDetector: ({ gesture, children }: { gesture: unknown; children?: React.ReactNode }) => React.createElement("GestureDetector", { gesture }, children),
		GestureHandlerRootView: ({ children, ...props }: { children?: React.ReactNode }) => React.createElement("GestureHandlerRootView", props, children),
		Pressable: ({ children, style, ...props }: { children?: React.ReactNode | ((state: { pressed: boolean }) => React.ReactNode); style?: unknown }) =>
			React.createElement("Pressable", { ...props, style: typeof style === "function" ? style({ pressed: false }) : style }, typeof children === "function" ? children({ pressed: false }) : children),
	};
});
// The drag's worklets call JS through scheduleOnRN; here it calls at once.
vi.mock("react-native-worklets", () => ({ scheduleOnRN: (fn: (...args: unknown[]) => void, ...args: unknown[]) => fn(...args) }));
vi.mock("react-native-reanimated", async () => {
	const React = await import("react");
	return {
		default: { View: ({ children, ...props }: { children?: React.ReactNode }) => React.createElement("AnimatedView", props, children) },
		Easing: { out: (value: unknown) => value, cubic: null },
		FadeIn: { duration: () => "fade-in" },
		FadeOut: { duration: () => "fade-out" },
		useSharedValue: (initial: unknown) => React.useRef((() => {
			let value = initial;
			return {
				get value() { return value; },
				set value(next: unknown) { if (typeof next !== "object" || next === null) value = next; },
			};
		})()).current,
		useAnimatedStyle: (style: () => unknown) => style,
		interpolateColor: (value: number, input: number[], output: string[]) => (value <= input[0] ? output[0] : output[output.length - 1]),
		withTiming: (value: number, _config?: unknown, done?: (finished: boolean) => void) => {
			fixtures.glides.push(value);
			if (fixtures.midGlide) {
				if (done) fixtures.finishes.push(done);
				return { glidingTo: value };
			}
			done?.(true);
			return value;
		},
		runOnJS: (fn: unknown) => fn,
	};
});

import { EffortSlider, EffortSliderOverlay } from "./effort-slider";
import { markTouchInside, onTouchOutside, rootTouchStart } from "./touchOutside";

const levels = (selected?: string) => ["low", "medium", "high", "xhigh", "max"].map((value) => ({ value, label: value[0].toUpperCase() + value.slice(1), selected: value === selected }));

let renderer: ReactTestRenderer | undefined;
beforeEach(() => { fixtures.detent.mockClear(); fixtures.setOptions.mockClear(); fixtures.midGlide = false; fixtures.glides = []; fixtures.finishes = []; fixtures.os = "ios"; fixtures.reduceMotion = false; });
afterEach(() => { act(() => renderer?.unmount()); renderer = undefined; });

const hostType = (node: ReactTestInstance): string => (typeof node.type === "string" ? node.type : "");

async function render(selected?: string) {
	const onChoose = vi.fn();
	const onRelease = vi.fn();
	await act(async () => { renderer = create(<EffortSlider choices={levels(selected)} onChoose={onChoose} onRelease={onRelease} />); });
	const root = renderer!.root;
	const track = () => root.findAll((node) => hostType(node) === "View" && node.props.testID === "effort-slider")[0];
	// A 240-wide track: stops at 20, 70, 120, 170, 220.
	// The track measures itself; the card around it carries the accessibility.
	const trackView = () => root.findAll((node) => hostType(node) === "View" && node.props.testID === "effort-slider-track")[0];
	await act(async () => trackView().props.onLayout({ nativeEvent: { layout: { width: 240 } } }));
	// The blob is the last animated view; its style function reads the shared value.
	const blobCentre = () => {
		const style = root.findAll((node) => hostType(node) === "AnimatedView" && node.props.testID === "effort-slider-blob")[0].props.style[1]() as { left: number };
		return style.left + 16;
	};
	// The pan's callbacks, from the latest render; `x` is from the track's left edge.
	const pan = () => (root.findAll((node) => hostType(node) === "GestureDetector")[0].props.gesture as { handlers: Record<string, (event?: { x: number }) => unknown> }).handlers;
	const drag = {
		begin: (x: number) => { pan().begin({ x }); },
		move: (x: number) => { pan().update({ x }); },
		end: () => { pan().finalize(); },
	};
	return {
		root,
		track,
		pan,
		drag,
		label: () => root.findAll((node) => hostType(node) === "Text" && node.props.testID === "effort-slider-value")[0].props.children,
		blobCentre,
		onChoose,
		onRelease,
	};
}

describe("effort slider", () => {
	it("pulls the blob toward the nearest level while dragging, ticking as it lands on each", async () => {
		// Positions only: no touch-down glide to catch up from.
		fixtures.reduceMotion = true;
		const { drag, blobCentre, label, onChoose } = await render("high");
		await act(async () => drag.begin(120));
		// A little off a level, the blob barely moves.
		await act(async () => drag.move(130));
		expect(blobCentre()).toBeCloseTo(124);
		expect(onChoose).not.toHaveBeenCalled();
		// Past halfway it is drawn onto the next one.
		await act(async () => drag.move(150));
		expect(blobCentre()).toBeCloseTo(154);
		await act(async () => drag.move(236));
		expect(blobCentre()).toBe(220);
		// Each level crossed shows and ticks; only the release chooses, once.
		expect(fixtures.detent).toHaveBeenCalledTimes(2);
		expect(label()).toBe("Max");
		expect(onChoose).not.toHaveBeenCalled();
		await act(async () => drag.end());
		expect(onChoose.mock.calls.map(([value]) => value)).toEqual(["max"]);
	});

	// The blob and the fill move by layout, in the same commit; the lit dots
	// ride inside the fill, clipped by it, so a dot is lit exactly where the
	// fill covers it.

	// The touch-down glide is still running when the finger moves on: the blob
	// closes on the finger over a few moves, then holds it, never trailing.

	// A re-render while the blob moves on the UI thread hands React's stale
	// position back to the native view; the track must hold still through the
	// label changing at every level crossed.

	// Android: the patched keyboard-controller window ends at the touch region
	// view, so the keys below are the keyboard's; a touch outside it (a key, the
	// header) is reported and puts the overlay away.

	// Claude Code's Ultracode, a switch at the heading's left as desktop has
	// it: its name and the level in desktop's gradient while it is on, muted
	// while it is off. It is no level, so the track keeps the model's own.

	// The pill says Ultracode is on; the track's fill shows it too, in its gradient.

	// Codex's own top level past Max: track and name in the Ultracode gradient,
	// as desktop draws it; any other level stays plain.

	// Both at the heading's right, where the thumb is; the heading stays centred
	// by an empty slot as wide at its left.

	// Claude Haiku takes no effort: the slider is only its switches.

	// Closed mid-drag (the keyboard, back), the level the finger was on is
	// still chosen, before the host hears the close.

	// A model change under the finger: the release saves the level the finger
	// was on, not the one the new list has at its index.



	// The touch-down glide unfinished when the finger moves, then stops: the
	// blob must keep gliding onto it, not stop where the move left it.

	// Regression guard: the blob must keep up with a finger that moves while the
	// touch-down glide runs. A glide alone, retargeted from where the blob was
	// on every move, left it trailing the finger for the whole drag (the slider
	// felt laggy and glitchy on a phone); each move closes much of the gap at once.


	it("glides onto the level when let go, and says the level is settled", async () => {
		const { drag, blobCentre, onRelease } = await render("high");
		await act(async () => drag.begin(60));
		await act(async () => drag.move(82));
		expect(blobCentre()).not.toBe(70);
		expect(onRelease).not.toHaveBeenCalled();
		await act(async () => drag.end());
		expect(blobCentre()).toBe(70);
		expect(onRelease).toHaveBeenCalledOnce();
	});

	it("lands a quick tap on the tapped level, not back where the blob was mid-glide", async () => {
		const { drag, onChoose } = await render("low");
		fixtures.midGlide = true;
		await act(async () => drag.begin(220));
		await act(async () => drag.end());
		expect(onChoose.mock.calls.map(([value]) => value)).toEqual(["max"]);
		expect(fixtures.glides.at(-1)).toBe(220);
	});

	// On Android the conversation under the floating slider took the drag as a
	// scroll. A pan with no distance to travel holds the touch from touch down.
	it("claims the touch as it lands, before the list under it can scroll", async () => {
		const { pan, drag, label, onRelease } = await render("low");
		expect(pan().minDistance()).toBe(0);
		await act(async () => drag.begin(170));
		expect(label()).toBe("Xhigh");
		await act(async () => drag.end());
		// A pan that ends twice (cancelled, then finalized) settles once.
		await act(async () => drag.end());
		expect(onRelease).toHaveBeenCalledOnce();
	});

	it("keeps its own touches from counting as a tap outside it", async () => {
		await act(async () => { renderer = create(<EffortSliderOverlay choices={levels("high")} onChoose={() => {}} bottom="100%" />); });
		const overlay = renderer!.root.findAll((node) => hostType(node) === "AnimatedView")[0];
		expect(overlay.props.onTouchStart).toBe(markTouchInside);
		// A touch on the chat beside the card, or through the veil, is outside it.
		expect(overlay.props.pointerEvents).toBe("box-none");
		expect(overlay.findAll((node) => hostType(node) === "EffortSliderVeil")).toHaveLength(1);
	});

	it("holds the screen's back swipe while it is up, so a drag to the right stays on the slider", async () => {
		await act(async () => { renderer = create(<EffortSliderOverlay choices={levels("low")} onChoose={() => {}} bottom="100%" />); });
		expect(fixtures.setOptions.mock.calls).toEqual([[{ gestureEnabled: false }]]);
		await act(async () => renderer!.unmount());
		renderer = undefined;
		expect(fixtures.setOptions.mock.calls.at(-1)).toEqual([{ gestureEnabled: true }]);
	});

	// The option is iOS's alone, and setting it re-renders the whole screen
	// under the slider as it opens.




	// Kept mounted between opens: hidden, it takes no touch, reads to no
	// screen reader, and leaves the screen's back swipe alone.
	// As ChatGPT's: over the keyboard, in a window of its own, so the keys stay
	// up and the field keeps its focus; a tap anywhere else only puts it away.

	// Closed, it fades rather than vanishing: its window stays up, taking no
	// touches, until the fade has played.


	it("steps a level at a time for a screen reader, and stops at the ends", async () => {
		const { track, onChoose, onRelease } = await render("xhigh");
		expect(track().props.accessibilityRole).toBe("adjustable");
		expect(track().props.accessibilityValue).toEqual({ text: "Xhigh" });
		await act(async () => track().props.onAccessibilityAction({ nativeEvent: { actionName: "increment" } }));
		await act(async () => track().props.onAccessibilityAction({ nativeEvent: { actionName: "increment" } }));
		expect(onChoose.mock.calls.map(([value]) => value)).toEqual(["max"]);
		// Each step is saved as it is taken, the slider left up for the next.
		expect(onRelease).toHaveBeenCalledOnce();
	});

	// Kept mounted across model changes; a model with fewer levels, or none,
	// must not read past them before the slider catches up.


	// Kept mounted between opens. The owner shows its pick as the chosen level
	// until the save is confirmed, and drops it when the save fails; the
	// slider must follow it back rather than keep showing the failed level.

});
