import {
  AlertTriangle,
  ChevronDown,
  ChevronLeft,
  GitCompareArrows,
  Layers,
  MoreHorizontal,
  Pause,
  Play,
  SlidersHorizontal,
  X,
} from "lucide-react";
import { useRef, useState } from "react";
import { Badge, Button, DropdownMenu } from "@/components/ui";
import type { SessionSummary, SpeakerDirectoryItem } from "@/lib/types";
import { HighlightText, SourceTypeIcon } from "./HighlightText";
import { buildOverflowMenuItems } from "./SessionHeader";
import { buildActiveFilterChips } from "./SessionRailSlot";
import { TranscriptStream } from "./TranscriptStream";
import type {
  RawTranscriptSource,
  SearchHit,
  SessionDetailFull,
  SessionFilters,
  TrackViewMode,
  TranscriptEntryFull,
} from "./types";
import {
  countActiveFilters,
  dateBucketLabel,
  formatMMSS,
  formatSpeedLabel,
  formatTimeRange,
  formatUtteranceClock,
  getTodayDateKey,
  getYesterdayDateKey,
  labelMatchType,
  labelSourceApp,
  labelSourceType,
  labelSpeaker,
  totalRefinementCount,
} from "./utils";

export interface MobileListViewProps {
  sessions: readonly SessionSummary[];
  searchHits: readonly SearchHit[];
  searchMode: boolean;
  loadingList: boolean;
  loadingMore: boolean;
  hasMore: boolean;
  filters: SessionFilters;
  speakers?: readonly SpeakerDirectoryItem[];
  onOpenFilterDrawer: () => void;
  onChangeFilters: (patch: Partial<SessionFilters>) => void;
  onResetFilters: () => void;
  onClearSearch: () => void;
  onSelectSession: (sessionId: string) => void;
  onOpenSearchHit: (hit: SearchHit) => void;
  onLoadMore: () => void;
}

export function MobileListView({
  sessions,
  searchHits,
  searchMode,
  loadingList,
  loadingMore,
  hasMore,
  filters,
  speakers = [],
  onOpenFilterDrawer,
  onChangeFilters,
  onResetFilters,
  onClearSearch,
  onSelectSession,
  onOpenSearchHit,
  onLoadMore,
}: MobileListViewProps) {
  const today = getTodayDateKey();
  const yesterday = getYesterdayDateKey();
  const activeCount = countActiveFilters(filters, searchMode);
  const chips = buildActiveFilterChips(filters, searchMode, speakers);
  const hasRangeFilter = Boolean(!filters.date && (filters.from || filters.to || filters.granularity));

  const grouped: Array<{ label: string; items: SessionSummary[] }> = [];
  for (const s of sessions) {
    const label = dateBucketLabel(s.started_at);
    const last = grouped[grouped.length - 1];
    if (last && last.label === label) {
      last.items.push(s);
    } else {
      grouped.push({ label, items: [s] });
    }
  }

  return (
    <div className="sess-mob-list-wrap md:hidden" data-testid="mobile-sessions-list">
      {/* Quick Date Strip + Filter Drawer Trigger */}
      <div className="mb-2 flex items-center gap-1.5 overflow-x-auto pb-0.5">
        <button
          type="button"
          aria-pressed={filters.date === "" && !hasRangeFilter}
          onClick={() => onChangeFilters({ date: "", from: "", to: "", granularity: "" })}
          className={
            filters.date === "" && !hasRangeFilter
              ? "h-7 shrink-0 rounded-md border border-[var(--color-accent)] bg-[var(--color-accent)] px-2.5 text-xs font-semibold text-white cursor-pointer"
              : "h-7 shrink-0 rounded-md border border-transparent bg-[var(--color-rail)] px-2.5 text-xs font-medium text-[var(--color-text-secondary)] cursor-pointer"
          }
        >
          全部
        </button>
        <button
          type="button"
          aria-pressed={filters.date === today}
          onClick={() => onChangeFilters({ date: today, from: "", to: "", granularity: "" })}
          className={
            filters.date === today
              ? "h-7 shrink-0 rounded-md border border-[var(--color-accent)] bg-[var(--color-accent)] px-2.5 text-xs font-semibold text-white cursor-pointer"
              : "h-7 shrink-0 rounded-md border border-transparent bg-[var(--color-rail)] px-2.5 text-xs font-medium text-[var(--color-text-secondary)] cursor-pointer"
          }
        >
          今天
        </button>
        <button
          type="button"
          aria-pressed={filters.date === yesterday}
          onClick={() => onChangeFilters({ date: yesterday, from: "", to: "", granularity: "" })}
          className={
            filters.date === yesterday
              ? "h-7 shrink-0 rounded-md border border-[var(--color-accent)] bg-[var(--color-accent)] px-2.5 text-xs font-semibold text-white cursor-pointer"
              : "h-7 shrink-0 rounded-md border border-transparent bg-[var(--color-rail)] px-2.5 text-xs font-medium text-[var(--color-text-secondary)] cursor-pointer"
          }
        >
          昨天
        </button>
        <button
          type="button"
          onClick={onOpenFilterDrawer}
          className={
            activeCount > 0
              ? "inline-flex h-7 shrink-0 items-center gap-1 rounded-md border border-[var(--color-accent)] bg-[var(--color-accent-soft)] px-2.5 text-xs font-semibold text-[var(--color-text)] cursor-pointer"
              : "inline-flex h-7 shrink-0 items-center gap-1 rounded-md border border-transparent bg-[var(--color-rail)] px-2.5 text-xs font-medium text-[var(--color-text-secondary)] cursor-pointer"
          }
        >
          <SlidersHorizontal size={12} aria-hidden="true" />
          <span>筛选{activeCount > 0 ? ` (${activeCount})` : ""}</span>
        </button>
      </div>

      {/* Active Chips */}
      {chips.length > 0 ? (
        <div className="sess-active-chips">
          {chips.map((chip) => (
            <button
              key={chip.key}
              type="button"
              onClick={() => {
                if (chip.key === "range") {
                  onChangeFilters({ from: "", to: "", granularity: "" });
                } else if (
                  chip.key === "include_noise" ||
                  chip.key === "include_duplicates" ||
                  chip.key === "include_not_participated"
                ) {
                  onChangeFilters({ [chip.key]: false });
                } else {
                  onChangeFilters({ [chip.key]: "" });
                }
              }}
              className="sess-filter-chip"
            >
              <span>{chip.label}</span>
              <X size={11} aria-hidden="true" />
            </button>
          ))}
          <button
            type="button"
            onClick={onResetFilters}
            className="sess-filter-chip-clear"
          >
            清空
          </button>
        </div>
      ) : null}

      {/* Search Hits or Grouped Session Cards */}
      {searchMode ? (
        <div>
          <div className="sess-search-mode-bar">
            <span>
              命中 <strong className="tabular-nums text-[var(--color-text)]">{searchHits.length}</strong> 条
            </span>
            <button type="button" onClick={onClearSearch} className="sess-link-btn">
              返回全部
            </button>
          </div>
          {loadingList ? (
            <div className="py-8 text-center text-xs text-[var(--color-text-muted)]">
              正在检索记忆…
            </div>
          ) : searchHits.length === 0 ? (
            <div className="py-8 text-center text-xs text-[var(--color-text-muted)]">
              未找到匹配片段
            </div>
          ) : (
            searchHits.map((hit, idx) => (
              <button
                key={`${hit.session_id}-${hit.segment_seq ?? idx}-${hit.start_ms}`}
                type="button"
                onClick={() => onOpenSearchHit(hit)}
                className="sess-mob-card"
              >
                <div className="flex items-center justify-between gap-2">
                  <span className="min-w-0 truncate text-[14px] font-semibold text-[var(--color-text)]">
                    {hit.title || "未命名会话"}
                  </span>
                  <Badge tone="neutral" className="shrink-0 text-[11px]">
                    {labelMatchType(hit.match_type)}
                  </Badge>
                </div>
                <div className="sess-rail-item-meta tabular-nums">
                  <span>{labelSpeaker(hit.speaker, hit.speaker_label)}</span>
                  <span>·</span>
                  <span>
                    {dateBucketLabel(hit.started_at)}{" "}
                    {formatUtteranceClock(hit.started_at, hit.start_ms, hit.start_at)}
                  </span>
                </div>
                <div className="sess-rail-item-snippet">
                  <HighlightText text={hit.snippet} query={filters.q} />
                </div>
              </button>
            ))
          )}
        </div>
      ) : loadingList && sessions.length === 0 ? (
        <div className="py-8 text-center text-xs text-[var(--color-text-muted)]">
          正在加载会话记忆…
        </div>
      ) : grouped.length === 0 ? (
        <div className="rounded-[var(--radius-lg)] border border-dashed border-[var(--color-border)] bg-[var(--color-surface-wash)] px-4 py-8 text-center text-xs text-[var(--color-text-muted)]">
          {activeCount > 0 ? "当前筛选条件下暂无会话" : "暂无会话记忆"}
        </div>
      ) : (
        <>
          {grouped.map((group) => (
            <div key={group.label}>
              <div className="px-0.5 pt-2.5 pb-1.5 text-[11px] font-semibold text-[var(--color-text-muted)] first:pt-0.5">
                {group.label}
              </div>
              {group.items.map((item) => {
                const appLabel = labelSourceApp(item.source_app);
                return (
                  <button
                    key={item.session_id}
                    type="button"
                    onClick={() => onSelectSession(item.session_id)}
                    className="sess-mob-card"
                  >
                    <div className="min-w-0 truncate text-[14.5px] font-semibold leading-[1.35] text-[var(--color-text)]">
                      {item.title || "未命名会话"}
                    </div>
                    <div className="sess-rail-item-meta tabular-nums">
                      <SourceTypeIcon sourceType={item.source_type} size={12} />
                      <span>{formatTimeRange(item.started_at, item.ended_at)}</span>
                      <span>·</span>
                      <span>{formatMMSS(item.duration_ms)}</span>
                      <span>·</span>
                      <span className="truncate">
                        {appLabel || labelSourceType(item.source_type)}
                      </span>
                    </div>
                    {item.summary_preview ? (
                      <div className="line-clamp-2 text-[12.5px] leading-[1.5] text-[var(--color-text-secondary)]">
                        {item.summary_preview}
                      </div>
                    ) : null}
                  </button>
                );
              })}
            </div>
          ))}
          {hasMore ? (
            <div className="pt-2">
              <Button
                variant="secondary"
                size="sm"
                disabled={loadingMore}
                onClick={onLoadMore}
                className="w-full"
              >
                {loadingMore ? "加载中…" : "加载更多会话"}
              </Button>
            </div>
          ) : null}
        </>
      )}
    </div>
  );
}

export interface MobileDetailViewProps {
  detail: SessionDetailFull;
  entries: readonly TranscriptEntryFull[];
  rawSources: Record<string, RawTranscriptSource>;
  transcriptVersion: string;
  startedAt: string;
  page: number;
  totalPages: number;
  loadingTranscript: boolean;
  dualTrack: boolean;
  audioPlayable: boolean;
  playing: boolean;
  currentMs: number;
  durationMs: number;
  speed: number;
  trackView: TrackViewMode;
  searchQuery: string;
  highlightSeq: number | null;
  locateNonce: number;
  showAllDiffs: boolean;
  onBack: () => void;
  onOpenDrafts: () => void;
  onRefresh: () => void;
  onRerunCorrect: () => void;
  onRerunSummarize: () => void;
  onRestoreRaw: () => void;
  onDelete: () => void;
  onTogglePlay: () => void;
  onSkipSeconds: (deltaSec: number) => void;
  onSeekMs: (ms: number, seq?: number | null) => void;
  onCycleSpeed: () => void;
  onCycleTrackView: () => void;
  onToggleShowAllDiffs: () => void;
  onChangePage: (page: number) => void;
  onMutated: () => Promise<void>;
  onOpenDuplicate: (sessionId: string) => void;
}

export function MobileDetailView({
  detail,
  entries,
  rawSources,
  transcriptVersion,
  startedAt,
  page,
  totalPages,
  loadingTranscript,
  dualTrack,
  audioPlayable,
  playing,
  currentMs,
  durationMs,
  speed,
  trackView,
  searchQuery,
  highlightSeq,
  locateNonce,
  showAllDiffs,
  onBack,
  onOpenDrafts,
  onRefresh,
  onRerunCorrect,
  onRerunSummarize,
  onRestoreRaw,
  onDelete,
  onTogglePlay,
  onSkipSeconds,
  onSeekMs,
  onCycleSpeed,
  onCycleTrackView,
  onToggleShowAllDiffs,
  onChangePage,
  onMutated,
  onOpenDuplicate,
}: MobileDetailViewProps) {
  const [summaryOpen, setSummaryOpen] = useState(true);
  const [opsOpen, setOpsOpen] = useState(false);
  const scrubRef = useRef<HTMLDivElement | null>(null);
  const draggingRef = useRef(false);

  const safeDur = Math.max(1, durationMs || detail.duration_ms || 1);
  const pct = Math.max(0, Math.min(100, (currentMs / safeDur) * 100));
  const refTotal = totalRefinementCount(detail.refinement_summary);
  const echoCount =
    detail.echo_detected && (detail.echo_segments_removed ?? 0) > 0
      ? detail.echo_segments_removed ?? 0
      : 0;
  const dups = detail.duplicate_sessions ?? [];
  const hasOps = refTotal > 0 || echoCount > 0 || dups.length > 0;

  const menuItems = buildOverflowMenuItems(detail, {
    onRefresh,
    onRerunCorrect,
    onRerunSummarize,
    onRestoreRaw,
    onDelete,
  });

  const trackLabel = !dualTrack
    ? "单轨"
    : trackView === "left"
      ? "仅我"
      : trackView === "right"
        ? "仅远端"
        : "双轨";

  function handleScrubPointer(clientX: number) {
    const el = scrubRef.current;
    if (!el) return;
    const rect = el.getBoundingClientRect();
    const ratio = Math.max(0, Math.min(1, (clientX - rect.left) / Math.max(1, rect.width)));
    onSeekMs(Math.round(ratio * safeDur));
  }

  return (
    <div className="sess-mob-detail-shell md:hidden" data-testid="mobile-session-detail">
      {/* 52px Mobile Detail Header with ← 记忆 return button */}
      <header className="flex h-[52px] shrink-0 items-center justify-between gap-2 border-b border-[var(--color-separator)] bg-[var(--color-canvas)] px-2.5">
        <button
          type="button"
          onClick={onBack}
          data-testid="mobile-back-btn"
          className="inline-flex h-9 items-center gap-0.5 rounded-[var(--radius-sm)] border-0 bg-transparent px-1.5 text-[14px] font-medium text-[var(--color-text)] hover:bg-[var(--color-surface-hover)] cursor-pointer"
        >
          <ChevronLeft size={18} aria-hidden="true" />
          <span>记忆</span>
        </button>

        <div className="flex shrink-0 items-center gap-1.5">
          {detail.pending_drafts_count > 0 ? (
            <button
              type="button"
              onClick={onOpenDrafts}
              className="tabular-nums inline-flex h-6 items-center rounded-md border border-[var(--color-live-border)] bg-[var(--color-live-soft)] px-2 text-xs font-semibold text-[var(--color-live)] cursor-pointer"
            >
              待审 {detail.pending_drafts_count}
            </button>
          ) : null}
          <DropdownMenu
            aria-label="更多操作"
            triggerClassName="h-9 w-9 text-[var(--color-text-secondary)] hover:bg-[var(--color-surface-hover)]"
            trigger={<MoreHorizontal size={18} />}
            items={menuItems}
          />
        </div>
      </header>

      {/* Scrollable Reading Area */}
      <div className="heard-scroll min-h-0 flex-1 overflow-y-auto px-4 pt-3.5 pb-32">
        <h1 className="m-0 text-[18px] font-semibold leading-[1.35] tracking-[-0.015em] text-[var(--color-text)]">
          {detail.title || "未命名会话"}
        </h1>
        <div className="tabular-nums mt-1.5 flex flex-wrap items-center gap-1.5 text-xs text-[var(--color-text-secondary)]">
          <span>
            {dateBucketLabel(detail.started_at)} {formatTimeRange(detail.started_at, detail.ended_at)}
          </span>
          <span className="text-[var(--color-border-strong)]">·</span>
          <span>{formatMMSS(detail.duration_ms)}</span>
          <span className="text-[var(--color-border-strong)]">·</span>
          <span>{labelSourceType(detail.source_type)}</span>
        </div>

        {/* Compact Collapsible Processing Strip on Mobile */}
        {hasOps ? (
          <div className="mt-3 rounded-[var(--radius-md)] border border-[var(--color-separator)] bg-[var(--color-surface-wash)]">
            <button
              type="button"
              aria-expanded={opsOpen}
              onClick={() => setOpsOpen((v) => !v)}
              className="flex w-full items-center justify-between gap-2 border-0 bg-transparent px-3 py-2 text-left text-xs text-[var(--color-text-secondary)] cursor-pointer"
            >
              <span className="flex flex-wrap items-center gap-2 tabular-nums">
                {refTotal > 0 ? (
                  <span className="inline-flex items-center gap-1">
                    <GitCompareArrows size={12} /> 精校 {refTotal}
                  </span>
                ) : null}
                {echoCount > 0 ? (
                  <span className="inline-flex items-center gap-1 text-[var(--color-warn)]">
                    <AlertTriangle size={12} /> 回声去重 {echoCount}
                  </span>
                ) : null}
                {dups.length > 0 ? (
                  <span className="inline-flex items-center gap-1">
                    <Layers size={12} /> 副本 {dups.length}
                  </span>
                ) : null}
              </span>
              <ChevronDown
                size={13}
                className={opsOpen ? "rotate-180 transition-transform" : "transition-transform"}
              />
            </button>
            {opsOpen ? (
              <div className="flex flex-col gap-2 border-t border-[var(--color-separator)] px-3 py-2.5 text-xs text-[var(--color-text-secondary)]">
                {echoCount > 0 ? (
                  <div className="text-[var(--color-warn)]">
                    检测到外放回声，已自动去重 {echoCount} 条台词。
                  </div>
                ) : null}
                {dups.map((dup) => (
                  <div
                    key={dup.session_id}
                    className="flex items-center justify-between gap-2 rounded border border-[var(--color-separator)] bg-white px-2.5 py-1.5"
                  >
                    <span className="min-w-0 truncate font-medium text-[var(--color-text)]">
                      {dup.title || "副本会话"}
                    </span>
                    <button
                      type="button"
                      onClick={() => onOpenDuplicate(dup.session_id)}
                      className="sess-link-btn text-xs"
                    >
                      查看原稿
                    </button>
                  </div>
                ))}
              </div>
            ) : null}
          </div>
        ) : null}

        {/* Collapsible AI Summary & Takeaways Card */}
        <section className="mt-3 rounded-[var(--radius-lg)] border border-[var(--color-separator)] bg-[var(--color-surface-wash)] px-3.5 py-3">
          <div className="mb-1.5 flex items-center justify-between gap-2 text-xs font-semibold text-[var(--color-text-muted)]">
            <span>AI 摘要与要点</span>
            <button
              type="button"
              onClick={() => setSummaryOpen((v) => !v)}
              className="border-0 bg-transparent px-1 py-0.5 text-xs font-medium text-[var(--color-text-secondary)] cursor-pointer"
            >
              {summaryOpen ? "收起" : "展开"}
            </button>
          </div>
          {summaryOpen ? (
            <>
              <p className="m-0 text-[13.5px] leading-[1.65] text-[var(--color-text)]">
                {detail.summary || "暂无 AI 摘要"}
              </p>
              {(detail.key_conclusions?.length ?? 0) > 0 ? (
                <ul className="m-0 mt-2 flex list-disc flex-col gap-1 pl-4 text-[12.5px] leading-[1.55] text-[var(--color-text-secondary)]">
                  {detail.key_conclusions.slice(0, 3).map((item, idx) => (
                    <li key={idx}>{item}</li>
                  ))}
                </ul>
              ) : null}
            </>
          ) : (
            <p className="m-0 truncate text-[13px] text-[var(--color-text-secondary)]">
              {detail.summary || "暂无 AI 摘要"}
            </p>
          )}
        </section>

        {/* Transcript Stream */}
        <div className="mt-4">
          <TranscriptStream
            detail={detail}
            entries={entries}
            rawSources={rawSources}
            transcriptVersion={transcriptVersion}
            startedAt={startedAt}
            page={page}
            totalPages={totalPages}
            loading={loadingTranscript}
            dualTrack={dualTrack}
            searchQuery={searchQuery}
            highlightSeq={highlightSeq}
            locateNonce={locateNonce}
            showAllDiffs={showAllDiffs}
            isMobile
            onToggleShowAllDiffs={onToggleShowAllDiffs}
            onSeekMs={onSeekMs}
            onChangePage={onChangePage}
            onMutated={onMutated}
          />
        </div>
      </div>

      {/* Bottom Veil + Docked Dark Mini Player (Zero overlap with hidden Liquid Glass Nav) */}
      {audioPlayable ? (
        <>
          <div className="sess-mob-player-veil" aria-hidden="true" />
          <div className="sess-mob-mini-wrap">
            <div
              className="sess-mob-mini-player"
              role="region"
              aria-label="移动端迷你播放器"
              data-testid="mobile-mini-player"
            >
              <div className="flex items-center justify-between gap-2">
                <div className="flex items-center gap-1.5">
                  <button
                    type="button"
                    onClick={onTogglePlay}
                    aria-label={playing ? "暂停播放" : "播放音频"}
                    className="inline-flex h-8 w-8 items-center justify-center rounded-full border-0 bg-white text-[#111318] cursor-pointer"
                  >
                    {playing ? <Pause size={14} /> : <Play size={14} />}
                  </button>
                  <button
                    type="button"
                    onClick={() => onSkipSeconds(-10)}
                    className="tabular-nums h-7 rounded-full border-0 bg-transparent px-2 text-xs font-medium text-white/75 hover:bg-white/10 hover:text-white cursor-pointer"
                  >
                    -10s
                  </button>
                  <button
                    type="button"
                    onClick={() => onSkipSeconds(10)}
                    className="tabular-nums h-7 rounded-full border-0 bg-transparent px-2 text-xs font-medium text-white/75 hover:bg-white/10 hover:text-white cursor-pointer"
                  >
                    +10s
                  </button>
                </div>
                <div className="flex items-center gap-1.5">
                  <button
                    type="button"
                    onClick={onCycleSpeed}
                    className="tabular-nums h-6 rounded-full border border-white/15 bg-white/10 px-2.5 text-[11.5px] font-medium text-white cursor-pointer"
                  >
                    {formatSpeedLabel(speed)}
                  </button>
                  {dualTrack ? (
                    <button
                      type="button"
                      onClick={onCycleTrackView}
                      className="h-6 rounded-full border border-white/15 bg-white/10 px-2.5 text-[11.5px] font-medium text-white cursor-pointer"
                    >
                      {trackLabel}
                    </button>
                  ) : null}
                </div>
              </div>

              <div className="flex items-center gap-2">
                <span className="font-mono-code tabular-nums text-[11px] text-white/65">
                  {formatMMSS(currentMs)}
                </span>
                <div
                  ref={scrubRef}
                  role="slider"
                  tabIndex={0}
                  aria-label="移动端音频进度条"
                  aria-valuemin={0}
                  aria-valuemax={safeDur}
                  aria-valuenow={Math.round(currentMs)}
                  data-testid="mobile-scrub-bar"
                  onPointerDown={(e) => {
                    draggingRef.current = true;
                    if (e.currentTarget.setPointerCapture) {
                      try {
                        e.currentTarget.setPointerCapture(e.pointerId);
                      } catch {
                        // Synthetic events may lack active pointer capture state.
                      }
                    }
                    handleScrubPointer(e.clientX);
                  }}
                  onPointerMove={(e) => {
                    if (!draggingRef.current) return;
                    handleScrubPointer(e.clientX);
                  }}
                  onPointerUp={(e) => {
                    draggingRef.current = false;
                    if (e.currentTarget.releasePointerCapture) {
                      try {
                        e.currentTarget.releasePointerCapture(e.pointerId);
                      } catch {
                        // Ignore capture release mismatch.
                      }
                    }
                  }}
                  onPointerCancel={() => {
                    draggingRef.current = false;
                  }}
                  onKeyDown={(e) => {
                    if (e.key === "ArrowLeft") {
                      e.preventDefault();
                      onSkipSeconds(-5);
                    } else if (e.key === "ArrowRight") {
                      e.preventDefault();
                      onSkipSeconds(5);
                    }
                  }}
                  className="sess-mob-scrub-track"
                >
                  <div className="sess-mob-scrub-rail">
                    <div
                      className="sess-mob-scrub-fill"
                      style={{ width: `${pct.toFixed(1)}%` }}
                    >
                      <span className="sess-mob-scrub-thumb" />
                    </div>
                  </div>
                </div>
                <span className="font-mono-code tabular-nums text-[11px] text-white/65">
                  {formatMMSS(safeDur)}
                </span>
              </div>
            </div>
          </div>
        </>
      ) : null}
    </div>
  );
}

export function MobileDetailStatusView({
  loading,
  error,
  onBack,
  onRetry,
}: {
  loading: boolean;
  error: string;
  onBack: () => void;
  onRetry: () => void;
}) {
  return (
    <div className="sess-mob-detail-shell md:hidden" data-testid="mobile-detail-status">
      <header className="flex h-[52px] shrink-0 items-center justify-between gap-2 border-b border-[var(--color-separator)] bg-[var(--color-canvas)] px-2.5">
        <button
          type="button"
          onClick={onBack}
          data-testid="mobile-back-btn"
          className="inline-flex h-9 items-center gap-0.5 rounded-[var(--radius-sm)] border-0 bg-transparent px-1.5 text-[14px] font-medium text-[var(--color-text)] hover:bg-[var(--color-surface-hover)] cursor-pointer"
        >
          <ChevronLeft size={18} aria-hidden="true" />
          <span>记忆</span>
        </button>
      </header>
      <div className="flex flex-1 flex-col items-center justify-center gap-3 px-6 text-center">
        {loading ? (
          <div className="text-sm text-[var(--color-text-muted)]">正在加载会话详情…</div>
        ) : (
          <>
            <div className="text-sm font-medium text-[var(--color-text)]">无法加载该会话</div>
            <div className="text-xs leading-relaxed text-[var(--color-text-secondary)]">
              {error || "会话可能已被删除或网络暂时不可用。"}
            </div>
            <div className="mt-1 flex items-center gap-2">
              <Button variant="secondary" size="sm" onClick={onBack}>
                返回列表
              </Button>
              <Button variant="primary" size="sm" onClick={onRetry}>
                重试
              </Button>
            </div>
          </>
        )}
      </div>
    </div>
  );
}
