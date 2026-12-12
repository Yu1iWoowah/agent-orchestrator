import { act, create, type ReactTestRenderer } from "react-test-renderer";
import type { ReactNode } from "react";
const View = "View" as unknown as (props: { children?: ReactNode }) => ReactNode;
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const fixtures = vi.hoisted(() => ({
	backHandlers: [] as Array<() => boolean>,
	dismissKeyboard: vi.fn(),
	tap: vi.fn(),
}));
vi.mock("react-native", () => ({
	BackHandler: {
		addEventListener: (_event: string, handler: () => boolean) => {
			fixtures.backHandlers.push(handler);
			return { remove: () => { fixtures.backHandlers = fixtures.backHandlers.filter((item) => item !== handler); } };
		},
	},
	Keyboard: { dismiss: fixtures.dismissKeyboard },
	PixelRatio: { getFontScale: () => 1 },
	Platform: { OS: "android" },
	Pressable: "Pressable",
	StyleSheet: { create: <T,>(styles: T) => styles, hairlineWidth: 0.5 },
	View: "View",
}));
vi.mock("react-native-keyboard-controller", () => ({ KeyboardController: { dismiss: fixtures.dismissKeyboard } }));
vi.mock("@expo/ui/community/menu", async () => {
	const { createElement } = await import("react");
	return { MenuView: (props: { children?: ReactNode }) => createElement("MenuView", props, props.children) };
});
vi.mock("@expo/ui/jetpack-compose", async () => {
	const { createElement } = await import("react");
	const host = (name: string) => ({ children, ...props }: { children?: ReactNode }) => createElement(name, props, children);
	return {
		Box: host("Box"),
		Button: host("Button"),
		DropdownMenu: Object.assign(host("DropdownMenu"), { Trigger: host("MenuTrigger"), Items: host("MenuItems") }),
		DropdownMenuItem: Object.assign(host("DropdownMenuItem"), { Text: host("ItemText"), LeadingIcon: host("ItemLeadingIcon"), TrailingIcon: host("ItemTrailingIcon") }),
		Host: host("ComposeHost"),
		Icon: host("Icon"),
		RNHostView: host("RNHostView"),
		Row: host("Row"),
		Text: host("ComposeText"),
	};
});
vi.mock("@expo/ui/jetpack-compose/modifiers", () => ({ fillMaxSize: () => "fillMaxSize" }));
vi.mock("../AppSymbol", () => ({ AppSymbol: "AppSymbol" }));
vi.mock("../haptics", () => ({ haptics: { tap: fixtures.tap } }));
vi.mock("../harnessLogoAssets", () => ({ logoFor: () => undefined }));
vi.mock("../toolbarIcon.android", () => ({ materialDrawable: (name: string) => `drawable:${name}` }));
vi.mock("../ThemeProvider", () => ({
	useTheme: () => ({ bgElevated: "card", textPrimary: "ink", textSecondary: "label", accent: "accent" }),
	useThemeState: () => ({ scheme: "dark" }),
}));

import { KEEP_KEYBOARD, TAP_MS } from "../composeMenu.android";
import { ChatAttachmentMenu, COMPOSER_MENU_GAP, ComposerMenuAnchor } from "./ChatAttachmentMenu";
import { ChatAttachmentMenu as IOSChatAttachmentMenu } from "./ChatAttachmentMenu.ios";

let renderer: ReactTestRenderer | undefined;
beforeEach(() => {
	vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
	fixtures.backHandlers = [];
	fixtures.dismissKeyboard.mockClear();
	const error = console.error;
	vi.spyOn(console, "error").mockImplementation((...args) => {
		if (String(args[0]).startsWith("react-test-renderer is deprecated")) return;
		error(...args);
	});
});
afterEach(() => {
	act(() => renderer?.unmount());
	renderer = undefined;
	vi.restoreAllMocks();
	vi.unstubAllGlobals();
});

type Props = Parameters<typeof ChatAttachmentMenu>[0];
function render(Menu: (props: Props) => ReactNode, props: Partial<Props> = {}) {
	const handlers = { onChoosePhoto: vi.fn(), onChooseFile: vi.fn() };
	act(() => { renderer = create(<Menu disabled={false} canAttachFile {...handlers} {...props} />); });
	return handlers;
}

describe("ChatAttachmentMenu on iOS", () => {
	const menu = () => renderer!.root.findByType("MenuView" as never);

	it("offers only native photo and supported file actions", () => {
		render(IOSChatAttachmentMenu);
		expect(menu().props.actions).toEqual([
			{ id: "photo", title: "Choose Photo", image: "photo" },
			{ id: "file", title: "Choose File", image: "doc" },
		]);
		act(() => renderer!.update(<IOSChatAttachmentMenu disabled={false} canAttachFile={false} onChoosePhoto={vi.fn()} onChooseFile={vi.fn()} />));
		expect(menu().props.actions.map((action: { id: string }) => action.id)).toEqual(["photo"]);
	});

	it("routes the selected native action to its picker", () => {
		const { onChoosePhoto, onChooseFile } = render(IOSChatAttachmentMenu);
		act(() => menu().props.onPressAction({ nativeEvent: { event: "file" } }));
		expect(onChooseFile).toHaveBeenCalledOnce();
		expect(onChoosePhoto).not.toHaveBeenCalled();
	});

	it("shows a disabled button and no menu while attachments are off", () => {
		render(IOSChatAttachmentMenu, { disabled: true });
		expect(renderer!.root.findAllByType("MenuView" as never)).toHaveLength(0);
		expect(renderer!.root.findByProps({ accessibilityLabel: "Attach" }).props.accessibilityState).toEqual({ disabled: true });
	});
});
