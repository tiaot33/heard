import {
  AlertTriangle,
  ArrowRight,
  Check,
  ChevronDown,
  ChevronRight,
  Code2,
  ExternalLink,
  Pause,
  Play,
  Users,
} from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useShell } from "@/app/shell-context";
import { Badge, Button, Checkbox } from "@/components/ui";
import { useRouter } from "@/lib/router";
import { notify } from "@/lib/toast";
import {
  computeRenameGroups,
  formatClipRange,
  formatDraftDateTime,
  formatPrettyPayload,
  getDraftOneLineSummary,
  getDraftSessionTitle,
  getDraftSourceLabel,
  getDraftStatusLabel,
  getDraftTypeLabel,
  hasAudioPreview,
  parseDraftDiff,
} from "./draftModel";
import {
  approveDraft,
  batchReviewDrafts,
  fetchDraftAudioPreviewBlob,
  fetchDrafts,
  rejectDraft,
  type DraftRecord,
} from "./draftsApi";
import "./drafts.css";

type DraftFilterTab = "pending_review" | "reviewed";

function useIsDesktop(): boolean {
  const [isDesktop, setIsDesktop] = useState<boolean>(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") {
      return true;
    }
    return window.matchMedia("(min-width: 768px)").matches;
  });

  useEffect(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") {
      return;
    }
    const mq = window.matchMedia("(min-width: 768px)");
    const onChange = (e: MediaQueryListEvent) => setIsDesktop(e.matches);
    setIsDesktop(mq.matches);
    mq.addEventListener("change", onChange);
    return () => mq.removeEventListener("change", onChange);
  }, []);

  return isDesktop;
}

function WaveBars() {
  return (
    <span className="drafts-wave-bars" aria-hidden="true">
      <span className="drafts-wave-bar drafts-wave-bar-1" />
      <span className="drafts-wave-bar drafts-wave-bar-2" />
      <span className="drafts-wave-bar drafts-wave-bar-3" />
      <span className="drafts-wave-bar drafts-wave-bar-4" />
      <span className="drafts-wave-bar drafts-wave-bar-5" />
      <span className="drafts-wave-bar drafts-wave-bar-6" />
      <span className="drafts-wave-bar drafts-wave-bar-7" />
    </span>
  );
}

function DraftDiffBlock({ draft }: { draft: DraftRecord }) {
  const diff = parseDraftDiff(draft);

  if (diff.kind === "rename") {
    return (
      <div className="drafts-diff-box">
        <div className="drafts-diff-rename">
          <span className="drafts-diff-old-token">{diff.fromLabel}</span>
          <ArrowRight size={14} className="shrink-0 text-[var(--color-text-muted)]" aria-hidden="true" />
          <span className="drafts-diff-new-token">{diff.toName}</span>
        </div>
      </div>
    );
  }

  if (diff.kind === "session_kind") {
    return (
      <div className="drafts-diff-box">
        <div className="drafts-diff-rename">
          <span className="drafts-diff-old-token">{diff.fromLabel}</span>
          <ArrowRight size={14} className="shrink-0 text-[var(--color-text-muted)]" aria-hidden="true" />
          <span className="drafts-diff-new-token">{diff.toLabel}</span>
        </div>
      </div>
    );
  }

  if (diff.kind === "tags") {
    return (
      <div className="drafts-diff-box">
        <div className="drafts-tag-row">
          {diff.keep.map((tag) => (
            <span key={`keep-${tag}`} className="drafts-tag-keep">
              #{tag}
            </span>
          ))}
          {diff.add.map((tag) => (
            <span key={`add-${tag}`} className="drafts-tag-add">
              + #{tag}
            </span>
          ))}
          {diff.remove.map((tag) => (
            <span key={`del-${tag}`} className="drafts-tag-del">
              - #{tag}
            </span>
          ))}
        </div>
      </div>
    );
  }

  return (
    <div className="drafts-diff-box">
      <div className="drafts-diff-line-old">
        <span className="drafts-diff-mark" aria-hidden="true">
          −
        </span>
        <span>{diff.oldText}</span>
      </div>
      <div className="drafts-diff-line-new">
        <span className="drafts-diff-mark" aria-hidden="true">
          +
        </span>
        <span>{diff.newText}</span>
      </div>
      {diff.keyConclusions !== undefined ? (
        diff.keyConclusions.length > 0 ? (
          <div className="mt-2 border-t border-[var(--color-separator)] pt-2 text-xs text-[var(--color-text-secondary)]">
            <div className="mb-1 font-medium text-[var(--color-text-muted)]">同步更新核心结论</div>
            <ul className="m-0 list-disc pl-4 space-y-0.5">
              {diff.keyConclusions.map((item, idx) => (
                <li key={idx}>{item}</li>
              ))}
            </ul>
          </div>
        ) : (
          <div className="drafts-conflict-banner" role="status">
            <AlertTriangle size={14} className="mt-0.5 shrink-0" aria-hidden="true" />
            <span>同步清空核心结论：批准后将清空该会话原有的全部核心结论。</span>
          </div>
        )
      ) : null}
    </div>
  );
}

/**
 * Issue #132 — Drafts Review Workbench (Option B: Master-Detail Split on Desktop,
 * Compact Card Stream + Floating Batch Dock on 390px Mobile).
 */
export function DraftsPage() {
  const { state, navigate, setQueryParams } = useRouter();
  const { refreshPendingDraftsCount } = useShell();
  const isDesktop = useIsDesktop();
  const focusSessionId = (state.query.session_id ?? "").trim();
  const focusDraftId = (state.query.draft_id ?? "").trim();
  const appliedFocusKeyRef = useRef("");

  const [pendingDrafts, setPendingDrafts] = useState<DraftRecord[]>([]);
  const [pendingTotal, setPendingTotal] = useState(0);
  const [reviewedDrafts, setReviewedDrafts] = useState<DraftRecord[]>([]);
  const [reviewedTotal, setReviewedTotal] = useState(0);
  const [loading, setLoading] = useState(true);
  const [errorMsg, setErrorMsg] = useState("");
  const [statusTab, setStatusTab] = useState<DraftFilterTab>("pending_review");
  const [activeDraftId, setActiveDraftId] = useState<string>("");
  const [selectedIds, setSelectedIds] = useState<Set<string>>(() => new Set());
  const [expandedTechIds, setExpandedTechIds] = useState<Set<string>>(() => new Set());
  const [busyIds, setBusyIds] = useState<Set<string>>(() => new Set());
  const [batchBusy, setBatchBusy] = useState(false);

  // Monotonic generation counter to ignore stale refresh responses during rapid consecutive reviews.
  const loadReqSeqRef = useRef(0);

  // Audio preview state (shared single audio element to guarantee one clip plays at a time).
  const [playingDraftId, setPlayingDraftId] = useState<string | null>(null);
  const [loadingAudioId, setLoadingAudioId] = useState<string | null>(null);
  const audioRef = useRef<HTMLAudioElement | null>(null);
  const activeBlobUrlRef = useRef<string | null>(null);
  const audioReqSeqRef = useRef(0);

  const stopAudioPlayback = useCallback(() => {
    audioReqSeqRef.current += 1;
    if (audioRef.current) {
      try {
        audioRef.current.pause();
        audioRef.current.removeAttribute("src");
        audioRef.current.load();
      } catch {
        // Ignore cleanup errors in jsdom.
      }
    }
    if (activeBlobUrlRef.current) {
      try {
        URL.revokeObjectURL(activeBlobUrlRef.current);
      } catch {
        // Ignore revoke errors.
      }
      activeBlobUrlRef.current = null;
    }
    setPlayingDraftId(null);
    setLoadingAudioId(null);
  }, []);

  useEffect(() => {
    return () => {
      stopAudioPlayback();
    };
  }, [stopAudioPlayback]);

  // Fetch pending_review and reviewed drafts independently by status so older pending items
  // are never shadowed by >100 reviewed records (server caps each query at 100).
  const loadAllDrafts = useCallback(async () => {
    const seq = ++loadReqSeqRef.current;
    setErrorMsg("");
    try {
      const [pendingRes, approvedRes, rejectedRes] = await Promise.all([
        fetchDrafts({ status: "pending_review", limit: 100 }),
        fetchDrafts({ status: "approved", limit: 100 }),
        fetchDrafts({ status: "rejected", limit: 100 }),
      ]);
      if (seq !== loadReqSeqRef.current) return;

      let pendingItems = Array.isArray(pendingRes.drafts)
        ? pendingRes.drafts.filter((d) => d.status === "pending_review")
        : [];
      const approvedItems = Array.isArray(approvedRes.drafts)
        ? approvedRes.drafts.filter((d) => d.status === "approved")
        : [];
      const rejectedItems = Array.isArray(rejectedRes.drafts)
        ? rejectedRes.drafts.filter((d) => d.status === "rejected")
        : [];

      // If deep-linked from a specific session and its pending drafts fell outside the top-100 page,
      // fetch that session's pending drafts directly so focusing always lands on the right item.
      if (
        focusSessionId &&
        !pendingItems.some((d) => d.session_id === focusSessionId)
      ) {
        try {
          const targeted = await fetchDrafts({
            status: "pending_review",
            session_id: focusSessionId,
            limit: 50,
          });
          if (seq !== loadReqSeqRef.current) return;
          const extra = Array.isArray(targeted.drafts)
            ? targeted.drafts.filter((d) => d.status === "pending_review")
            : [];
          if (extra.length > 0) {
            const seen = new Set(pendingItems.map((d) => d.draft_id));
            pendingItems = [...extra.filter((d) => !seen.has(d.draft_id)), ...pendingItems];
          }
        } catch {
          // Best-effort targeted hydration; keep base queue intact.
        }
      }

      const reviewedMerged = [...approvedItems, ...rejectedItems].sort((a, b) =>
        (b.created_at || "").localeCompare(a.created_at || "") ||
        b.draft_id.localeCompare(a.draft_id),
      );

      setPendingDrafts(pendingItems);
      setPendingTotal(
        typeof pendingRes.total === "number"
          ? Math.max(pendingRes.total, pendingItems.length)
          : pendingItems.length,
      );
      setReviewedDrafts(reviewedMerged);
      setReviewedTotal(
        (typeof approvedRes.total === "number" ? approvedRes.total : approvedItems.length) +
          (typeof rejectedRes.total === "number" ? rejectedRes.total : rejectedItems.length),
      );
    } catch (err) {
      if (seq !== loadReqSeqRef.current) return;
      const msg = err instanceof Error ? err.message : "加载草稿列表失败";
      setErrorMsg(msg);
      notify.error(msg);
    } finally {
      if (seq === loadReqSeqRef.current) {
        setLoading(false);
      }
    }
  }, [focusSessionId]);

  useEffect(() => {
    void loadAllDrafts();
  }, [loadAllDrafts]);

  // Auto-focus matching draft when deep-linked via #/drafts?session_id=... or ?draft_id=...
  useEffect(() => {
    const focusKey = `${focusSessionId}|${focusDraftId}`;
    if (!focusSessionId && !focusDraftId) {
      appliedFocusKeyRef.current = "";
      return;
    }
    if (loading) return;
    if (appliedFocusKeyRef.current === focusKey) return;

    const matchPending =
      (focusDraftId ? pendingDrafts.find((d) => d.draft_id === focusDraftId) : undefined) ??
      (focusSessionId ? pendingDrafts.find((d) => d.session_id === focusSessionId) : undefined);

    if (matchPending) {
      appliedFocusKeyRef.current = focusKey;
      setStatusTab("pending_review");
      setActiveDraftId(matchPending.draft_id);
      return;
    }

    const matchReviewed =
      (focusDraftId ? reviewedDrafts.find((d) => d.draft_id === focusDraftId) : undefined) ??
      (focusSessionId ? reviewedDrafts.find((d) => d.session_id === focusSessionId) : undefined);

    if (matchReviewed) {
      appliedFocusKeyRef.current = focusKey;
      setStatusTab("reviewed");
      setActiveDraftId(matchReviewed.draft_id);
      return;
    }

    appliedFocusKeyRef.current = focusKey;
  }, [focusDraftId, focusSessionId, loading, pendingDrafts, reviewedDrafts]);

  const focusedSessionDraftCount = useMemo(() => {
    if (!focusSessionId) return 0;
    return (statusTab === "pending_review" ? pendingDrafts : reviewedDrafts).filter(
      (d) => d.session_id === focusSessionId,
    ).length;
  }, [focusSessionId, pendingDrafts, reviewedDrafts, statusTab]);

  const clearSessionFocus = useCallback(() => {
    void setQueryParams({ session_id: undefined, draft_id: undefined }, { replace: true });
  }, [setQueryParams]);

  const visibleList = statusTab === "pending_review" ? pendingDrafts : reviewedDrafts;

  // Keep activeDraftId pointing at a valid visible draft, prioritizing deep-linked session/draft.
  const activeDraft = useMemo(() => {
    const found = visibleList.find((d) => d.draft_id === activeDraftId);
    if (found) return found;
    if (focusDraftId) {
      const byDraft = visibleList.find((d) => d.draft_id === focusDraftId);
      if (byDraft) return byDraft;
    }
    if (focusSessionId) {
      const bySession = visibleList.find((d) => d.session_id === focusSessionId);
      if (bySession) return bySession;
    }
    return visibleList[0] ?? null;
  }, [visibleList, activeDraftId, focusDraftId, focusSessionId]);

  const prevInspectorDraftIdRef = useRef<string>("");
  useEffect(() => {
    const currentId = activeDraft?.draft_id ?? "";
    if (prevInspectorDraftIdRef.current && prevInspectorDraftIdRef.current !== currentId) {
      stopAudioPlayback();
    }
    prevInspectorDraftIdRef.current = currentId;
    if (activeDraft && activeDraft.draft_id !== activeDraftId) {
      setActiveDraftId(activeDraft.draft_id);
    }
  }, [activeDraft, activeDraftId, stopAudioPlayback]);

  const renameGroups = useMemo(() => computeRenameGroups(pendingDrafts), [pendingDrafts]);

  const toggleSelected = useCallback((draftId: string, next?: boolean) => {
    setSelectedIds((prev) => {
      const copy = new Set(prev);
      const shouldSelect = next ?? !copy.has(draftId);
      if (shouldSelect) copy.add(draftId);
      else copy.delete(draftId);
      return copy;
    });
  }, []);

  const selectGroup = useCallback((ids: string[]) => {
    setSelectedIds(new Set(ids));
  }, []);

  const selectAllPending = useCallback(() => {
    setSelectedIds(new Set(pendingDrafts.map((d) => d.draft_id)));
  }, [pendingDrafts]);

  const clearSelection = useCallback(() => {
    setSelectedIds(new Set());
  }, []);

  const toggleTechDetails = useCallback((draftId: string) => {
    setExpandedTechIds((prev) => {
      const copy = new Set(prev);
      if (copy.has(draftId)) copy.delete(draftId);
      else copy.add(draftId);
      return copy;
    });
  }, []);

  const handleToggleAudio = useCallback(
    async (draft: DraftRecord) => {
      if (playingDraftId === draft.draft_id) {
        stopAudioPlayback();
        return;
      }

      stopAudioPlayback();
      const seq = ++audioReqSeqRef.current;
      setLoadingAudioId(draft.draft_id);

      try {
        const blob = await fetchDraftAudioPreviewBlob(draft);
        if (seq !== audioReqSeqRef.current) return;

        if (typeof URL === "undefined" || typeof URL.createObjectURL !== "function") {
          setLoadingAudioId(null);
          notify.warning("当前浏览器环境不支持内联音频试听。");
          return;
        }

        const blobUrl = URL.createObjectURL(blob);
        activeBlobUrlRef.current = blobUrl;

        if (!audioRef.current) {
          audioRef.current = new Audio();
        }
        const audio = audioRef.current;
        audio.onended = () => {
          if (seq === audioReqSeqRef.current) {
            setPlayingDraftId(null);
          }
        };
        audio.onerror = () => {
          if (seq === audioReqSeqRef.current) {
            setPlayingDraftId(null);
            notify.error("试听音频解码失败，请前往会话详情播放完整录音。");
          }
        };
        audio.src = blobUrl;
        setLoadingAudioId(null);
        setPlayingDraftId(draft.draft_id);
        const playPromise = audio.play();
        if (playPromise && typeof playPromise.catch === "function") {
          playPromise.catch(() => {
            // Autoplay or jsdom play rejection shouldn't crash UI.
          });
        }
      } catch (err) {
        if (seq !== audioReqSeqRef.current) return;
        setLoadingAudioId(null);
        notify.error(err instanceof Error ? err.message : "加载原声片段失败");
      }
    },
    [playingDraftId, stopAudioPlayback],
  );

  const handleSingleReview = useCallback(
    async (draft: DraftRecord, action: "approve" | "reject", advanceNext: boolean) => {
      if (busyIds.has(draft.draft_id)) return;
      // Always cancel any in-flight or playing audio preview before advancing/mutating.
      stopAudioPlayback();
      // Invalidate any earlier refresh in flight so stale snapshots cannot resurrect reviewed drafts.
      loadReqSeqRef.current += 1;
      setBusyIds((prev) => new Set(prev).add(draft.draft_id));

      // Compute next pending draft before mutation for seamless "批准并下一条" flow.
      const currentIdx = pendingDrafts.findIndex((d) => d.draft_id === draft.draft_id);
      const nextCandidate =
        pendingDrafts[currentIdx + 1] ?? pendingDrafts[currentIdx - 1] ?? null;

      try {
        const updated =
          action === "approve"
            ? await approveDraft(draft.draft_id)
            : await rejectDraft(draft.draft_id);

        setPendingDrafts((prev) => prev.filter((d) => d.draft_id !== draft.draft_id));
        setPendingTotal((prev) => Math.max(0, prev - 1));
        setReviewedDrafts((prev) => [
          {
            ...draft,
            ...updated,
            status: action === "approve" ? "approved" : "rejected",
          },
          ...prev.filter((d) => d.draft_id !== draft.draft_id),
        ]);
        setReviewedTotal((prev) => prev + 1);

        setSelectedIds((prev) => {
          const copy = new Set(prev);
          copy.delete(draft.draft_id);
          return copy;
        });

        const retro = Number(updated?.retroactive_drafts_created) || 0;
        if (action === "approve") {
          const suffix = retro > 0 ? `，已新增 ${retro} 条历史追认草稿` : "";
          notify.success(
            advanceNext && nextCandidate
              ? `已批准并切至下一条待审草稿${suffix}`
              : `已批准草稿${suffix}`,
          );
        } else {
          notify.info("已拒绝该草稿");
        }

        if (advanceNext && nextCandidate) {
          setActiveDraftId(nextCandidate.draft_id);
        }

        await Promise.all([loadAllDrafts(), refreshPendingDraftsCount()]);
      } catch (err) {
        notify.error(err instanceof Error ? err.message : "审阅操作失败");
      } finally {
        setBusyIds((prev) => {
          const copy = new Set(prev);
          copy.delete(draft.draft_id);
          return copy;
        });
      }
    },
    [busyIds, loadAllDrafts, pendingDrafts, refreshPendingDraftsCount, stopAudioPlayback],
  );

  const handleBatchReview = useCallback(
    async (action: "approve" | "reject") => {
      const targetIds = pendingDrafts
        .filter((d) => selectedIds.has(d.draft_id))
        .map((d) => d.draft_id);
      if (targetIds.length === 0 || batchBusy) return;

      stopAudioPlayback();
      loadReqSeqRef.current += 1;
      setBatchBusy(true);
      try {
        const res = await batchReviewDrafts(targetIds, action);
        setSelectedIds(new Set());
        const verb = action === "approve" ? "批准" : "拒绝";
        const retroPart =
          res.retroactive_drafts_created > 0
            ? `，新增 ${res.retroactive_drafts_created} 条历史追认草稿`
            : "";
        const failPart = res.failed > 0 ? `（${res.failed} 条失败）` : "";
        if (res.failed > 0) {
          notify.warning(`已批量${verb} ${res.processed} 条草稿${failPart}${retroPart}`);
        } else {
          notify.success(`已批量${verb} ${res.processed} 条草稿${retroPart}`);
        }
        await Promise.all([loadAllDrafts(), refreshPendingDraftsCount()]);
      } catch (err) {
        notify.error(err instanceof Error ? err.message : "批量审阅失败");
      } finally {
        setBatchBusy(false);
      }
    },
    [batchBusy, loadAllDrafts, pendingDrafts, refreshPendingDraftsCount, selectedIds, stopAudioPlayback],
  );

  const selectedPendingCount = useMemo(
    () => pendingDrafts.filter((d) => selectedIds.has(d.draft_id)).length,
    [pendingDrafts, selectedIds],
  );

  const activeIsPending = activeDraft?.status === "pending_review";
  const activeIsBusy = activeDraft ? busyIds.has(activeDraft.draft_id) : false;
  const activeTechOpen = activeDraft ? expandedTechIds.has(activeDraft.draft_id) : false;
  const activeIsPlaying = activeDraft ? playingDraftId === activeDraft.draft_id : false;
  const activeAudioLoading = activeDraft ? loadingAudioId === activeDraft.draft_id : false;

  return (
    <div className="drafts-split-root" data-testid="drafts-workbench">
      {isDesktop ? (
        <>
          {/* ==================================================================== */}
          {/* Desktop Option B: Left 392px Master Queue                            */}
          {/* ==================================================================== */}
          <section className="drafts-master-pane" aria-label="待审草稿队列">
        <div className="drafts-master-head">
          <div className="drafts-master-title-row">
            <h1 className="drafts-master-title">审阅队列</h1>
            <div className="drafts-filter-strip" role="tablist" aria-label="草稿状态筛选">
              <button
                type="button"
                role="tab"
                aria-selected={statusTab === "pending_review"}
                data-active={statusTab === "pending_review" ? "true" : "false"}
                onClick={() => {
                  stopAudioPlayback();
                  setStatusTab("pending_review");
                }}
                className="drafts-filter-pill tabular-nums"
              >
                待审 {pendingTotal}
              </button>
              <button
                type="button"
                role="tab"
                aria-selected={statusTab === "reviewed"}
                data-active={statusTab === "reviewed" ? "true" : "false"}
                onClick={() => {
                  stopAudioPlayback();
                  setStatusTab("reviewed");
                }}
                className="drafts-filter-pill tabular-nums"
              >
                已处理 {reviewedTotal}
              </button>
            </div>
          </div>

          {focusSessionId ? (
            <div
              className="mt-2 flex items-center justify-between gap-2 rounded-[var(--radius-sm)] border border-[var(--color-border)] bg-[var(--color-surface-wash)] px-2.5 py-1.5 text-xs text-[var(--color-text-secondary)]"
              data-testid="drafts-session-focus-banner"
            >
              <span className="truncate">
                {loading
                  ? "正在定位关联会话草稿…"
                  : focusedSessionDraftCount > 0
                    ? `已定位关联会话草稿（${focusedSessionDraftCount} 条）`
                    : "当前会话暂无更多待审草稿"}
              </span>
              <button
                type="button"
                onClick={clearSessionFocus}
                className="shrink-0 border-0 bg-transparent p-0 text-xs font-medium text-[var(--color-text)] underline underline-offset-2 cursor-pointer"
              >
                清除定位
              </button>
            </div>
          ) : null}

          {statusTab === "pending_review" && pendingDrafts.length > 0 ? (
            <div className="drafts-quick-row">
              {renameGroups.map((group) => (
                <button
                  key={group.name}
                  type="button"
                  onClick={() => selectGroup(group.draftIds)}
                  className="drafts-quick-pill tabular-nums"
                >
                  <Users size={12} aria-hidden="true" />
                  <span>
                    选「{group.name}」({group.draftIds.length})
                  </span>
                </button>
              ))}
              <button
                type="button"
                onClick={selectAllPending}
                className="drafts-quick-pill"
              >
                全选待审
              </button>
            </div>
          ) : null}
        </div>

        {/* Sticky Batch Action Strip */}
        {statusTab === "pending_review" && selectedPendingCount > 0 ? (
          <div className="drafts-sticky-batch" role="region" aria-label="批量草稿操作">
            <span className="tabular-nums font-medium">已选 {selectedPendingCount} 条</span>
            <div className="drafts-batch-actions">
              <button
                type="button"
                disabled={batchBusy}
                onClick={() => void handleBatchReview("approve")}
                className="drafts-batch-btn drafts-batch-approve"
              >
                批量批准
              </button>
              <button
                type="button"
                disabled={batchBusy}
                onClick={() => void handleBatchReview("reject")}
                className="drafts-batch-btn drafts-batch-reject"
              >
                批量拒绝
              </button>
              <button
                type="button"
                disabled={batchBusy}
                onClick={clearSelection}
                className="drafts-batch-btn drafts-batch-clear"
              >
                取消
              </button>
            </div>
          </div>
        ) : null}

        <div className="drafts-master-list heard-scroll">
          {loading ? (
            <div className="drafts-empty-box m-3">正在加载草稿队列…</div>
          ) : errorMsg ? (
            <div className="drafts-empty-box m-3">{errorMsg}</div>
          ) : visibleList.length === 0 ? (
            <div className="drafts-empty-box m-3">
              {statusTab === "pending_review"
                ? "队列已清空，暂无待审草稿。"
                : "暂无已处理的草稿记录。"}
            </div>
          ) : (
            visibleList.map((d) => {
              const isActive = activeDraft?.draft_id === d.draft_id;
              const isChecked = selectedIds.has(d.draft_id);
              const summaryLine = getDraftOneLineSummary(d);
              const sessionTitle = getDraftSessionTitle(d);
              return (
                <div
                  key={d.draft_id}
                  role="button"
                  tabIndex={0}
                  data-active={isActive ? "true" : "false"}
                  data-focused={
                    focusSessionId && d.session_id === focusSessionId ? "true" : "false"
                  }
                  onClick={() => setActiveDraftId(d.draft_id)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter" || e.key === " ") {
                      e.preventDefault();
                      setActiveDraftId(d.draft_id);
                    }
                  }}
                  className="drafts-queue-row"
                >
                  {d.status === "pending_review" ? (
                    <div
                      onClick={(e) => e.stopPropagation()}
                      onKeyDown={(e) => e.stopPropagation()}
                    >
                      <Checkbox
                        checked={isChecked}
                        onCheckedChange={(checked) => toggleSelected(d.draft_id, checked)}
                        aria-label={`勾选草稿 ${summaryLine}`}
                      />
                    </div>
                  ) : null}
                  <div className="drafts-queue-body">
                    <div className="drafts-queue-top">
                      <span className="drafts-queue-type">{getDraftTypeLabel(d.edit_type)}</span>
                      <span className="drafts-queue-time tabular-nums">
                        {d.voiceprint?.conflict ? (
                          <span className="drafts-conflict-flag">冲突</span>
                        ) : null}
                        {formatDraftDateTime(d.created_at)}
                      </span>
                    </div>
                    <div className="drafts-queue-summary">{summaryLine}</div>
                    <div className="drafts-queue-meta">{sessionTitle}</div>
                  </div>
                </div>
              );
            })
          )}
          {statusTab === "pending_review" && pendingTotal > pendingDrafts.length ? (
            <div className="px-2 py-2.5 text-center text-xs text-[var(--color-text-muted)] tabular-nums">
              当前展示最新 {pendingDrafts.length} 条，共 {pendingTotal} 条待审；审阅后自动补齐下一批。
            </div>
          ) : null}
        </div>
      </section>

      {/* ==================================================================== */}
      {/* Desktop Option B: Right Persistent Inspector                         */}
      {/* ==================================================================== */}
      <section className="drafts-detail-pane" aria-label="草稿检视台">
        {activeDraft ? (
          <>
            <div className="drafts-detail-scroll heard-scroll">
              <div className="drafts-detail-inner">
                <div className="drafts-inspector-head">
                  <div className="min-w-0">
                    <div className="drafts-inspector-badges">
                      <span className="drafts-ink-badge">
                        {getDraftTypeLabel(activeDraft.edit_type)}
                      </span>
                      <Badge tone="neutral">{getDraftSourceLabel(activeDraft.source)}</Badge>
                      {!activeIsPending ? (
                        <Badge tone={activeDraft.status === "approved" ? "ok" : "danger"}>
                          {getDraftStatusLabel(activeDraft.status)}
                        </Badge>
                      ) : null}
                      <span className="tabular-nums text-xs text-[var(--color-text-muted)]">
                        {formatDraftDateTime(activeDraft.created_at)}
                      </span>
                    </div>
                    <h2 className="drafts-inspector-title">
                      {getDraftSessionTitle(activeDraft)}
                    </h2>
                  </div>

                  <Button
                    variant="secondary"
                    size="xs"
                    onClick={() =>
                      void navigate({ route: "sessions", sessionId: activeDraft.session_id })
                    }
                  >
                    <span>打开会话</span>
                    <ExternalLink size={12} aria-hidden="true" />
                  </Button>
                </div>

                {/* Structured Human-Readable Diff */}
                <div className="drafts-section">
                  <div className="drafts-section-label">变更对照</div>
                  <DraftDiffBlock draft={activeDraft} />
                </div>

                {/* Voiceprint Evidence & Audio Preview */}
                {hasAudioPreview(activeDraft) ? (
                  <div className="drafts-section">
                    <div className="drafts-section-label">声纹证据与原声试听</div>
                    <div className="drafts-vp-panel">
                      <div className="drafts-vp-top">
                        <button
                          type="button"
                          data-playing={activeIsPlaying ? "true" : "false"}
                          disabled={activeAudioLoading}
                          onClick={() => void handleToggleAudio(activeDraft)}
                          className="drafts-audio-pill"
                        >
                          <span className="drafts-audio-dot" aria-hidden="true">
                            {activeIsPlaying ? <Pause size={10} /> : <Play size={10} />}
                          </span>
                          <WaveBars />
                          <span className="tabular-nums">
                            {activeAudioLoading
                              ? "加载音频…"
                              : activeIsPlaying
                                ? `正在试听 · ${formatClipRange(activeDraft.voiceprint?.sample_start_ms, activeDraft.voiceprint?.sample_end_ms)}`
                                : `试听原声片段 · ${formatClipRange(activeDraft.voiceprint?.sample_start_ms, activeDraft.voiceprint?.sample_end_ms)}`}
                          </span>
                        </button>

                        {activeDraft.voiceprint &&
                        ((activeDraft.voiceprint.speech_ms ?? 0) > 0 ||
                          (activeDraft.voiceprint.confidence ?? 0) > 0) ? (
                          <span className="tabular-nums text-[12.5px] text-[var(--color-text-secondary)]">
                            {(activeDraft.voiceprint.speech_ms ?? 0) > 0
                              ? `有效语音 ${(Number(activeDraft.voiceprint.speech_ms) / 1000).toFixed(1)}s`
                              : ""}
                            {(activeDraft.voiceprint.speech_ms ?? 0) > 0 &&
                            (activeDraft.voiceprint.confidence ?? 0) > 0
                              ? " · "
                              : ""}
                            {(activeDraft.voiceprint.confidence ?? 0) > 0 ? (
                              <>
                                最高相似度{" "}
                                <strong className="text-[var(--color-text)]">
                                  {Number(activeDraft.voiceprint.confidence).toFixed(2)}
                                </strong>
                              </>
                            ) : null}
                          </span>
                        ) : null}
                      </div>

                      {activeDraft.voiceprint?.conflict ? (
                        <div className="drafts-conflict-banner" role="status">
                          <AlertTriangle size={15} className="mt-0.5 shrink-0" aria-hidden="true" />
                          <span>
                            {activeDraft.voiceprint.conflict_reason ||
                              "声纹匹配与上下文称呼存在分歧，建议试听原声后确认。"}
                          </span>
                        </div>
                      ) : null}

                      {activeDraft.voiceprint?.candidates &&
                      activeDraft.voiceprint.candidates.length > 0 ? (
                        <div className="drafts-cand-bars" aria-label="候选声纹相似度">
                          {activeDraft.voiceprint.candidates.map((cand, idx) => {
                            const pct = Math.max(
                              0,
                              Math.min(100, Math.round((Number(cand.score) || 0) * 100)),
                            );
                            return (
                              <div
                                key={`${cand.speaker_id ?? cand.display_name}-${idx}`}
                                className="drafts-cand-row"
                              >
                                <span className="truncate font-medium text-[var(--color-text)]">
                                  {cand.display_name}
                                </span>
                                <progress
                                  className="drafts-cand-progress"
                                  max={100}
                                  value={pct}
                                  aria-label={`${cand.display_name} 相似度 ${Number(cand.score).toFixed(2)}`}
                                />
                                <span className="tabular-nums text-right text-[var(--color-text-secondary)]">
                                  {Number(cand.score).toFixed(2)}
                                </span>
                              </div>
                            );
                          })}
                        </div>
                      ) : null}
                    </div>
                  </div>
                ) : null}

                {/* Reason */}
                <div className="drafts-section">
                  <div className="drafts-section-label">修改理由</div>
                  <p className="m-0 text-[13.5px] leading-[1.6] text-[var(--color-text-secondary)]">
                    {activeDraft.reason || "系统自动生成的编辑建议。"}
                  </p>
                </div>

                {/* Collapsible Tech Details (collapsed by default) */}
                <div className="drafts-section">
                  <button
                    type="button"
                    aria-expanded={activeTechOpen}
                    onClick={() => toggleTechDetails(activeDraft.draft_id)}
                    className="drafts-tech-toggle"
                  >
                    {activeTechOpen ? (
                      <ChevronDown size={13} aria-hidden="true" />
                    ) : (
                      <ChevronRight size={13} aria-hidden="true" />
                    )}
                    <Code2 size={13} aria-hidden="true" />
                    <span>技术详情（草稿编号与原始 Payload）</span>
                  </button>
                  {activeTechOpen ? (
                    <div className="drafts-tech-panel" data-testid="draft-tech-panel">
                      <div className="drafts-tech-kv font-mono-code">
                        <span>草稿编号：{activeDraft.draft_id}</span>
                        <span>会话编号：{activeDraft.session_id}</span>
                      </div>
                      <pre className="drafts-tech-pre">
                        {formatPrettyPayload(activeDraft.payload_json)}
                      </pre>
                    </div>
                  ) : null}
                </div>
              </div>
            </div>

            {/* Persistent Review Action Footer */}
            {activeIsPending ? (
              <div className="drafts-inspector-footer">
                <span className="text-[12.5px] text-[var(--color-text-muted)]">
                  审阅不会篡改原始逐字稿，可按需批量处理或逐条确认
                </span>
                <div className="flex items-center gap-2">
                  <Button
                    variant="secondary"
                    size="md"
                    disabled={activeIsBusy || batchBusy}
                    onClick={() => void handleSingleReview(activeDraft, "reject", true)}
                  >
                    拒绝
                  </Button>
                  <Button
                    variant="secondary"
                    size="md"
                    disabled={activeIsBusy || batchBusy}
                    onClick={() => void handleSingleReview(activeDraft, "approve", false)}
                  >
                    批准
                  </Button>
                  <Button
                    variant="primary"
                    size="md"
                    disabled={activeIsBusy || batchBusy}
                    onClick={() => void handleSingleReview(activeDraft, "approve", true)}
                  >
                    <Check size={14} aria-hidden="true" />
                    <span>批准并下一条</span>
                  </Button>
                </div>
              </div>
            ) : null}
          </>
        ) : (
          <div className="drafts-detail-scroll">
            <div className="drafts-empty-box mt-12">
              {loading
                ? "正在加载草稿详情…"
                : statusTab === "pending_review"
                  ? "全部待审草稿已处理完毕。"
                  : "暂无可查看的已处理草稿。"}
            </div>
          </div>
        )}
      </section>
        </>
      ) : (
      /* ==================================================================== */
      /* Mobile (< 768px): Compact Diff Card Stream + Floating Batch Dock     */
      /* ==================================================================== */
      <div className="drafts-mobile-view" aria-label="移动端草稿审阅列表">
        <div className="drafts-mob-header">
          <div className="drafts-filter-strip">
            <button
              type="button"
              data-active={statusTab === "pending_review" ? "true" : "false"}
              onClick={() => {
                stopAudioPlayback();
                setStatusTab("pending_review");
              }}
              className="drafts-filter-pill tabular-nums"
            >
              待审 · {pendingTotal}
            </button>
            <button
              type="button"
              data-active={statusTab === "reviewed" ? "true" : "false"}
              onClick={() => {
                stopAudioPlayback();
                setStatusTab("reviewed");
              }}
              className="drafts-filter-pill tabular-nums"
            >
              已处理 · {reviewedTotal}
            </button>
          </div>

          {statusTab === "pending_review" && renameGroups.length > 0 ? (
            <button
              type="button"
              onClick={() => selectGroup(renameGroups[0].draftIds)}
              className="drafts-quick-pill tabular-nums"
            >
              选「{renameGroups[0].name}」({renameGroups[0].draftIds.length})
            </button>
          ) : null}
        </div>

        {focusSessionId ? (
          <div
            className="mb-2.5 flex items-center justify-between gap-2 rounded-[var(--radius-sm)] border border-[var(--color-border)] bg-[var(--color-surface-wash)] px-3 py-2 text-xs text-[var(--color-text-secondary)]"
            data-testid="drafts-session-focus-banner"
          >
            <span className="truncate">
              {loading
                ? "正在定位关联会话草稿…"
                : focusedSessionDraftCount > 0
                  ? `已定位关联会话草稿（${focusedSessionDraftCount} 条）`
                  : "当前会话暂无更多待审草稿"}
            </span>
            <button
              type="button"
              onClick={clearSessionFocus}
              className="shrink-0 border-0 bg-transparent p-0 text-xs font-medium text-[var(--color-text)] underline underline-offset-2 cursor-pointer"
            >
              查看全部
            </button>
          </div>
        ) : null}

        {loading ? (
          <div className="drafts-empty-box">正在加载草稿…</div>
        ) : visibleList.length === 0 ? (
          <div className="drafts-empty-box">
            {statusTab === "pending_review" ? "暂无待审草稿。" : "暂无已处理草稿。"}
          </div>
        ) : (
          visibleList.map((d) => {
            const checked = selectedIds.has(d.draft_id);
            const isPending = d.status === "pending_review";
            const isPlaying = playingDraftId === d.draft_id;
            const isAudioLoading = loadingAudioId === d.draft_id;
            const techOpen = expandedTechIds.has(d.draft_id);
            const isBusy = busyIds.has(d.draft_id);

            return (
              <article
                key={`mob-${d.draft_id}`}
                data-selected={checked ? "true" : "false"}
                data-focused={
                  focusSessionId && d.session_id === focusSessionId ? "true" : "false"
                }
                className="drafts-mob-card"
              >
                <div className="drafts-mob-card-head">
                  <div className="flex min-w-0 items-center gap-2">
                    {isPending ? (
                      <Checkbox
                        checked={checked}
                        onCheckedChange={(val) => toggleSelected(d.draft_id, val)}
                        aria-label={`选择草稿 ${getDraftOneLineSummary(d)}`}
                      />
                    ) : null}
                    <Badge tone="neutral">{getDraftTypeLabel(d.edit_type)}</Badge>
                    <span className="truncate text-xs text-[var(--color-text-muted)]">
                      {getDraftSourceLabel(d.source)}
                    </span>
                  </div>
                  <span className="tabular-nums shrink-0 text-[11.5px] text-[var(--color-text-muted)]">
                    {formatDraftDateTime(d.created_at)}
                  </span>
                </div>

                <button
                  type="button"
                  onClick={() => void navigate({ route: "sessions", sessionId: d.session_id })}
                  className="drafts-mob-session-btn"
                >
                  <span className="truncate">{getDraftSessionTitle(d)}</span>
                  <ExternalLink size={11} className="shrink-0" aria-hidden="true" />
                </button>

                <DraftDiffBlock draft={d} />

                {hasAudioPreview(d) ? (
                  <div className="mt-2">
                    <button
                      type="button"
                      data-playing={isPlaying ? "true" : "false"}
                      disabled={isAudioLoading}
                      onClick={() => void handleToggleAudio(d)}
                      className="drafts-audio-pill h-9"
                    >
                      <span className="drafts-audio-dot" aria-hidden="true">
                        {isPlaying ? <Pause size={10} /> : <Play size={10} />}
                      </span>
                      <WaveBars />
                      <span className="tabular-nums">
                        {isAudioLoading
                          ? "加载中…"
                          : isPlaying
                            ? "暂停试听"
                            : "试听原声"}
                        {" · "}
                        {formatClipRange(d.voiceprint?.sample_start_ms, d.voiceprint?.sample_end_ms)}
                      </span>
                    </button>
                  </div>
                ) : null}

                {d.voiceprint?.conflict ? (
                  <div className="drafts-conflict-banner">
                    <AlertTriangle size={14} className="mt-0.5 shrink-0" aria-hidden="true" />
                    <span>
                      {d.voiceprint.conflict_reason || "声纹与称呼存在分歧，建议试听确认"}
                    </span>
                  </div>
                ) : null}

                {d.reason ? (
                  <p className="m-0 mt-2 text-xs leading-relaxed text-[var(--color-text-secondary)]">
                    {d.reason}
                  </p>
                ) : null}

                <div className="mt-2">
                  <button
                    type="button"
                    aria-expanded={techOpen}
                    onClick={() => toggleTechDetails(d.draft_id)}
                    className="drafts-tech-toggle"
                  >
                    {techOpen ? (
                      <ChevronDown size={13} aria-hidden="true" />
                    ) : (
                      <ChevronRight size={13} aria-hidden="true" />
                    )}
                    <span>技术详情</span>
                  </button>
                  {techOpen ? (
                    <div className="drafts-tech-panel">
                      <div className="drafts-tech-kv font-mono-code">
                        <span>草稿：{d.draft_id}</span>
                        <span>会话：{d.session_id}</span>
                      </div>
                      <pre className="drafts-tech-pre">
                        {formatPrettyPayload(d.payload_json)}
                      </pre>
                    </div>
                  ) : null}
                </div>

                {isPending ? (
                  <div className="drafts-mob-actions">
                    <Button
                      variant="secondary"
                      size="md"
                      disabled={isBusy || batchBusy}
                      onClick={() => void handleSingleReview(d, "reject", false)}
                      className="h-10"
                    >
                      拒绝
                    </Button>
                    <Button
                      variant="primary"
                      size="md"
                      disabled={isBusy || batchBusy}
                      onClick={() => void handleSingleReview(d, "approve", false)}
                      className="h-10"
                    >
                      <Check size={14} aria-hidden="true" />
                      <span>批准</span>
                    </Button>
                  </div>
                ) : (
                  <div className="mt-2 flex justify-end">
                    <Badge tone={d.status === "approved" ? "ok" : "danger"}>
                      {getDraftStatusLabel(d.status)}
                    </Badge>
                  </div>
                )}
              </article>
            );
          })
        )}

        {/* Mobile Floating Batch Dock above Liquid Glass Nav */}
        {statusTab === "pending_review" && selectedPendingCount > 0 ? (
          <div className="drafts-mob-batch-dock" role="region" aria-label="移动端批量草稿操作">
            <span className="tabular-nums font-medium">已选 {selectedPendingCount} 条</span>
            <div className="drafts-batch-actions">
              <button
                type="button"
                disabled={batchBusy}
                onClick={() => void handleBatchReview("approve")}
                className="drafts-batch-btn drafts-batch-approve"
              >
                批量批准
              </button>
              <button
                type="button"
                disabled={batchBusy}
                onClick={() => void handleBatchReview("reject")}
                className="drafts-batch-btn drafts-batch-reject"
              >
                拒绝
              </button>
            </div>
          </div>
        ) : null}
      </div>
      )}
    </div>
  );
}
