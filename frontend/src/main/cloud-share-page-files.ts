/**
 * The files a shared HTML page uses: the images and other files it refers to
 * by relative path, which its share link serves beside it, each at the path
 * the browser asks for once it resolves the page's relative URL. A page is
 * served at its link's root, so "images/a.png" in the page is served at
 * /images/a.png and read from images/a.png next to the page in the session's
 * artifacts folder.
 *
 * Only files inside the page's own folder can be included: one a page
 * reaches with "..", or by an absolute path, would be asked for at another
 * path than the one it has here. Video is not included yet: the share domain
 * goes through a CDN whose terms do not allow serving video. Anything not
 * included is reported, so the person knows the shared page will miss it.
 * External URLs (http:, data: and the like) are left alone: the shared page
 * never loads them.
 */

import path from "node:path";
import { pageFileReferences, servedPath } from "../../../packages/shared/artifacts/page-files";
import { CloudShareError, resolveShareFile, type ResolvedShareFile } from "./cloud-share";

export { pageFileReferences, servedPath, type PageReference } from "../../../packages/shared/artifacts/page-files";

/** The most files a link serves beside its own (the control plane's limit). */
export const MAX_PAGE_FILES = 200;

/** Why a file the page uses is not included. */
export type PageFileSkipReason =
	/** Video is not shared yet. */
	| "video"
	/** Outside the page's folder, by "..", or an absolute path. */
	| "outside"
	/** Not a file in the session's artifacts. */
	| "missing"
	/** A path the share host keeps for itself, or that it cannot serve. */
	| "unservable"
	/** Past MAX_PAGE_FILES. */
	| "limit"
	/**
	 * An SVG <use> of another file's symbol: a shared page is sandboxed, so
	 * its origin is opaque and the browser never loads another file's symbol
	 * into it.
	 */
	| "svg_use";

export interface PageFile {
	/** Where the link serves it, relative to its root. */
	path: string;
	/**
	 * The path the page names it by in the session's artifacts, before any
	 * symlink is followed: file is what it resolves to now.
	 */
	referencedPath: string;
	file: ResolvedShareFile;
}

export interface PageFileSkip {
	/** The reference as the page writes it. */
	reference: string;
	reason: PageFileSkipReason;
	/** For a missing file, where it would be in the session's artifacts. */
	relativePath?: string;
}

const VIDEO_EXTENSIONS = new Set([".mp4", ".m4v", ".mov", ".webm", ".ogv", ".avi", ".mkv"]);

/** Whether a file is shared as a page whose files go with it. */
export function isSharePage(name: string): boolean {
	return /\.html?$/i.test(name);
}

export function isShareVideo(name: string): boolean {
	return VIDEO_EXTENSIONS.has(path.extname(name).toLowerCase());
}

/**
 * The files the page at pageRelativePath (slash-separated, in the session's
 * artifacts, as resolveShareFile names it once symlinks are followed) uses,
 * each resolved strictly inside the page's folder, symlinks followed too, and
 * what it uses that cannot be included.
 * Each served path is listed once, in the order the page first uses it.
 */
export async function collectPageFiles(
	dataDir: string,
	sessionId: string,
	pageRelativePath: string,
	html: string,
): Promise<{ files: PageFile[]; skipped: PageFileSkip[] }> {
	const folder = path.posix.dirname(pageRelativePath);
	const files: PageFile[] = [];
	const skipped: PageFileSkip[] = [];
	const seen = new Set<string>();
	for (const { url: reference, svgUse } of pageFileReferences(html)) {
		const result = servedPath(reference);
		// A fragment alone names a symbol in the page itself, which works.
		if (result === null) continue;
		const key = "path" in result ? `${svgUse ? "use" : "path"}:${result.path}` : `ref:${reference}`;
		if (seen.has(key)) continue;
		seen.add(key);
		if ("skip" in result) {
			skipped.push({ reference, reason: result.skip });
			continue;
		}
		if (svgUse) {
			skipped.push({ reference, reason: "svg_use" });
			continue;
		}
		const served = result.path;
		if (isShareVideo(served)) {
			skipped.push({ reference, reason: "video" });
			continue;
		}
		const relative = folder === "." ? served : `${folder}/${served}`;
		if (relative === pageRelativePath) continue;
		let file: ResolvedShareFile;
		try {
			file = await resolveShareFile(dataDir, sessionId, relative);
		} catch (error) {
			if (!(error instanceof CloudShareError)) throw error;
			skipped.push(error.code === "file_missing" ? { reference, reason: "missing", relativePath: relative } : { reference, reason: "outside" });
			continue;
		}
		// A symlink in the page's folder may lead out of it: only what is in it goes.
		if (folder !== "." && !file.relativePath.startsWith(`${folder}/`)) {
			skipped.push({ reference, reason: "outside" });
			continue;
		}
		if (files.length >= MAX_PAGE_FILES) {
			skipped.push({ reference, reason: "limit" });
			continue;
		}
		files.push({ path: served, referencedPath: relative, file });
	}
	return { files, skipped };
}
