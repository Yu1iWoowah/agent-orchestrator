import { Editor, type EditorFactory } from "@pierre/diffs/edit";
import { EditProvider } from "@pierre/diffs/react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { LoaderCircle, MessageSquarePlus, Pencil, Save, X } from "@/components/app-icons";
import { useCallback, useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { cloudWorkspaceReviewFileQueryOptions, cloudWorkspaceReviewQueryKey, cloudWorkspaceReviewRevisionQueryOptions } from "../../hooks/useCloudWorkspaceReview";
import type { WorkspaceFileDetail } from "../../hooks/useSessionWorkspaceFiles";
import type { CloudCpClient, CloudCpWorkspaceReviewFileResponse, CloudCpWorkspaceReviewScope } from "../../lib/cloud-cp";
import type { FileAnnotationModel } from "../WorkspaceDiffView";
import { cancelFileAnnotations, FileAnnotationComposer, FileAnnotationSendBar, PanelMessage, RetryButton } from "../WorkspaceDiffView";
import { ReadOnlyFileView } from "../ReadOnlyFileView";
import { MarkdownFileView } from "../markdown/MarkdownFileView";
import { MarkdownEditor } from "../MarkdownEditor";
import { Button } from "../ui/button";
import { CloudErrorDetails } from "../CloudErrorDetails";
import { describeCloudError, type CloudErrorCopy } from "../../lib/cloud-error-copy";
import { CloudDiffFile } from "./CloudDiffFile";

export type CloudFileViewMode = "diff" | "file" | "rendered";
const createEditor: EditorFactory<"feedback", undefined> = (editorType, options, key) => new Editor(editorType, options, key);

function localDetail(detail: CloudCpWorkspaceReviewFileResponse): WorkspaceFileDetail {
	return { ...detail, status: detail.status === "copied" || detail.status === "untracked" ? "added" : detail.status, imageMediaType: undefined } as WorkspaceFileDetail;
}

export function CloudFileContentPane({
	active = true, annotation, baseUrl, client, commitSha, initialEditing = false, initialLine, initialMode = "diff", initialRequestKey = 0,
	onDirtyChange, onSaveReady, orgId, path, scope = "combined", sessionId, split,
}: {
	/** False while the view is kept mounted behind another tab: its save shortcut stays off. */
	active?: boolean;
	annotation: FileAnnotationModel;
	baseUrl: string;
	client: CloudCpClient;
	commitSha?: string;
	initialEditing?: boolean;
	initialLine?: number;
	initialMode?: CloudFileViewMode;
	initialRequestKey?: number;
	onDirtyChange?: (dirty: boolean) => void;
	onSaveReady?: (save: (() => Promise<true | CloudErrorCopy>) | null) => void;
	orgId: string;
	path: string | null;
	scope?: CloudCpWorkspaceReviewScope;
	sessionId: string;
	split: boolean;
}) {
	const { t } = useTranslation();
	const queryClient = useQueryClient();
	const [mode, setMode] = useState<CloudFileViewMode>(initialMode);
	const [editing, setEditing] = useState(false);
	const [draft, setDraft] = useState("");
	// The file as it was when editing began: a refetch must not move what the draft is compared and saved against.
	const [draftBaseline, setDraftBaseline] = useState<CloudCpWorkspaceReviewFileResponse>();
	const [saving, setSaving] = useState(false);
	const [saveError, setSaveError] = useState("");
	const inFlightSaveRef = useRef<Promise<true | CloudErrorCopy> | null>(null);
	const draftInitializedRef = useRef(false);
	const query = useQuery({ ...cloudWorkspaceReviewFileQueryOptions({ client, baseUrl, orgId, sessionId, path: path ?? "", scope, commitSha }), enabled: Boolean(path) });
	const detail = query.data;
	const hasUnsavedChanges = Boolean(editing && draftBaseline && draft !== draftBaseline.content);
	useEffect(() => { setMode(initialMode); setEditing(initialEditing); setDraft(""); setDraftBaseline(undefined); setSaveError(""); draftInitializedRef.current = false; }, [commitSha, initialEditing, initialMode, initialRequestKey, path, scope]);
	useEffect(() => { if (initialEditing && detail && !draftInitializedRef.current) { setDraft(detail.content); setDraftBaseline(detail); draftInitializedRef.current = true; } }, [detail, initialEditing, initialRequestKey]);
	useEffect(() => { onDirtyChange?.(hasUnsavedChanges); }, [hasUnsavedChanges, onDirtyChange]);
	useEffect(() => () => onDirtyChange?.(false), [onDirtyChange]);
	const save = useCallback(() => {
		if (inFlightSaveRef.current) return inFlightSaveRef.current;
		if (!hasUnsavedChanges) return Promise.resolve(true as const);
		if (!path || !detail || !draftBaseline?.fileFingerprint) return Promise.resolve<CloudErrorCopy>({ summary: t("files.saveUnavailable"), retryable: false });
		const expectedFileFingerprint = draftBaseline.fileFingerprint;
		const run = (async (): Promise<true | CloudErrorCopy> => {
			setSaving(true); setSaveError("");
			try {
				const result = await client.updateWorkspaceReviewFile(orgId, sessionId, { path, content: draft, expectedFileFingerprint });
				queryClient.setQueryData(cloudWorkspaceReviewFileQueryOptions({ client, baseUrl, orgId, sessionId, path, scope, commitSha }).queryKey, { ...detail, ...result });
				await queryClient.invalidateQueries({ queryKey: cloudWorkspaceReviewQueryKey(baseUrl, orgId, sessionId) });
				setEditing(false); setDraft(""); setDraftBaseline(undefined);
				return true;
			} catch (error) {
				const reason = describeCloudError(error, t, t("files.saveError"));
				setSaveError(reason.summary);
				return reason;
			}
			finally { setSaving(false); inFlightSaveRef.current = null; }
		})();
		inFlightSaveRef.current = run;
		return run;
	}, [baseUrl, client, commitSha, detail, draft, draftBaseline, hasUnsavedChanges, orgId, path, queryClient, scope, sessionId, t]);
	useEffect(() => {
		onSaveReady?.(save);
		return () => onSaveReady?.(null);
	}, [onSaveReady, save]);
	useEffect(() => {
		if (!active || !editing) return;
		const shortcut = (event: KeyboardEvent) => { if (event.key.toLowerCase() === "s" && (event.metaKey || event.ctrlKey) && !event.altKey && !event.shiftKey) { event.preventDefault(); if (hasUnsavedChanges) void save(); } };
		window.addEventListener("keydown", shortcut, true); return () => window.removeEventListener("keydown", shortcut, true);
	}, [active, editing, hasUnsavedChanges, save]);

	if (!path) return <PanelMessage>{t("files.explorer.selectFile")}</PanelMessage>;
	if (query.isPending) return <PanelMessage>{t("files.loading")}</PanelMessage>;
	if (query.error || !detail) {
		const loadError = describeCloudError(query.error, t, t("files.error.loadFile"));
		return <PanelMessage action={<><RetryButton onClick={() => void query.refetch()} /><CloudErrorDetails detail={loadError.detail} /></>}>{loadError.summary}</PanelMessage>;
	}
	const renderedAvailable = !detail.deleted && !detail.binary && !detail.contentTruncated && /\.(md|markdown)$/i.test(path);
	const effectiveMode = detail.status === "unmodified" && mode === "diff" ? "file" : mode === "rendered" && !renderedAvailable ? "file" : mode;
	const wholeFileAnnotationTarget = annotation.targets.find((target) => target.surface !== "review" && target.path === path && target.side === "file" && target.line == null);
	const tabs = <div className="sticky top-0 z-20 flex min-h-9 items-center gap-2 border-b border-border bg-surface px-2 py-1">
		<div aria-label={t("files.fileDisplayMode")} className="flex items-center" role="tablist">
			{detail.status !== "unmodified" ? <Button aria-selected={effectiveMode === "diff"} data-active={effectiveMode === "diff"} role="tab" disabled={editing} onClick={() => setMode("diff")} size="sm" variant="ghost">{t("files.diff")}</Button> : null}
			<Button aria-selected={effectiveMode === "file"} data-active={effectiveMode === "file"} role="tab" disabled={editing} onClick={() => setMode("file")} size="sm" variant="ghost">{t("files.fileView")}</Button>
			{renderedAvailable ? <Button aria-selected={effectiveMode === "rendered"} data-active={effectiveMode === "rendered"} role="tab" disabled={editing} onClick={() => setMode("rendered")} size="sm" variant="ghost">{t("files.rendered")}</Button> : null}
		</div>
		{editing ? <div className="ml-auto flex gap-1"><Button aria-label={t("files.cancelEditing")} disabled={saving} onClick={() => { setEditing(false); setDraft(""); setDraftBaseline(undefined); setSaveError(""); }} size="sm" variant="ghost"><X />{t("files.cancelEditing")}</Button><Button aria-label={t("files.saveFile")} disabled={saving || !hasUnsavedChanges} onClick={() => void save()} size="sm" variant="primary">{saving ? <LoaderCircle className="animate-spin" /> : <Save />}{t("files.saveFile")}</Button></div> : <><Button aria-label={t("files.editFile")} className="ml-auto" disabled={!detail.editable || !detail.fileFingerprint || Boolean(commitSha)} onClick={() => { cancelFileAnnotations(annotation, (target) => target.surface !== "review" && target.path === path); setMode("file"); setDraft(detail.content); setDraftBaseline(detail); setEditing(true); }} size="icon-sm" variant="ghost"><Pencil /></Button><Button aria-label={t("files.addFeedback")} onClick={() => annotation.begin({ path: detail.path, previousPath: detail.previousPath, side: "file", scope, surface: "focused", workspaceVersion: detail.workspaceVersion, fileFingerprint: detail.fileFingerprint })} size="icon-sm" variant="ghost"><MessageSquarePlus /></Button></>}
		{wholeFileAnnotationTarget ? <div className="absolute right-2 top-full z-50 w-[min(32rem,calc(100%-1rem))]"><FileAnnotationComposer annotation={annotation} target={wholeFileAnnotationTarget} /></div> : null}
	</div>;
	return <div className="relative min-w-0">{tabs}<EditProvider createEditor={createEditor}>{effectiveMode === "diff" ? <CloudDiffFile annotation={annotation} baseUrl={baseUrl} client={client} commitSha={commitSha} file={detail} onActiveSelectionChange={() => undefined} orgId={orgId} patch={detail.diff} scope={scope} sessionId={sessionId} split={split && (detail.status === "modified" || detail.status === "renamed")} workspaceVersion={detail.workspaceVersion} fallback={<PanelMessage>{t("files.diffUnavailable")}</PanelMessage>} /> : effectiveMode === "rendered" ? <MarkdownFileView content={detail.content} filePath={path} sessionId={sessionId} truncated={detail.contentTruncated} version={query.dataUpdatedAt} /> : <div className="contents" inert={saving || undefined}><CompleteCloudFileView annotation={annotation} baseUrl={baseUrl} client={client} commitSha={commitSha} detail={editing && draftBaseline ? { ...draftBaseline, content: draft } : detail} editing={editing} onEditChange={setDraft} orgId={orgId} revealLine={initialLine ? { line: initialLine, requestKey: initialRequestKey } : undefined} scope={scope} sessionId={sessionId} /></div>}</EditProvider>{saveError ? <p className="border-t border-error/40 bg-error/10 px-3 py-2 text-xs text-error" role="alert">{saveError}</p> : null}<FileAnnotationSendBar annotation={annotation} className="sticky bottom-0 z-20" surface="focused" /></div>;
}

function CompleteCloudFileView({ annotation, baseUrl, client, commitSha, detail, editing, onEditChange, orgId, revealLine, scope, sessionId }: { annotation: FileAnnotationModel; baseUrl: string; client: CloudCpClient; commitSha?: string; detail: CloudCpWorkspaceReviewFileResponse; editing: boolean; onEditChange: (content: string) => void; orgId: string; revealLine?: { line: number; requestKey: number }; scope: CloudCpWorkspaceReviewScope; sessionId: string }) {
	const { t } = useTranslation();
	const needsRevision = detail.deleted || detail.contentTruncated;
	const side = detail.deleted ? "before" : "after";
	const revision = useQuery({ ...cloudWorkspaceReviewRevisionQueryOptions({ client, baseUrl, orgId, sessionId, query: { path: detail.path, scope, commitSha, side, workspaceVersion: detail.workspaceVersion } }), enabled: needsRevision });
	if (needsRevision && revision.isPending) return <PanelMessage>{t("files.loading")}</PanelMessage>;
	if (revision.error) return <PanelMessage>{revision.error.message}</PanelMessage>;
	const resolved = revision.data ? { ...detail, deleted: false, binary: revision.data.binary, content: revision.data.content, contentTruncated: revision.data.truncated, size: revision.data.size } : detail;
	const local = localDetail(resolved);
	if (editing && !local.deleted && !local.binary && !local.contentTruncated && /\.(md|markdown)$/i.test(local.path)) {
		return <MarkdownEditor filePath={local.path} onChange={onEditChange} value={local.content} />;
	}
	return <ReadOnlyFileView annotation={annotation} detail={local} editing={editing} onEditChange={onEditChange} revealLine={revealLine} scope={scope === "untracked" ? "combined" : scope} sessionId={sessionId} side={side} />;
}
