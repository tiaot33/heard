import "./sessions.css";
import { AlertTriangle, Headphones, RefreshCw, SlidersHorizontal, Upload } from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  useHideMobileBottomNav,
  useRegisterRailSlot,
  useShell,
} from "@/app/shell-context";
import { Badge, Button } from "@/components/ui";
import { createAudioSession, listSpeakers } from "@/lib/api";
import { useRouter } from "@/lib/router";
import { isEditableTarget } from "@/lib/shortcuts";
import { notify } from "@/lib/toast";
import type { SessionSummary, SpeakerDirectoryItem } from "@/lib/types";
import {
  buildAudioStreamUrl,
  deleteSessionById,
  fetchSessionDetail,
  fetchSessions,
  fetchTranscriptPage,
  rerunSessionStage,
  restoreSessionRawTranscript,
  searchMemories,
  updateSessionMeta,
} from "./api";
import { EditorialBento } from "./EditorialBento";
import { FilterPanel } from "./FilterPanel";
import {
  MobileDetailStatusView,
  MobileDetailView,
  MobileListView,
} from "./MobileSessionViews";
import { EditSessionDialog, SessionActionConfirms } from "./SessionDialogs";
import { SessionHeader } from "./SessionHeader";
import { SessionRailSlot } from "./SessionRailSlot";
import { TranscriptStream } from "./TranscriptStream";
import type {
  FoldCounts,
  RawTranscriptSource,
  SearchHit,
  SessionDetailFull,
  SessionFilters,
  TrackViewMode,
  TranscriptEntryFull,
  WaveformKeyPoint,
} from "./types";
import {
  DEFAULT_FILTERS,
  PLAYBACK_SPEEDS,
  assetLocalSecToSessionMs,
  buildAudioAssetTimeline,
  deriveKeyPoints,
  filtersEqual,
  filtersToQueryParams,
  findAudioAssetForSessionMs,
  formatUtteranceClock,
  isSessionDualTrack,
  labelSpeaker,
  parseFiltersFromQuery,
  resolveSessionTotalDurationMs,
  sessionMsToAssetLocalSec,
} from "./utils";
import { WaveformPlayer } from "./WaveformPlayer";

export interface SessionsPageProps {
  sessionId?: string;
}

interface PendingAudioSeek {
  assetId: string;
  localSec: number;
  sessionMs: number;
  autoplay: boolean;
}

interface PendingSearchTarget {
  sessionId: string;
  startMs: number;
  seq: number | null;
}

function isJobActive(detail: SessionDetailFull | null): boolean {
  if (!detail) return false;
  const js = detail.job?.status;
  if (js === "queued" || js === "processing") return true;
  return detail.status === "queued" || detail.status === "processing";
}

function useIsMobileViewport(): boolean {
  const [isMobile, setIsMobile] = useState(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") {
      return false;
    }
    return window.matchMedia("(max-width: 767px)").matches;
  });

  useEffect(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") return;
    const mq = window.matchMedia("(max-width: 767px)");
    const onChange = (e: MediaQueryListEvent) => setIsMobile(e.matches);
    setIsMobile(mq.matches);
    mq.addEventListener("change", onChange);
    return () => mq.removeEventListener("change", onChange);
  }, []);

  return isMobile;
}

export function SessionsPage({ sessionId }: SessionsPageProps) {
  const { state: routeState, navigate, setQueryParams } = useRouter();
  const {
    capabilities,
    openUploadDrawer,
    railSearch,
    setRailSearch,
    railFilterOpen,
    setRailFilterOpen,
    refreshPendingDraftsCount,
  } = useShell();

  const isMobile = useIsMobileViewport();
  // Hide floating Liquid Glass bottom dock when showing mobile detail + mini-player.
  useHideMobileBottomNav(isMobile && Boolean(sessionId));

  // Derive filters from URL query params (bidirectional sync).
  const urlFilters = useMemo(
    () => parseFiltersFromQuery(routeState.query),
    [routeState.query],
  );
  const [filters, setFilters] = useState<SessionFilters>(urlFilters);

  useEffect(() => {
    setFilters((prev) => (filtersEqual(prev, urlFilters) ? prev : urlFilters));
    if (urlFilters.q !== railSearch) {
      setRailSearch(urlFilters.q);
    }
  }, [urlFilters]); // eslint-disable-line react-hooks/exhaustive-deps

  const searchDebounceRef = useRef<number | null>(null);
  useEffect(() => {
    const trimmed = railSearch.trim();
    if (trimmed === filters.q.trim()) return;
    if (searchDebounceRef.current !== null) {
      window.clearTimeout(searchDebounceRef.current);
    }
    searchDebounceRef.current = window.setTimeout(() => {
      setFilters((prev) => ({ ...prev, q: trimmed }));
      void setQueryParams({ q: trimmed || undefined }, { replace: true });
    }, 220);
    return () => {
      if (searchDebounceRef.current !== null) {
        window.clearTimeout(searchDebounceRef.current);
      }
    };
  }, [railSearch, filters.q, setQueryParams]);

  const updateFilters = useCallback(
    (patch: Partial<SessionFilters>) => {
      setFilters((prev) => {
        const normalizedPatch: Partial<SessionFilters> = { ...patch };
        if (normalizedPatch.date) {
          if (normalizedPatch.from === undefined) normalizedPatch.from = "";
          if (normalizedPatch.to === undefined) normalizedPatch.to = "";
          if (normalizedPatch.granularity === undefined) normalizedPatch.granularity = "";
        }
        const next: SessionFilters = { ...prev, ...normalizedPatch };
        if (normalizedPatch.q !== undefined && normalizedPatch.q !== railSearch) {
          setRailSearch(normalizedPatch.q);
        }
        void setQueryParams(filtersToQueryParams(next), { replace: true });
        return next;
      });
    },
    [railSearch, setRailSearch, setQueryParams],
  );

  const resetFilters = useCallback(() => {
    const next: SessionFilters = { ...DEFAULT_FILTERS, q: filters.q };
    setFilters(next);
    void setQueryParams(filtersToQueryParams(next), { replace: true });
  }, [filters.q, setQueryParams]);

  const clearSearch = useCallback(() => {
    setRailSearch("");
    setFilters((prev) => {
      const next = { ...prev, q: "" };
      void setQueryParams(filtersToQueryParams(next), { replace: true });
      return next;
    });
  }, [setRailSearch, setQueryParams]);

  // List & Search State (with generation + abort guards against stale loadMore)
  const listGenRef = useRef(0);
  const loadMoreAbortRef = useRef<AbortController | null>(null);
  const [sessions, setSessions] = useState<SessionSummary[]>([]);
  const [nextCursor, setNextCursor] = useState("");
  const [hasMore, setHasMore] = useState(false);
  const [foldCounts, setFoldCounts] = useState<FoldCounts>({
    noise: 0,
    duplicates: 0,
    not_participated: 0,
  });
  const [searchHits, setSearchHits] = useState<SearchHit[]>([]);
  const [loadingList, setLoadingList] = useState(true);
  const [loadingMore, setLoadingMore] = useState(false);
  const [listLoadedOnce, setListLoadedOnce] = useState(false);
  const [speakersDirectory, setSpeakersDirectory] = useState<SpeakerDirectoryItem[]>([]);
  const [refreshTick, setRefreshTick] = useState(0);

  // Active Session Detail & Transcript State (with shared generation + abort guards)
  const detailGenRef = useRef(0);
  const detailAbortRef = useRef<AbortController | null>(null);
  const transcriptGenRef = useRef(0);
  const transcriptAbortRef = useRef<AbortController | null>(null);
  const activeSessionIdRef = useRef("");
  const pendingSearchTargetRef = useRef<PendingSearchTarget | null>(null);

  const [detail, setDetail] = useState<SessionDetailFull | null>(null);
  const [detailError, setDetailError] = useState("");
  const [loadingDetail, setLoadingDetail] = useState(false);
  const [detailRetryTick, setDetailRetryTick] = useState(0);
  const [entries, setEntries] = useState<TranscriptEntryFull[]>([]);
  // Stable initial entries per session used to derive key-point anchors once so
  // transcript pagination never shifts waveform key-point timestamps.
  const [keyPointAnchorEntries, setKeyPointAnchorEntries] = useState<TranscriptEntryFull[]>([]);
  const [rawSources, setRawSources] = useState<Record<string, RawTranscriptSource>>({});
  const [transcriptVersion, setTranscriptVersion] = useState("");
  const [transcriptStartedAt, setTranscriptStartedAt] = useState("");
  const [transcriptPage, setTranscriptPage] = useState(1);
  const [transcriptTotalPages, setTranscriptTotalPages] = useState(1);
  const [loadingTranscript, setLoadingTranscript] = useState(false);
  const [pollingSessionId, setPollingSessionId] = useState("");

  // Workbench UI State
  const [railOpsOpen, setRailOpsOpen] = useState(false);
  const [showAllDiffs, setShowAllDiffs] = useState(false);
  const [bentoCollapsed, setBentoCollapsed] = useState(false);
  const [trackView, setTrackView] = useState<TrackViewMode>("dual");
  const [activeKeyPointIndex, setActiveKeyPointIndex] = useState(-1);

  // Dialogs & Confirmations
  const [editDialogOpen, setEditDialogOpen] = useState(false);
  const [rerunCorrectConfirmOpen, setRerunCorrectConfirmOpen] = useState(false);
  const [restoreRawConfirmOpen, setRestoreRawConfirmOpen] = useState(false);
  const [deleteConfirmOpen, setDeleteConfirmOpen] = useState(false);

  // Audio Playback State (session-level ms decoupled from single-asset file duration)
  const audioRef = useRef<HTMLAudioElement | null>(null);
  const audioRetriedRef = useRef(false);
  const pendingSeekRef = useRef<PendingAudioSeek | null>(null);
  const [selectedAssetId, setSelectedAssetId] = useState("");
  const [playing, setPlaying] = useState(false);
  const [currentMs, setCurrentMs] = useState(0);
  const [singleAssetMeasuredMs, setSingleAssetMeasuredMs] = useState(0);
  const [speedIndex, setSpeedIndex] = useState(0);
  const [highlightSeq, setHighlightSeq] = useState<number | null>(null);
  const [locateNonce, setLocateNonce] = useState(0);

  const searchMode = filters.q.trim().length > 0;
  const speed = PLAYBACK_SPEEDS[speedIndex] ?? 1.0;

  // Cancel any in-flight async requests on unmount.
  useEffect(() => {
    return () => {
      loadMoreAbortRef.current?.abort();
      detailAbortRef.current?.abort();
      transcriptAbortRef.current?.abort();
    };
  }, []);

  // Load speakers directory for the filter dropdown.
  useEffect(() => {
    let cancelled = false;
    void listSpeakers()
      .then((res) => {
        if (!cancelled) setSpeakersDirectory(res.speakers ?? []);
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, [refreshTick]);

  // Fetch either Search Hits or Session Timeline depending on `filters.q`.
  useEffect(() => {
    loadMoreAbortRef.current?.abort();
    loadMoreAbortRef.current = null;
    setLoadingMore(false);
    setNextCursor("");
    setHasMore(false);

    const gen = ++listGenRef.current;
    const controller = new AbortController();
    setLoadingList(true);

    if (searchMode) {
      void searchMemories(filters, { signal: controller.signal })
        .then((res) => {
          if (controller.signal.aborted || gen !== listGenRef.current) return;
          setSearchHits(res.results ?? []);
          setFoldCounts((prev) => ({
            ...prev,
            noise: res.hidden_noise_count ?? prev.noise,
            duplicates: res.hidden_duplicate_count ?? prev.duplicates,
          }));
          setLoadingList(false);
          setListLoadedOnce(true);
        })
        .catch((err) => {
          if (
            (err instanceof DOMException && err.name === "AbortError") ||
            gen !== listGenRef.current
          ) {
            return;
          }
          setLoadingList(false);
          setListLoadedOnce(true);
          notify.error(err instanceof Error ? err.message : "检索会话失败");
        });
    } else {
      void fetchSessions(filters, { signal: controller.signal })
        .then((res) => {
          if (controller.signal.aborted || gen !== listGenRef.current) return;
          setSessions(res.sessions ?? []);
          setNextCursor(res.next_cursor ?? "");
          setHasMore(Boolean(res.has_more));
          setFoldCounts({
            noise: res.hidden_noise_count ?? 0,
            duplicates: res.hidden_duplicate_count ?? 0,
            not_participated: res.hidden_not_participated_count ?? 0,
          });
          setLoadingList(false);
          setListLoadedOnce(true);
        })
        .catch((err) => {
          if (
            (err instanceof DOMException && err.name === "AbortError") ||
            gen !== listGenRef.current
          ) {
            return;
          }
          setLoadingList(false);
          setListLoadedOnce(true);
          notify.error(err instanceof Error ? err.message : "加载会话列表失败");
        });
    }

    return () => controller.abort();
  }, [filters, searchMode, refreshTick]);

  const handleLoadMore = useCallback(async () => {
    if (!hasMore || !nextCursor || loadingMore || searchMode) return;
    loadMoreAbortRef.current?.abort();
    const controller = new AbortController();
    loadMoreAbortRef.current = controller;
    const gen = listGenRef.current;

    setLoadingMore(true);
    try {
      const res = await fetchSessions(filters, {
        cursor: nextCursor,
        signal: controller.signal,
      });
      if (controller.signal.aborted || gen !== listGenRef.current) return;
      setSessions((prev) => {
        const seen = new Set(prev.map((s) => s.session_id));
        const appended = (res.sessions ?? []).filter((s) => !seen.has(s.session_id));
        return [...prev, ...appended];
      });
      setNextCursor(res.next_cursor ?? "");
      setHasMore(Boolean(res.has_more));
    } catch (err) {
      if (
        (err instanceof DOMException && err.name === "AbortError") ||
        gen !== listGenRef.current
      ) {
        return;
      }
      notify.error(err instanceof Error ? err.message : "加载更多会话失败");
    } finally {
      if (gen === listGenRef.current) {
        setLoadingMore(false);
      }
    }
  }, [filters, hasMore, loadingMore, nextCursor, searchMode]);

  const activeSessionId = useMemo(() => {
    if (sessionId) return sessionId;
    if (isMobile) return "";
    if (searchMode) return searchHits[0]?.session_id ?? "";
    return sessions[0]?.session_id ?? "";
  }, [sessionId, isMobile, searchMode, searchHits, sessions]);

  activeSessionIdRef.current = activeSessionId;

  const handleSelectSession = useCallback(
    (targetId: string) => {
      void navigate({
        route: "sessions",
        sessionId: targetId,
        query: filtersToQueryParams(filters),
      });
    },
    [filters, navigate],
  );

  // Load session detail + initial transcript page (or targeted search hit page)
  // whenever activeSessionId changes. Immediately invalidates stale detail & aborts
  // any in-flight page/reload requests from the previous session.
  useEffect(() => {
    detailAbortRef.current?.abort();
    transcriptAbortRef.current?.abort();

    if (!activeSessionId) {
      detailGenRef.current += 1;
      transcriptGenRef.current += 1;
      setDetail(null);
      setDetailError("");
      setEntries([]);
      setKeyPointAnchorEntries([]);
      setRawSources({});
      setTranscriptVersion("");
      setTranscriptPage(1);
      setTranscriptTotalPages(1);
      setLoadingDetail(false);
      setLoadingTranscript(false);
      setPollingSessionId("");
      return;
    }

    const detailGen = ++detailGenRef.current;
    const transcriptGen = ++transcriptGenRef.current;
    // Keep separate AbortControllers so locating a search hit only cancels the
    // initial transcript fetch and never aborts the session detail request.
    const detailController = new AbortController();
    const transcriptController = new AbortController();
    detailAbortRef.current = detailController;
    transcriptAbortRef.current = transcriptController;

    // Immediately clear stale session state so failed loads can never edit the previous session.
    setDetail(null);
    setDetailError("");
    setEntries([]);
    setKeyPointAnchorEntries([]);
    setRawSources({});
    setTranscriptVersion("");
    setTranscriptPage(1);
    setTranscriptTotalPages(1);
    setLoadingDetail(true);
    setLoadingTranscript(true);
    setRailOpsOpen(false);
    setActiveKeyPointIndex(-1);
    setTrackView("dual");
    setPlaying(false);
    setCurrentMs(0);
    setSingleAssetMeasuredMs(0);
    setHighlightSeq(null);
    setSelectedAssetId("");
    setPollingSessionId("");

    const audio = audioRef.current;
    if (audio) {
      audio.pause();
    }

    const pendingTarget =
      pendingSearchTargetRef.current &&
      pendingSearchTargetRef.current.sessionId === activeSessionId
        ? pendingSearchTargetRef.current
        : null;
    if (pendingTarget) {
      pendingSearchTargetRef.current = null;
    }

    const transcriptReq = pendingTarget
      ? pendingTarget.seq !== null
        ? { fromSeq: pendingTarget.seq, includeRawSources: true, signal: transcriptController.signal }
        : { fromMs: pendingTarget.startMs, includeRawSources: true, signal: transcriptController.signal }
      : { page: 1, includeRawSources: true, signal: transcriptController.signal };

    void fetchSessionDetail(activeSessionId, detailController.signal)
      .then((detailRes) => {
        if (
          detailController.signal.aborted ||
          detailGen !== detailGenRef.current ||
          activeSessionIdRef.current !== activeSessionId
        ) {
          return;
        }
        setDetail(detailRes);
        setDetailError("");
        setTranscriptStartedAt((prev) => prev || detailRes.started_at || "");
        setTranscriptTotalPages((prev) =>
          Math.max(prev, detailRes.transcript_total_pages || 1),
        );
        const tl = buildAudioAssetTimeline(detailRes);
        if (pendingTarget) {
          const targetChunk = findAudioAssetForSessionMs(tl, pendingTarget.startMs) ?? tl[0] ?? null;
          if (targetChunk) {
            setSelectedAssetId(targetChunk.assetId);
            pendingSeekRef.current = {
              assetId: targetChunk.assetId,
              localSec: sessionMsToAssetLocalSec(targetChunk, pendingTarget.startMs),
              sessionMs: pendingTarget.startMs,
              autoplay: false,
            };
          }
        } else {
          const firstChunk = tl[0] ?? null;
          setSelectedAssetId((prev) => prev || firstChunk?.assetId || "");
        }
        if (isJobActive(detailRes)) {
          setPollingSessionId(activeSessionId);
        }
        setLoadingDetail(false);
      })
      .catch((err) => {
        if (
          (err instanceof DOMException && err.name === "AbortError") ||
          detailGen !== detailGenRef.current
        ) {
          return;
        }
        const msg = err instanceof Error ? err.message : "加载会话详情失败";
        setDetail(null);
        setEntries([]);
        setDetailError(msg);
        setLoadingDetail(false);
        notify.error(msg);
      });

    void fetchTranscriptPage(activeSessionId, transcriptReq)
      .then((transcriptRes) => {
        if (
          transcriptController.signal.aborted ||
          transcriptGen !== transcriptGenRef.current ||
          activeSessionIdRef.current !== activeSessionId
        ) {
          return;
        }
        const loadedEntries = transcriptRes.entries ?? [];
        setEntries(loadedEntries);
        setKeyPointAnchorEntries(loadedEntries);
        setRawSources(transcriptRes.raw_sources ?? {});
        setTranscriptVersion(transcriptRes.transcript_version ?? "");
        if (transcriptRes.started_at) {
          setTranscriptStartedAt(transcriptRes.started_at);
        }
        setTranscriptPage(transcriptRes.page || 1);
        setTranscriptTotalPages(Math.max(1, transcriptRes.total_pages || 1));

        if (pendingTarget) {
          const targetEntry =
            (pendingTarget.seq !== null
              ? loadedEntries.find((e) => e.seq === pendingTarget.seq)
              : null) ??
            loadedEntries.find(
              (e) =>
                pendingTarget.startMs >= e.start_ms && pendingTarget.startMs <= e.end_ms,
            ) ??
            loadedEntries[0] ??
            null;
          const resolvedMs = pendingTarget.startMs || targetEntry?.start_ms || 0;
          setCurrentMs(resolvedMs);
          if (targetEntry) {
            setHighlightSeq(targetEntry.seq);
            setLocateNonce((n) => n + 1);
          } else if (pendingTarget.seq !== null) {
            setHighlightSeq(pendingTarget.seq);
            setLocateNonce((n) => n + 1);
          }
        } else if (loadedEntries.length > 0) {
          setHighlightSeq((prev) => (prev === null ? loadedEntries[0].seq : prev));
        }
      })
      .catch((err) => {
        if (
          (err instanceof DOMException && err.name === "AbortError") ||
          transcriptGen !== transcriptGenRef.current
        ) {
          return;
        }
        notify.error(err instanceof Error ? err.message : "加载逐字稿失败");
      })
      .finally(() => {
        if (transcriptGen === transcriptGenRef.current) {
          setLoadingTranscript(false);
        }
      });

    return () => {
      detailController.abort();
      transcriptController.abort();
    };
  }, [activeSessionId, detailRetryTick]);

  // Reload active session with strict generation + sessionId + AbortController protection.
  const reloadActiveSession = useCallback(
    async (pageOverride?: number) => {
      const targetId = activeSessionIdRef.current;
      if (!targetId) return;

      detailAbortRef.current?.abort();
      transcriptAbortRef.current?.abort();
      const detailController = new AbortController();
      const transcriptController = new AbortController();
      detailAbortRef.current = detailController;
      transcriptAbortRef.current = transcriptController;
      const detailGen = ++detailGenRef.current;
      const transcriptGen = ++transcriptGenRef.current;

      setLoadingTranscript(true);
      try {
        const targetPage = pageOverride ?? transcriptPage;
        const [detailRes, transcriptRes] = await Promise.all([
          fetchSessionDetail(targetId, detailController.signal),
          fetchTranscriptPage(targetId, {
            page: targetPage,
            includeRawSources: true,
            signal: transcriptController.signal,
          }),
        ]);
        if (
          detailController.signal.aborted ||
          detailGen !== detailGenRef.current ||
          activeSessionIdRef.current !== targetId
        ) {
          return;
        }
        setDetail(detailRes);
        setDetailError("");
        const nextEntries = transcriptRes.entries ?? [];
        if (
          !transcriptController.signal.aborted &&
          transcriptGen === transcriptGenRef.current
        ) {
          setEntries(nextEntries);
          if ((transcriptRes.page || 1) === 1) {
            setKeyPointAnchorEntries(nextEntries);
          }
          setRawSources(transcriptRes.raw_sources ?? {});
          setTranscriptVersion(transcriptRes.transcript_version ?? "");
          setTranscriptStartedAt(transcriptRes.started_at || detailRes.started_at || "");
          setTranscriptPage(transcriptRes.page || 1);
          setTranscriptTotalPages(
            Math.max(1, transcriptRes.total_pages || detailRes.transcript_total_pages || 1),
          );
        }
        if (isJobActive(detailRes)) {
          setPollingSessionId(targetId);
        } else {
          setPollingSessionId("");
        }
        setRefreshTick((t) => t + 1);
        void refreshPendingDraftsCount();
      } catch (err) {
        if (
          (err instanceof DOMException && err.name === "AbortError") ||
          detailGen !== detailGenRef.current
        ) {
          return;
        }
        notify.error(err instanceof Error ? err.message : "刷新会话详情失败");
      } finally {
        if (transcriptGen === transcriptGenRef.current) {
          setLoadingTranscript(false);
        }
      }
    },
    [transcriptPage, refreshPendingDraftsCount],
  );

  // Poll active background rerun / processing jobs until terminal state, then refresh.
  useEffect(() => {
    if (!pollingSessionId || pollingSessionId !== activeSessionId) return;
    let cancelled = false;
    const controller = new AbortController();

    const timer = window.setInterval(() => {
      if (cancelled || activeSessionIdRef.current !== pollingSessionId) return;
      void fetchSessionDetail(pollingSessionId, controller.signal)
        .then((latest) => {
          if (cancelled || activeSessionIdRef.current !== pollingSessionId) return;
          if (!isJobActive(latest)) {
            setPollingSessionId("");
            void reloadActiveSession();
          } else {
            setDetail(latest);
          }
        })
        .catch(() => {});
    }, 3000);

    return () => {
      cancelled = true;
      controller.abort();
      window.clearInterval(timer);
    };
  }, [pollingSessionId, activeSessionId, reloadActiveSession]);

  // Paginate transcript with AbortController + sessionId + generation guard.
  const handleChangeTranscriptPage = useCallback(
    async (nextPage: number) => {
      const targetId = activeSessionIdRef.current;
      if (!targetId || nextPage < 1) return;

      transcriptAbortRef.current?.abort();
      const controller = new AbortController();
      transcriptAbortRef.current = controller;
      const gen = ++transcriptGenRef.current;

      setLoadingTranscript(true);
      try {
        const res = await fetchTranscriptPage(targetId, {
          page: nextPage,
          includeRawSources: true,
          signal: controller.signal,
        });
        if (
          controller.signal.aborted ||
          gen !== transcriptGenRef.current ||
          activeSessionIdRef.current !== targetId
        ) {
          return;
        }
        setEntries(res.entries ?? []);
        setRawSources(res.raw_sources ?? {});
        setTranscriptVersion(res.transcript_version ?? "");
        setTranscriptStartedAt(res.started_at || detail?.started_at || "");
        setTranscriptPage(res.page || nextPage);
        setTranscriptTotalPages(Math.max(1, res.total_pages || 1));
      } catch (err) {
        if (
          (err instanceof DOMException && err.name === "AbortError") ||
          gen !== transcriptGenRef.current
        ) {
          return;
        }
        notify.error(err instanceof Error ? err.message : "翻页加载逐字稿失败");
      } finally {
        if (gen === transcriptGenRef.current) {
          setLoadingTranscript(false);
        }
      }
    },
    [detail?.started_at],
  );

  // Build session-level multi-asset timeline & resolve total session duration.
  const audioTimeline = useMemo(() => buildAudioAssetTimeline(detail), [detail]);
  const selectedTimelineEntry = useMemo(() => {
    if (audioTimeline.length === 0) return null;
    if (selectedAssetId) {
      const found = audioTimeline.find((item) => item.assetId === selectedAssetId);
      if (found) return found;
    }
    return audioTimeline[0];
  }, [audioTimeline, selectedAssetId]);

  const selectedAsset = selectedTimelineEntry?.asset ?? null;
  const sessionDurationMs = useMemo(
    () => resolveSessionTotalDurationMs(detail, audioTimeline, singleAssetMeasuredMs),
    [detail, audioTimeline, singleAssetMeasuredMs],
  );

  const audioUrl = useMemo(() => {
    if (!detail || detail.audio_pruned || !selectedAsset || selectedAsset.audio_pruned) {
      return "";
    }
    return buildAudioStreamUrl(detail.session_id, selectedAsset);
  }, [detail, selectedAsset]);

  // Bind audio element source & playback speed
  useEffect(() => {
    const audio = audioRef.current;
    if (!audio) return;
    audioRetriedRef.current = false;
    if (!audioUrl) {
      audio.removeAttribute("src");
      audio.load();
      return;
    }
    audio.src = audioUrl;
    audio.playbackRate = speed;
    audio.load();
  }, [audioUrl]); // eslint-disable-line react-hooks/exhaustive-deps

  useEffect(() => {
    const audio = audioRef.current;
    if (audio) {
      audio.playbackRate = speed;
    }
  }, [speed]);

  const dualTrack = useMemo(() => isSessionDualTrack(detail, entries), [detail, entries]);
  // Derive key points from stable session-level anchor entries (never shifting on pagination).
  const keyPoints = useMemo(
    () => deriveKeyPoints(detail, keyPointAnchorEntries),
    [detail, keyPointAnchorEntries],
  );

  const syncHighlightFromMs = useCallback(
    (ms: number) => {
      if (entries.length > 0) {
        let found: number | null = null;
        for (const e of entries) {
          if (ms >= e.start_ms && ms <= e.end_ms) {
            found = e.seq;
            break;
          }
        }
        if (found === null) {
          for (let i = entries.length - 1; i >= 0; i -= 1) {
            if (ms >= entries[i].start_ms) {
              found = entries[i].seq;
              break;
            }
          }
        }
        if (found !== null) setHighlightSeq(found);
      }

      if (keyPoints.length > 0) {
        let matched = -1;
        for (let i = 0; i < keyPoints.length; i += 1) {
          const kpMs = keyPoints[i].ms;
          if (kpMs !== null && Math.abs(kpMs - ms) <= 20_000) {
            matched = keyPoints[i].index;
            break;
          }
        }
        if (matched >= 0) setActiveKeyPointIndex(matched);
      }
    },
    [entries, keyPoints],
  );

  // Seek across multi-asset session timeline: pick covering chunk, convert to localSec.
  const seekToMs = useCallback(
    (targetMs: number, seq?: number | null, autoplay = false) => {
      const safeDur = Math.max(1, sessionDurationMs || detail?.duration_ms || 1);
      const clamped = Math.max(0, Math.min(safeDur, Math.round(targetMs)));
      setCurrentMs(clamped);
      if (seq !== undefined && seq !== null) {
        setHighlightSeq(seq);
      } else {
        syncHighlightFromMs(clamped);
      }

      const targetChunk = findAudioAssetForSessionMs(audioTimeline, clamped);
      if (!targetChunk) return;

      const localSec = sessionMsToAssetLocalSec(targetChunk, clamped);
      const needSwitch =
        !selectedTimelineEntry || selectedTimelineEntry.assetId !== targetChunk.assetId;

      if (needSwitch) {
        pendingSeekRef.current = {
          assetId: targetChunk.assetId,
          localSec,
          sessionMs: clamped,
          autoplay,
        };
        setSelectedAssetId(targetChunk.assetId);
        return;
      }

      const audio = audioRef.current;
      if (!audio || !audioUrl) return;
      if (audio.readyState >= 1) {
        pendingSeekRef.current = null;
        try {
          audio.currentTime = localSec;
        } catch {
          // Ignore invalid seek on stubbed jsdom HTMLMediaElement.
        }
        if (autoplay) {
          void audio.play().catch(() => {});
        }
      } else {
        pendingSeekRef.current = {
          assetId: targetChunk.assetId,
          localSec,
          sessionMs: clamped,
          autoplay,
        };
      }
    },
    [
      audioTimeline,
      audioUrl,
      detail?.duration_ms,
      selectedTimelineEntry,
      sessionDurationMs,
      syncHighlightFromMs,
    ],
  );

  const advanceNextPrimaryChunk = useCallback((): boolean => {
    if (!selectedTimelineEntry || audioTimeline.length <= 1) return false;
    const idx = audioTimeline.findIndex(
      (item) => item.assetId === selectedTimelineEntry.assetId,
    );
    if (idx < 0 || idx + 1 >= audioTimeline.length) return false;
    const nextChunk = audioTimeline[idx + 1];
    const localSec = nextChunk.usesServerSlice ? 0 : nextChunk.sourceOffsetMs / 1000;
    pendingSeekRef.current = {
      assetId: nextChunk.assetId,
      localSec,
      sessionMs: nextChunk.offsetMs,
      autoplay: true,
    };
    setCurrentMs(nextChunk.offsetMs);
    setSelectedAssetId(nextChunk.assetId);
    return true;
  }, [audioTimeline, selectedTimelineEntry]);

  const handleSelectAssetManual = useCallback(
    (assetId: string) => {
      const target = audioTimeline.find((item) => item.assetId === assetId);
      if (!target) {
        setSelectedAssetId(assetId);
        return;
      }
      const localSec = target.usesServerSlice ? 0 : target.sourceOffsetMs / 1000;
      pendingSeekRef.current = {
        assetId: target.assetId,
        localSec,
        sessionMs: target.offsetMs,
        autoplay: playing,
      };
      setCurrentMs(target.offsetMs);
      syncHighlightFromMs(target.offsetMs);
      setSelectedAssetId(target.assetId);
    },
    [audioTimeline, playing, syncHighlightFromMs],
  );

  const togglePlay = useCallback(() => {
    const audio = audioRef.current;
    if (!audio || !audioUrl) return;
    if (audio.paused) {
      void audio.play().catch(() => {
        setPlaying(false);
      });
    } else {
      audio.pause();
    }
  }, [audioUrl]);

  const skipSeconds = useCallback(
    (deltaSec: number) => {
      seekToMs(currentMs + deltaSec * 1000);
    },
    [currentMs, seekToMs],
  );

  const cycleSpeed = useCallback(() => {
    setSpeedIndex((prev) => (prev + 1) % PLAYBACK_SPEEDS.length);
  }, []);

  const handleSelectKeyPoint = useCallback(
    (kp: WaveformKeyPoint) => {
      if (kp.ms === null) return;
      setActiveKeyPointIndex(kp.index);
      seekToMs(kp.ms, kp.seq, false);
      setLocateNonce((n) => n + 1);
    },
    [seekToMs],
  );

  // Load targeted transcript page for search hit (both in-session and cross-session),
  // completely independent of whether audio is playable.
  const handleOpenSearchHit = useCallback(
    (hit: SearchHit) => {
      const targetMs = Math.max(0, hit.start_ms || 0);
      const targetSeq =
        typeof hit.segment_seq === "number" && hit.segment_seq >= 0
          ? hit.segment_seq
          : null;

      if (hit.session_id === activeSessionIdRef.current) {
        const alreadyLoaded =
          targetSeq !== null && entries.some((e) => e.seq === targetSeq);
        if (alreadyLoaded) {
          seekToMs(targetMs, targetSeq, false);
          setLocateNonce((n) => n + 1);
          return;
        }
        // Fetch the transcript page containing the hit via from_seq / from_ms.
        const targetId = hit.session_id;
        transcriptAbortRef.current?.abort();
        const controller = new AbortController();
        transcriptAbortRef.current = controller;
        const gen = ++transcriptGenRef.current;
        setLoadingTranscript(true);

        void fetchTranscriptPage(targetId, {
          ...(targetSeq !== null ? { fromSeq: targetSeq } : { fromMs: targetMs }),
          includeRawSources: true,
          signal: controller.signal,
        })
          .then((res) => {
            if (
              controller.signal.aborted ||
              gen !== transcriptGenRef.current ||
              activeSessionIdRef.current !== targetId
            ) {
              return;
            }
            const loaded = res.entries ?? [];
            setEntries(loaded);
            setRawSources(res.raw_sources ?? {});
            setTranscriptVersion(res.transcript_version ?? "");
            setTranscriptStartedAt(res.started_at || detail?.started_at || "");
            setTranscriptPage(res.page || 1);
            setTranscriptTotalPages(Math.max(1, res.total_pages || 1));
            const matched =
              (targetSeq !== null ? loaded.find((e) => e.seq === targetSeq) : null) ??
              loaded.find((e) => targetMs >= e.start_ms && targetMs <= e.end_ms) ??
              loaded[0] ??
              null;
            seekToMs(targetMs, matched?.seq ?? targetSeq, false);
            setLocateNonce((n) => n + 1);
          })
          .catch((err) => {
            if (
              (err instanceof DOMException && err.name === "AbortError") ||
              gen !== transcriptGenRef.current
            ) {
              return;
            }
            notify.error(err instanceof Error ? err.message : "定位命中逐字稿页失败");
          })
          .finally(() => {
            if (gen === transcriptGenRef.current) {
              setLoadingTranscript(false);
            }
          });
        return;
      }

      pendingSearchTargetRef.current = {
        sessionId: hit.session_id,
        startMs: targetMs,
        seq: targetSeq,
      };
      void navigate({
        route: "sessions",
        sessionId: hit.session_id,
        query: filtersToQueryParams(filters),
      });
    },
    [detail?.started_at, entries, filters, navigate, seekToMs],
  );

  // Spacebar shortcut for play/pause when not typing in an editable control or button.
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.code !== "Space" || e.metaKey || e.ctrlKey || e.altKey) return;
      if (isEditableTarget(e.target)) return;
      const target = e.target as HTMLElement | null;
      if (target && (target.tagName === "BUTTON" || target.tagName === "A")) return;
      if (!audioUrl) return;
      e.preventDefault();
      togglePlay();
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [audioUrl, togglePlay]);

  // Session Actions (Rerun / Restore / Delete / Undeduplicate)
  const handleConfirmRerunCorrect = useCallback(async () => {
    if (!detail) return;
    const targetId = detail.session_id;
    setRerunCorrectConfirmOpen(false);
    try {
      await rerunSessionStage(targetId, "correct");
      notify.success("已将「重跑音频精校」加入后台处理队列，完成后将自动刷新");
      setPollingSessionId(targetId);
      await reloadActiveSession();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "提交音频精校任务失败");
    }
  }, [detail, reloadActiveSession]);

  const handleRerunSummarize = useCallback(async () => {
    if (!detail) return;
    const targetId = detail.session_id;
    try {
      await rerunSessionStage(targetId, "summarize");
      notify.success("已将「重跑 AI 摘要」加入后台处理队列，完成后将自动刷新");
      setPollingSessionId(targetId);
      await reloadActiveSession();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "提交 AI 摘要任务失败");
    }
  }, [detail, reloadActiveSession]);

  const handleConfirmRestoreRaw = useCallback(async () => {
    if (!detail) return;
    setRestoreRawConfirmOpen(false);
    try {
      await restoreSessionRawTranscript(detail.session_id);
      notify.success("已还原为原始 ASR 转写");
      await reloadActiveSession(1);
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "还原原始转写失败");
    }
  }, [detail, reloadActiveSession]);

  const handleConfirmDelete = useCallback(async () => {
    if (!detail) return;
    const removedId = detail.session_id;
    setDeleteConfirmOpen(false);
    try {
      await deleteSessionById(removedId);
      notify.success("已永久删除该会话");
      setDetail(null);
      setEntries([]);
      setKeyPointAnchorEntries([]);
      setPollingSessionId("");
      setRefreshTick((t) => t + 1);
      void refreshPendingDraftsCount();
      void navigate({
        route: "sessions",
        query: filtersToQueryParams(filters),
      });
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "删除会话失败");
    }
  }, [detail, filters, navigate, refreshPendingDraftsCount]);

  const handleUndeduplicate = useCallback(async () => {
    if (!detail) return;
    try {
      await updateSessionMeta(detail.session_id, { undeduplicate: true });
      notify.success("已取消重复折叠，保留为独立会话");
      await reloadActiveSession();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "取消折叠失败");
    }
  }, [detail, reloadActiveSession]);

  const availableTags = useMemo(() => {
    const set = new Set<string>();
    for (const s of sessions) {
      for (const t of s.tags ?? []) set.add(t);
    }
    for (const t of detail?.tags ?? []) set.add(t);
    return Array.from(set);
  }, [sessions, detail]);

  const availableApps = useMemo(() => {
    const set = new Set<string>();
    for (const s of sessions) {
      if (s.source_app) set.add(s.source_app);
    }
    if (detail?.source_app) set.add(detail.source_app);
    return Array.from(set);
  }, [sessions, detail]);

  const activeUtterance = useMemo(() => {
    if (highlightSeq !== null) {
      const found = entries.find((e) => e.seq === highlightSeq);
      if (found) return found;
    }
    return entries[0] ?? null;
  }, [entries, highlightSeq]);

  const nowSpeaker = activeUtterance
    ? labelSpeaker(activeUtterance.speaker, activeUtterance.speaker_label)
    : "";
  const nowClock = activeUtterance
    ? formatUtteranceClock(
        transcriptStartedAt || detail?.started_at,
        activeUtterance.start_ms,
        activeUtterance.start_at,
      )
    : "";

  // Register left-rail content into Phase 0 AppShell via RailSlot!
  const railSlotNode = useMemo(
    () => (
      <SessionRailSlot
        sessions={sessions}
        searchHits={searchHits}
        searchMode={searchMode}
        loadingList={loadingList}
        loadingMore={loadingMore}
        hasMore={hasMore}
        selectedSessionId={activeSessionId}
        highlightSeq={highlightSeq}
        filters={filters}
        speakers={speakersDirectory}
        filterOpen={railFilterOpen}
        activeDetail={detail}
        railOpsOpen={railOpsOpen}
        showAllDiffs={showAllDiffs}
        onToggleFilterOpen={() => setRailFilterOpen(!railFilterOpen)}
        onChangeFilters={updateFilters}
        onResetFilters={resetFilters}
        onClearSearch={clearSearch}
        onSelectSession={handleSelectSession}
        onOpenSearchHit={handleOpenSearchHit}
        onLoadMore={() => void handleLoadMore()}
        onToggleRailOps={() => setRailOpsOpen((v) => !v)}
        onToggleShowAllDiffs={() => setShowAllDiffs((v) => !v)}
        onOpenDuplicate={handleSelectSession}
        onUndeduplicate={
          detail?.duplicate_of_session_id ? () => void handleUndeduplicate() : undefined
        }
      />
    ),
    [
      sessions,
      searchHits,
      searchMode,
      loadingList,
      loadingMore,
      hasMore,
      activeSessionId,
      highlightSeq,
      filters,
      speakersDirectory,
      railFilterOpen,
      detail,
      railOpsOpen,
      showAllDiffs,
      setRailFilterOpen,
      updateFilters,
      resetFilters,
      clearSearch,
      handleSelectSession,
      handleOpenSearchHit,
      handleLoadMore,
      handleUndeduplicate,
    ],
  );
  useRegisterRailSlot("memories", railSlotNode);

  return (
    <>
      {/* Hidden shared HTMLAudioElement with multi-asset timeline mapping */}
      <audio
        ref={audioRef}
        preload="metadata"
        onLoadedMetadata={(e) => {
          const el = e.currentTarget;
          if (audioTimeline.length <= 1 && Number.isFinite(el.duration) && el.duration > 0) {
            setSingleAssetMeasuredMs(Math.round(el.duration * 1000));
          }
          const pending = pendingSeekRef.current;
          if (
            pending &&
            selectedTimelineEntry &&
            pending.assetId === selectedTimelineEntry.assetId
          ) {
            pendingSeekRef.current = null;
            try {
              el.currentTime = pending.localSec;
            } catch {
              // Ignore stubbed element errors.
            }
            setCurrentMs(pending.sessionMs);
            syncHighlightFromMs(pending.sessionMs);
            if (pending.autoplay) {
              void el.play().catch(() => {});
            }
          }
        }}
        onTimeUpdate={(e) => {
          const el = e.currentTarget;
          if (selectedTimelineEntry) {
            const sessionMs = assetLocalSecToSessionMs(
              selectedTimelineEntry,
              el.currentTime,
            );
            setCurrentMs(sessionMs);
            syncHighlightFromMs(sessionMs);
            if (
              !el.paused &&
              !selectedTimelineEntry.usesServerSlice &&
              selectedTimelineEntry.sourceEndMs > selectedTimelineEntry.sourceOffsetMs &&
              el.currentTime >= selectedTimelineEntry.sourceEndMs / 1000
            ) {
              el.pause();
              if (!advanceNextPrimaryChunk()) {
                setPlaying(false);
              }
            }
          } else {
            const ms = Math.round(el.currentTime * 1000);
            setCurrentMs(ms);
            syncHighlightFromMs(ms);
          }
        }}
        onPlay={() => setPlaying(true)}
        onPause={() => setPlaying(false)}
        onEnded={() => {
          if (!advanceNextPrimaryChunk()) {
            setPlaying(false);
          }
        }}
        onError={() => {
          if (!audioUrl || audioRetriedRef.current) return;
          audioRetriedRef.current = true;
          void createAudioSession()
            .then(() => {
              const audio = audioRef.current;
              if (audio && audioUrl) {
                audio.src = audioUrl;
                audio.load();
              }
            })
            .catch(() => {});
        }}
      />

      {/* Desktop Filter Popover (Portal) or Mobile Bottom Filter Drawer */}
      <FilterPanel
        open={railFilterOpen}
        isMobile={isMobile}
        searchMode={searchMode}
        filters={filters}
        foldCounts={foldCounts}
        speakers={speakersDirectory}
        availableTags={availableTags}
        availableApps={availableApps}
        onClose={() => setRailFilterOpen(false)}
        onChangeFilters={updateFilters}
        onResetFilters={resetFilters}
      />

      {/* Mobile Views (strictly mounted only on mobile so desktop WaveformPlayer never decodes hidden audio) */}
      {isMobile ? (
        !sessionId ? (
          <MobileListView
            sessions={sessions}
            searchHits={searchHits}
            searchMode={searchMode}
            loadingList={loadingList}
            loadingMore={loadingMore}
            hasMore={hasMore}
            filters={filters}
            speakers={speakersDirectory}
            onOpenFilterDrawer={() => setRailFilterOpen(true)}
            onChangeFilters={updateFilters}
            onResetFilters={resetFilters}
            onClearSearch={clearSearch}
            onSelectSession={handleSelectSession}
            onOpenSearchHit={handleOpenSearchHit}
            onLoadMore={() => void handleLoadMore()}
          />
        ) : detail ? (
          <MobileDetailView
            detail={detail}
            entries={entries}
            rawSources={rawSources}
            transcriptVersion={transcriptVersion}
            startedAt={transcriptStartedAt || detail.started_at}
            page={transcriptPage}
            totalPages={transcriptTotalPages}
            loadingTranscript={loadingTranscript}
            dualTrack={dualTrack}
            audioPlayable={Boolean(audioUrl)}
            playing={playing}
            currentMs={currentMs}
            durationMs={sessionDurationMs || detail.duration_ms}
            speed={speed}
            trackView={trackView}
            searchQuery={filters.q}
            highlightSeq={highlightSeq}
            locateNonce={locateNonce}
            showAllDiffs={showAllDiffs}
            onBack={() =>
              void navigate({
                route: "sessions",
                query: filtersToQueryParams(filters),
              })
            }
            onOpenDrafts={() =>
              void navigate({ route: "drafts", query: { session_id: detail.session_id } })
            }
            onRefresh={() => void reloadActiveSession()}
            onRerunCorrect={() => setRerunCorrectConfirmOpen(true)}
            onRerunSummarize={() => void handleRerunSummarize()}
            onRestoreRaw={() => setRestoreRawConfirmOpen(true)}
            onDelete={() => setDeleteConfirmOpen(true)}
            onTogglePlay={togglePlay}
            onSkipSeconds={skipSeconds}
            onSeekMs={(ms, seq) => seekToMs(ms, seq, true)}
            onCycleSpeed={cycleSpeed}
            onCycleTrackView={() =>
              setTrackView((prev) =>
                prev === "dual" ? "left" : prev === "left" ? "right" : "dual",
              )
            }
            onToggleShowAllDiffs={() => setShowAllDiffs((v) => !v)}
            onChangePage={(p) => void handleChangeTranscriptPage(p)}
            onMutated={() => reloadActiveSession()}
            onOpenDuplicate={handleSelectSession}
          />
        ) : (
          <MobileDetailStatusView
            loading={loadingDetail}
            error={detailError}
            onBack={() =>
              void navigate({
                route: "sessions",
                query: filtersToQueryParams(filters),
              })
            }
            onRetry={() => setDetailRetryTick((t) => t + 1)}
          />
        )
      ) : (
        /* Desktop Option D Workbench */
        <div>
          {detail ? (
            <div className="sess-desktop-wrap" data-testid="desktop-session-workbench">
              <SessionHeader
                detail={detail}
                onEdit={() => setEditDialogOpen(true)}
                onOpenDrafts={() =>
              void navigate({ route: "drafts", query: { session_id: detail.session_id } })
            }
                onRefresh={() => void reloadActiveSession()}
                onRerunCorrect={() => setRerunCorrectConfirmOpen(true)}
                onRerunSummarize={() => void handleRerunSummarize()}
                onRestoreRaw={() => setRestoreRawConfirmOpen(true)}
                onDelete={() => setDeleteConfirmOpen(true)}
              />

              <WaveformPlayer
                detail={detail}
                entries={entries}
                dualTrack={dualTrack}
                audioUrl={audioUrl}
                timeline={audioTimeline}
                selectedAsset={selectedAsset}
                onSelectAsset={handleSelectAssetManual}
                playing={playing}
                currentMs={currentMs}
                durationMs={sessionDurationMs || detail.duration_ms}
                speed={speed}
                nowSpeaker={nowSpeaker}
                nowClock={nowClock}
                keyPoints={keyPoints}
                activeKeyPointIndex={activeKeyPointIndex}
                trackView={trackView}
                onTrackViewChange={setTrackView}
                onTogglePlay={togglePlay}
                onSkipSeconds={skipSeconds}
                onSeekMs={(ms, seq) => seekToMs(ms, seq, false)}
                onCycleSpeed={cycleSpeed}
                onLocatePlaying={() => setLocateNonce((n) => n + 1)}
                onSelectKeyPoint={handleSelectKeyPoint}
              />

              <div className="sess-d-body">
                <div className="sess-d-inner">
                  <EditorialBento
                    detail={detail}
                    keyPoints={keyPoints}
                    activeKeyPointIndex={activeKeyPointIndex}
                    collapsed={bentoCollapsed}
                    onToggleCollapsed={() => setBentoCollapsed((v) => !v)}
                    onSelectTag={(tag) => {
                      updateFilters({ tag, q: "" });
                      notify.info(`已按标签 #${tag} 筛选相关会话`);
                    }}
                    onSelectKeyPoint={handleSelectKeyPoint}
                  />

                  <TranscriptStream
                    detail={detail}
                    entries={entries}
                    rawSources={rawSources}
                    transcriptVersion={transcriptVersion}
                    startedAt={transcriptStartedAt || detail.started_at}
                    page={transcriptPage}
                    totalPages={transcriptTotalPages}
                    loading={loadingTranscript}
                    dualTrack={dualTrack}
                    searchQuery={filters.q}
                    highlightSeq={highlightSeq}
                    locateNonce={locateNonce}
                    showAllDiffs={showAllDiffs}
                    onToggleShowAllDiffs={() => setShowAllDiffs((v) => !v)}
                    onSeekMs={(ms, seq) => seekToMs(ms, seq, true)}
                    onChangePage={(p) => void handleChangeTranscriptPage(p)}
                    onMutated={() => reloadActiveSession()}
                  />
                </div>
              </div>
            </div>
          ) : detailError ? (
            <div
              className="mx-auto max-w-[540px] rounded-[var(--radius-lg)] border border-[var(--color-border)] bg-[var(--color-surface-wash)] p-6 text-center"
              data-testid="desktop-detail-error"
            >
              <div className="mx-auto mb-2 flex h-10 w-10 items-center justify-center rounded-full bg-[var(--color-danger-bg)] text-[var(--color-danger)]">
                <AlertTriangle size={18} />
              </div>
              <h2 className="m-0 text-base font-semibold text-[var(--color-text)]">
                无法加载当前会话
              </h2>
              <p className="m-0 mt-1.5 text-xs leading-relaxed text-[var(--color-text-secondary)]">
                {detailError}
              </p>
              <div className="mt-4 flex items-center justify-center gap-2">
                <Button
                  variant="secondary"
                  size="sm"
                  onClick={() =>
                    void navigate({
                      route: "sessions",
                      query: filtersToQueryParams(filters),
                    })
                  }
                >
                  返回会话列表
                </Button>
                <Button
                  variant="primary"
                  size="sm"
                  onClick={() => setDetailRetryTick((t) => t + 1)}
                >
                  <RefreshCw size={13} />
                  <span>重试</span>
                </Button>
              </div>
            </div>
          ) : loadingDetail || (!listLoadedOnce && loadingList) ? (
            <div className="mx-auto max-w-[780px] py-10 text-sm text-[var(--color-text-muted)]">
              正在读取会话记忆…
            </div>
          ) : (
            <div className="mx-auto max-w-[780px]">
              <div className="mb-1.5 flex items-center gap-2 text-xs text-[var(--color-text-muted)]">
                <Headphones size={14} className="text-[var(--color-text-secondary)]" />
                <span className="font-mono-code">
                  {sessionId ? `#/sessions/${sessionId}` : "#/sessions"}
                </span>
                <span>·</span>
                <span>会话记忆工作台</span>
              </div>

              <h1 className="m-0 mb-2 text-[24px] font-semibold leading-[1.3] tracking-[-0.02em] text-[var(--color-text)]">
                {searchMode ? "未找到匹配的语音记忆" : "你的语音记忆库已就绪"}
              </h1>
              <p className="m-0 mb-6 text-sm leading-[1.7] text-[var(--color-text-secondary)]">
                {searchMode
                  ? "可以尝试更换关键词、放宽筛选条件，或清空搜索返回全部时间线。"
                  : "当前服务端尚未入库录音会话。你可以随时点击左侧栏底部的「上传」导入音频，或先完成语音转写与大模型方案配置。"}
              </p>

              <div className="mb-7 flex flex-wrap items-center gap-2.5">
                {searchMode ? (
                  <Button variant="primary" size="md" onClick={clearSearch}>
                    返回全部会话
                  </Button>
                ) : (
                  <>
                    <Button variant="pill" size="md" onClick={openUploadDrawer}>
                      <Upload size={14} />
                      <span>上传音频</span>
                    </Button>
                    <Button
                      variant="secondary"
                      size="md"
                      onClick={() => void navigate({ route: "settings" })}
                    >
                      <SlidersHorizontal size={14} />
                      <span>前往方案配置</span>
                    </Button>
                  </>
                )}
              </div>

              {!searchMode ? (
                <div className="border-t border-[var(--color-separator)]">
                  <div className="flex items-center justify-between gap-4 border-b border-[var(--color-separator)] px-1 py-3.5">
                    <div>
                      <div className="text-sm font-medium text-[var(--color-text)]">
                        语音转写引擎（ASR）
                      </div>
                      <div className="mt-0.5 text-[12.5px] text-[var(--color-text-muted)]">
                        {capabilities?.asr_configured
                          ? `已配置后端：${capabilities.asr_backend || "可用"}`
                          : "尚未配置，音频将先进入收件箱队列等待转写"}
                      </div>
                    </div>
                    <Badge tone={capabilities?.asr_configured ? "ok" : "warn"}>
                      {capabilities?.asr_configured ? "已就绪" : "待配置"}
                    </Badge>
                  </div>

                  <div className="flex items-center justify-between gap-4 border-b border-[var(--color-separator)] px-1 py-3.5">
                    <div>
                      <div className="text-sm font-medium text-[var(--color-text)]">
                        AI 纪要与稀疏校对（LLM）
                      </div>
                      <div className="mt-0.5 text-[12.5px] text-[var(--color-text-muted)]">
                        {capabilities?.llm_configured
                          ? "已启用云端大语言模型摘要与校对"
                          : "尚未配置 LLM，转写后仅保留逐字稿"}
                      </div>
                    </div>
                    <Badge tone={capabilities?.llm_configured ? "ok" : "neutral"}>
                      {capabilities?.llm_configured ? "已启用" : "未配置"}
                    </Badge>
                  </div>

                  <div className="flex items-center justify-between gap-4 border-b border-[var(--color-separator)] px-1 py-3.5">
                    <div>
                      <div className="text-sm font-medium text-[var(--color-text)]">
                        服务端版本与时区
                      </div>
                      <div className="tabular-nums mt-0.5 text-[12.5px] text-[var(--color-text-muted)]">
                        {capabilities?.version || "dev"} · {capabilities?.timezone || "UTC"}
                      </div>
                    </div>
                    <Badge tone="ok">已连接</Badge>
                  </div>
                </div>
              ) : null}
            </div>
          )}
        </div>
      )}

      {/* Edit Session Dialog & Action ConfirmDialogs */}
      <EditSessionDialog
        open={editDialogOpen}
        detail={detail}
        onOpenChange={setEditDialogOpen}
        onSaved={() => reloadActiveSession()}
      />

      <SessionActionConfirms
        detail={detail}
        rerunCorrectOpen={rerunCorrectConfirmOpen}
        restoreRawOpen={restoreRawConfirmOpen}
        deleteOpen={deleteConfirmOpen}
        onCloseRerunCorrect={() => setRerunCorrectConfirmOpen(false)}
        onCloseRestoreRaw={() => setRestoreRawConfirmOpen(false)}
        onCloseDelete={() => setDeleteConfirmOpen(false)}
        onConfirmRerunCorrect={handleConfirmRerunCorrect}
        onConfirmRestoreRaw={handleConfirmRestoreRaw}
        onConfirmDelete={handleConfirmDelete}
      />
    </>
  );
}
