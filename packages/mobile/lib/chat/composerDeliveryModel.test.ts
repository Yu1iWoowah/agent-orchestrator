import { describe, expect, it } from "vitest";

import { composerDeliveryPresentation, composerDeliveryRoute, composerPrimaryAction, hardwareReturnIntent } from "./composerDeliveryModel";

describe("mobile chat delivery", () => {
	const drafted = { canSteer: true, canSteerQueued: true, hasDraft: true, hasAttachments: false };

	it("queues ordinary sends while a turn is active", () => {
		expect(composerDeliveryRoute("send", true)).toBe("queue");
		expect(composerDeliveryPresentation({ ...drafted, active: true })).toEqual({ placeholder: "Send after this…", showSteerAction: false });
	});

	it("steers only an explicit eligible text-only draft", () => {
		expect(composerDeliveryRoute("steer", true)).toBe("steer");
		expect(composerDeliveryRoute("steer", false)).toBe("queue");
		const draftOnly = { ...drafted, active: true, canSteerQueued: false };
		expect(composerDeliveryPresentation(draftOnly).showSteerAction).toBe(true);
		expect(composerDeliveryPresentation({ ...draftOnly, hasAttachments: true }).showSteerAction).toBe(false);
		expect(composerDeliveryPresentation({ ...draftOnly, canSteer: false }).showSteerAction).toBe(false);
	});





	it("maps hardware Return to the desktop composer's send and steer keys", () => {
		const none = { command: false, control: false, option: false };
		expect(hardwareReturnIntent(none)).toBe("send");
		expect(hardwareReturnIntent({ ...none, option: true })).toBe("send");
		expect(hardwareReturnIntent({ ...none, command: true })).toBe("steer");
		expect(hardwareReturnIntent({ ...none, control: true })).toBe("steer");
		// Cmd+Return on a draft that cannot steer (attachments, quotes, idle turn) still sends.
		expect(composerDeliveryRoute(hardwareReturnIntent({ ...none, command: true }), false)).toBe("queue");
	});
});
