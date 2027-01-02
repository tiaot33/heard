import "./sessions.css";
import { Headphones, SlidersHorizontal, Upload } from "lucide-react";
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
  resolveAssetId,
  restoreSessionRawTranscript,
  searchMemories,
  updateSessionMeta,
} from "./api";
import { EditorialBento } from "./EditorialBento";
import { FilterPanel } from "./FilterPanel";
import { MobileDetailView, MobileListView } from "./MobileSessionViews";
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
  deriveKeyPoints,
  filtersEqual,
  filtersToQueryParams,
  formatUtteranceClock,
  isSessionDualTrack,
  labelSpeaker,
  parseFiltersFromQuery,
} from "./utils";
import { WaveformPlayer } from "./WaveformPlayer";

export interface SessionsPageProps {
  sessionId?: string;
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

  // Keep local filters + AppShell railSearch synced when URL changes externally
  // (e.g. deep link from Stats / Digests / Speakers).
  useEffect(() => {
    setFilters((prev) => (filtersEqual(prev, urlFilters) ? prev : urlFilters));
    if (urlFilters.q !== railSearch) {
      setRailSearch(urlFilters.q);
    }
  }, [urlFilters]); // eslint-disable-line react-hooks/exhaustive-deps

  // Sync user typing in AppShell's search bar into filters & URL (debounced).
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
        const next: SessionFilters = { ...prev, ...patch };
        if (patch.q !== undefined && patch.q !== railSearch) {
          setRailSearch(patch.q);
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

  // List & Search State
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

  // Active Session Detail & Transcript State
  const [detail, setDetail] = useState<SessionDetailFull | null>(null);
  const [loadingDetail, setLoadingDetail] = useState(false);
  const [entries, setEntries] = useState<TranscriptEntryFull[]>([]);
  const [rawSources, setRawSources] = useState<Record<string, RawTranscriptSource>>({});
  const [transcriptVersion, setTranscriptVersion] = useState("");
  const [transcriptStartedAt, setTranscriptStartedAt] = useState("");
  const [transcriptPage, setTranscriptPage] = useState(1);
  const [transcriptTotalPages, setTranscriptTotalPages] = useState(1);
  const [loadingTranscript, setLoadingTranscript] = useState(false);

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

  // Audio Playback State
  const audioRef = useRef<HTMLAudioElement | null>(null);
  const audioRetriedRef = useRef(false);
  const pendingSeekRef = useRef<{ ms: number; autoplay: boolean } | null>(null);
  const [selectedAssetId, setSelectedAssetId] = useState("");
  const [playing, setPlaying] = useState(false);
  const [currentMs, setCurrentMs] = useState(0);
  const [audioDurationMs, setAudioDurationMs] = useState(0);
  const [speedIndex, setSpeedIndex] = useState(0);
  const [highlightSeq, setHighlightSeq] = useState<number | null>(null);
  const [locateNonce, setLocateNonce] = useState(0);

  const searchMode = filters.q.trim().length > 0;
  const speed = PLAYBACK_SPEEDS[speedIndex] ?? 1.0;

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
    const controller = new AbortController();
    setLoadingList(true);

    if (searchMode) {
      void searchMemories(filters, { signal: controller.signal })
        .then((res) => {
          if (controller.signal.aborted) return;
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
          if (err instanceof DOMException && err.name === "AbortError") return;
          setLoadingList(false);
          setListLoadedOnce(true);
          notify.error(err instanceof Error ? err.message : "检索会话失败");
        });
    } else {
      void fetchSessions(filters, { signal: controller.signal })
        .then((res) => {
          if (controller.signal.aborted) return;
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
          if (err instanceof DOMException && err.name === "AbortError") return;
          setLoadingList(false);
          setListLoadedOnce(true);
          notify.error(err instanceof Error ? err.message : "加载会话列表失败");
        });
    }

    return () => controller.abort();
  }, [filters, searchMode, refreshTick]);

  const handleLoadMore = useCallback(async () => {
    if (!hasMore || !nextCursor || loadingMore) return;
    setLoadingMore(true);
    try {
      const res = await fetchSessions(filters, { cursor: nextCursor });
      setSessions((prev) => {
        const seen = new Set(prev.map((s) => s.session_id));
        const appended = (res.sessions ?? []).filter((s) => !seen.has(s.session_id));
        return [...prev, ...appended];
      });
      setNextCursor(res.next_cursor ?? "");
      setHasMore(Boolean(res.has_more));
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "加载更多会话失败");
    } finally {
      setLoadingMore(false);
    }
  }, [filters, hasMore, loadingMore, nextCursor]);

  // Resolve effective active session ID:
  // - On mobile: only open detail when URL explicitly contains `/sessions/:id`.
  // - On desktop: use URL `sessionId` or automatically pick first session/hit.
  const activeSessionId = useMemo(() => {
    if (sessionId) return sessionId;
    if (isMobile) return "";
    if (searchMode) return searchHits[0]?.session_id ?? "";
    return sessions[0]?.session_id ?? "";
  }, [sessionId, isMobile, searchMode, searchHits, sessions]);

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

  // Load session detail + first transcript page when activeSessionId changes.
  useEffect(() => {
    if (!activeSessionId) {
      setDetail(null);
      setEntries([]);
      setRawSources({});
      setTranscriptVersion("");
      setTranscriptPage(1);
      setTranscriptTotalPages(1);
      return;
    }

    const controller = new AbortController();
    setLoadingDetail(true);
    setLoadingTranscript(true);
    setRailOpsOpen(false);
    setActiveKeyPointIndex(-1);
    setTrackView("dual");
    setPlaying(false);
    setCurrentMs(0);
    setAudioDurationMs(0);
    setHighlightSeq(null);

    const audio = audioRef.current;
    if (audio) {
      audio.pause();
    }

    void Promise.all([
      fetchSessionDetail(activeSessionId, controller.signal),
      fetchTranscriptPage(activeSessionId, {
        page: 1,
        includeRawSources: true,
        signal: controller.signal,
      }),
    ])
      .then(([detailRes, transcriptRes]) => {
        if (controller.signal.aborted) return;
        setDetail(detailRes);
        const firstAsset =
          detailRes.audio_assets?.find((a) => !a.audio_pruned) ??
          detailRes.audio_assets?.[0] ??
          null;
        setSelectedAssetId(resolveAssetId(firstAsset));
        setAudioDurationMs(detailRes.duration_ms || 0);

        const loadedEntries = transcriptRes.entries ?? [];
        setEntries(loadedEntries);
        setRawSources(transcriptRes.raw_sources ?? {});
        setTranscriptVersion(transcriptRes.transcript_version ?? "");
        setTranscriptStartedAt(transcriptRes.started_at || detailRes.started_at || "");
        setTranscriptPage(transcriptRes.page || 1);
        setTranscriptTotalPages(
          Math.max(1, transcriptRes.total_pages || detailRes.transcript_total_pages || 1),
        );
        if (loadedEntries.length > 0 && pendingSeekRef.current === null) {
          setHighlightSeq(loadedEntries[0].seq);
        }
        setLoadingDetail(false);
        setLoadingTranscript(false);
      })
      .catch((err) => {
        if (err instanceof DOMException && err.name === "AbortError") return;
        setLoadingDetail(false);
        setLoadingTranscript(false);
        notify.error(err instanceof Error ? err.message : "加载会话详情失败");
      });

    return () => controller.abort();
  }, [activeSessionId]);

  const reloadActiveSession = useCallback(
    async (pageOverride?: number) => {
      if (!activeSessionId) return;
      try {
        const targetPage = pageOverride ?? transcriptPage;
        const [detailRes, transcriptRes] = await Promise.all([
          fetchSessionDetail(activeSessionId),
          fetchTranscriptPage(activeSessionId, {
            page: targetPage,
            includeRawSources: true,
          }),
        ]);
        setDetail(detailRes);
        setEntries(transcriptRes.entries ?? []);
        setRawSources(transcriptRes.raw_sources ?? {});
        setTranscriptVersion(transcriptRes.transcript_version ?? "");
        setTranscriptStartedAt(transcriptRes.started_at || detailRes.started_at || "");
        setTranscriptPage(transcriptRes.page || 1);
        setTranscriptTotalPages(
          Math.max(1, transcriptRes.total_pages || detailRes.transcript_total_pages || 1),
        );
        setRefreshTick((t) => t + 1);
        void refreshPendingDraftsCount();
      } catch (err) {
        notify.error(err instanceof Error ? err.message : "刷新会话详情失败");
      }
    },
    [activeSessionId, transcriptPage, refreshPendingDraftsCount],
  );

  const handleChangeTranscriptPage = useCallback(
    async (nextPage: number) => {
      if (!activeSessionId || nextPage < 1) return;
      setLoadingTranscript(true);
      try {
        const res = await fetchTranscriptPage(activeSessionId, {
          page: nextPage,
          includeRawSources: true,
        });
        setEntries(res.entries ?? []);
        setRawSources(res.raw_sources ?? {});
        setTranscriptVersion(res.transcript_version ?? "");
        setTranscriptStartedAt(res.started_at || detail?.started_at || "");
        setTranscriptPage(res.page || nextPage);
        setTranscriptTotalPages(Math.max(1, res.total_pages || 1));
      } catch (err) {
        notify.error(err instanceof Error ? err.message : "翻页加载逐字稿失败");
      } finally {
        setLoadingTranscript(false);
      }
    },
    [activeSessionId, detail?.started_at],
  );

  // Audio Asset & URL derivation
  const selectedAsset = useMemo(() => {
    if (!detail?.audio_assets?.length) return null;
    if (selectedAssetId) {
      const found = detail.audio_assets.find((a) => resolveAssetId(a) === selectedAssetId);
      if (found) return found;
    }
    return detail.audio_assets.find((a) => !a.audio_pruned) ?? detail.audio_assets[0];
  }, [detail, selectedAssetId]);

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
  const keyPoints = useMemo(() => deriveKeyPoints(detail, entries), [detail, entries]);

  // Sync highlighted transcript utterance & active key point as playback progresses.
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
          if (Math.abs(keyPoints[i].ms - ms) <= 20_000) {
            matched = i;
            break;
          }
        }
        if (matched >= 0) setActiveKeyPointIndex(matched);
      }
    },
    [entries, keyPoints],
  );

  const seekToMs = useCallback(
    (targetMs: number, seq?: number | null, autoplay = false) => {
      const safeDur = Math.max(1, audioDurationMs || detail?.duration_ms || 1);
      const clamped = Math.max(0, Math.min(safeDur, Math.round(targetMs)));
      setCurrentMs(clamped);
      if (seq !== undefined && seq !== null) {
        setHighlightSeq(seq);
      } else {
        syncHighlightFromMs(clamped);
      }

      const audio = audioRef.current;
      if (!audio || !audioUrl) return;
      const targetSec = clamped / 1000;
      if (audio.readyState >= 1) {
        try {
          audio.currentTime = targetSec;
        } catch {
          // Ignore invalid seek on stubbed jsdom HTMLMediaElement.
        }
        if (autoplay) {
          void audio.play().catch(() => {});
        }
      } else {
        pendingSeekRef.current = { ms: clamped, autoplay };
      }
    },
    [audioDurationMs, audioUrl, detail?.duration_ms, syncHighlightFromMs],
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
      setActiveKeyPointIndex(kp.index);
      seekToMs(kp.ms, kp.seq, false);
      setLocateNonce((n) => n + 1);
    },
    [seekToMs],
  );

  const handleOpenSearchHit = useCallback(
    (hit: SearchHit) => {
      const targetMs = Math.max(0, hit.start_ms || 0);
      const targetSeq = hit.segment_seq ?? null;
      if (hit.session_id === activeSessionId) {
        seekToMs(targetMs, targetSeq, false);
        setLocateNonce((n) => n + 1);
        return;
      }
      pendingSeekRef.current = { ms: targetMs, autoplay: false };
      void navigate({
        route: "sessions",
        sessionId: hit.session_id,
        query: filtersToQueryParams(filters),
      });
    },
    [activeSessionId, filters, navigate, seekToMs],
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
    setRerunCorrectConfirmOpen(false);
    try {
      await rerunSessionStage(detail.session_id, "correct");
      notify.success("已将「重跑音频精校」加入后台处理队列");
      await reloadActiveSession();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "提交音频精校任务失败");
    }
  }, [detail, reloadActiveSession]);

  const handleRerunSummarize = useCallback(async () => {
    if (!detail) return;
    try {
      await rerunSessionStage(detail.session_id, "summarize");
      notify.success("已将「重跑 AI 摘要」加入后台处理队列");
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
        onUndeduplicate={detail?.duplicate_of_session_id ? () => void handleUndeduplicate() : undefined}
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
      {/* Hidden shared HTMLAudioElement for both Desktop WaveformPlayer and Mobile MiniPlayer */}
      <audio
        ref={audioRef}
        preload="metadata"
        onLoadedMetadata={(e) => {
          const el = e.currentTarget;
          if (Number.isFinite(el.duration) && el.duration > 0) {
            setAudioDurationMs(Math.round(el.duration * 1000));
          }
          if (pendingSeekRef.current) {
            const pending = pendingSeekRef.current;
            pendingSeekRef.current = null;
            try {
              el.currentTime = pending.ms / 1000;
            } catch {
              // Ignore stubbed element errors.
            }
            setCurrentMs(pending.ms);
            syncHighlightFromMs(pending.ms);
            if (pending.autoplay) {
              void el.play().catch(() => {});
            }
          }
        }}
        onTimeUpdate={(e) => {
          const ms = Math.round(e.currentTarget.currentTime * 1000);
          setCurrentMs(ms);
          syncHighlightFromMs(ms);
        }}
        onPlay={() => setPlaying(true)}
        onPause={() => setPlaying(false)}
        onEnded={() => setPlaying(false)}
        onError={() => {
          if (!audioUrl || audioRetriedRef.current) return;
          audioRetriedRef.current = true;
          // Renew HttpOnly audio session cookie once on transient auth expiry.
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
        filters={filters}
        foldCounts={foldCounts}
        speakers={speakersDirectory}
        availableTags={availableTags}
        availableApps={availableApps}
        onClose={() => setRailFilterOpen(false)}
        onChangeFilters={updateFilters}
        onResetFilters={resetFilters}
      />

      {/* Mobile List View (when on mobile & no sessionId selected) */}
      {isMobile && !sessionId ? (
        <MobileListView
          sessions={sessions}
          searchHits={searchHits}
          searchMode={searchMode}
          loadingList={loadingList}
          loadingMore={loadingMore}
          hasMore={hasMore}
          filters={filters}
          onOpenFilterDrawer={() => setRailFilterOpen(true)}
          onChangeFilters={updateFilters}
          onResetFilters={resetFilters}
          onClearSearch={clearSearch}
          onSelectSession={handleSelectSession}
          onOpenSearchHit={handleOpenSearchHit}
          onLoadMore={() => void handleLoadMore()}
        />
      ) : null}

      {/* Mobile Full-Screen Detail View (hides floating Liquid Glass nav) */}
      {isMobile && sessionId && detail ? (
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
          durationMs={audioDurationMs || detail.duration_ms}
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
          onOpenDrafts={() => void navigate({ route: "drafts" })}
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
      ) : null}

      {/* Desktop Option D Workbench */}
      <div className="hidden md:block">
        {detail ? (
          <div className="sess-desktop-wrap" data-testid="desktop-session-workbench">
            <SessionHeader
              detail={detail}
              onEdit={() => setEditDialogOpen(true)}
              onOpenDrafts={() => void navigate({ route: "drafts" })}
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
              selectedAsset={selectedAsset}
              onSelectAsset={(id) => setSelectedAssetId(id)}
              playing={playing}
              currentMs={currentMs}
              durationMs={audioDurationMs || detail.duration_ms}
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
                    updateFilters({ tag });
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
              {searchMode
                ? "未找到匹配的语音记忆"
                : "你的语音记忆库已就绪"}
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
