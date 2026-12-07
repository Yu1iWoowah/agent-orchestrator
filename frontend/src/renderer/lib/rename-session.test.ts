import { QueryClient } from "@tanstack/react-query";
import { beforeEach, describe, expect, it, vi } from "vitest";

const h = vi.hoisted(() => ({ renameSession: vi.fn() }));
vi.mock("./cloud-cp/renderer-client", () => ({
	createRendererCloudCpClient: () => ({ renameSession: h.renameSession }),
}));

import { renameCloudSession } from "./rename-session";

describe("renameCloudSession", () => {
	beforeEach(() => { h.renameSession.mockReset(); });

	it("refuses without a configured control plane", async () => {
		await expect(renameCloudSession(new QueryClient(), { id: "s-1", cloud: { orgId: "org-1" } }, "Name")).rejects.toThrow(/not configured/);
		expect(h.renameSession).not.toHaveBeenCalled();
	});
});
