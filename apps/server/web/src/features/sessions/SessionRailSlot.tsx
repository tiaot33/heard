import { Calendar, X } from "lucide-react";
import { Badge, Button } from "@/components/ui";
import { cn } from "@/lib/cn";
import type { SessionSummary, SpeakerDirectoryItem } from "@/lib/types";
import { HighlightText, SourceTypeIcon } from "./HighlightText";
import { RailProcessingCard } from "./RailProcessingCard";
import type { SearchHit, SessionDetailFull, SessionFilters } from "./types";
import {
  countActiveFilters,
  dateBucketLabel,
  formatMMSS,
  formatRangeFilterLabel,
  formatShortClock,
  formatUtteranceClock,
  getTodayDateKey,
  getYesterdayDateKey,
  labelKind,
  labelMatchType,
  labelSourceApp,
  labelSourceAppFilter,
  labelSourceType,
  labelSpeaker,
} from "./utils";

export interface SessionRailSlotProps {
  sessions: readonly SessionSummary[];
  searchHits: readonly SearchHit[];
  searchMode: boolean;
  loadingList: boolean;
  loadingMore: boolean;
  hasMore: boolean;
  selectedSessionId: string;
  highlightSeq: number | null;
  filters: SessionFilters;
  speakers?: readonly SpeakerDirectoryItem[];
  filterOpen: boolean;
  activeDetail: SessionDetailFull | null;
  railOpsOpen: boolean;
  showAllDiffs: boolean;
  onToggleFilterOpen: () => void;
  onChangeFilters: (patch: Partial<SessionFilters>) => void;
  onResetFilters: () => void;
  onClearSearch: () => void;
  onSelectSession: (sessionId: string) => void;
  onOpenSearchHit: (hit: SearchHit) => void;
  onLoadMore: () => void;
  onToggleRailOps: () => void;
  onToggleShowAllDiffs: () => void;
  onOpenDuplicate: (sessionId: string) => void;
  onUndeduplicate?: () => void;
}

export type FilterChipKey = keyof SessionFilters | "range";

export function buildActiveFilterChips(
  filters: SessionFilters,
  searchMode = Boolean(filters.q.trim()),
  speakers: readonly SpeakerDirectoryItem[] = [],
): Array<{ key: FilterChipKey; label: string }> {
  const chips: Array<{ key: FilterChipKey; label: string }> = [];
  if (filters.kind) chips.push({ key: "kind", label: labelKind(filters.kind) });
  if (filters.source_type) {
    chips.push({ key: "source_type", label: labelSourceType(filters.source_type) });
  }
  if (filters.source_app) {
    chips.push({
      key: "source_app",
      label: labelSourceAppFilter(filters.source_app) || filters.source_app,
    });
  }
  if (filters.speaker) {
    const matched = speakers.find(
      (s) => s.speaker_id === filters.speaker || s.display_name === filters.speaker,
    );
    const spDisplay = matched?.display_name || filters.speaker;
    chips.push({ key: "speaker", label: `说话人: ${spDisplay}` });
  }
  if (!searchMode && filters.tag) {
    chips.push({ key: "tag", label: `#${filters.tag}` });
  }
  if (filters.date) {
    chips.push({ key: "date", label: filters.date });
  } else if (filters.from || filters.to || filters.granularity) {
    const rangeLabel = formatRangeFilterLabel(filters);
    if (rangeLabel) {
      chips.push({ key: "range", label: rangeLabel });
    }
  }
  if (filters.include_noise) chips.push({ key: "include_noise", label: "含杂音" });
  if (filters.include_duplicates) chips.push({ key: "include_duplicates", label: "含副本" });
  if (!searchMode && filters.include_not_participated) {
    chips.push({ key: "include_not_participated", label: "含未参与" });
  }
  return chips;
}

export function SessionRailSlot({
  sessions,
  searchHits,
  searchMode,
  loadingList,
  loadingMore,
  hasMore,
  selectedSessionId,
  highlightSeq,
  filters,
  speakers = [],
  filterOpen,
  activeDetail,
  railOpsOpen,
  showAllDiffs,
  onToggleFilterOpen,
  onChangeFilters,
  onResetFilters,
  onClearSearch,
  onSelectSession,
  onOpenSearchHit,
  onLoadMore,
  onToggleRailOps,
  onToggleShowAllDiffs,
  onOpenDuplicate,
  onUndeduplicate,
}: SessionRailSlotProps) {
  const today = getTodayDateKey();
  const yesterday = getYesterdayDateKey();
  const activeCount = countActiveFilters(filters, searchMode);
  const chips = buildActiveFilterChips(filters, searchMode, speakers);
  const hasRangeFilter = Boolean(!filters.date && (filters.from || filters.to || filters.granularity));
  const deferredNote =
    searchMode && (filters.tag || filters.include_not_participated)
      ? "标签与「我未参与」筛选仅在浏览列表时生效"
      : "";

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
    <div className="sess-rail-root" data-testid="sessions-rail-slot">
      {/* Quick Date Timeline Strip */}
      <div className="sess-date-strip" role="group" aria-label="快捷时间筛选">
        <button
          type="button"
          aria-pressed={filters.date === "" && !hasRangeFilter}
          onClick={() => onChangeFilters({ date: "", from: "", to: "", granularity: "" })}
          className="sess-date-pill"
        >
          全部
        </button>
        <button
          type="button"
          aria-pressed={filters.date === today}
          onClick={() => onChangeFilters({ date: today, from: "", to: "", granularity: "" })}
          className="sess-date-pill"
        >
          今天
        </button>
        <button
          type="button"
          aria-pressed={filters.date === yesterday}
          onClick={() => onChangeFilters({ date: yesterday, from: "", to: "", granularity: "" })}
          className="sess-date-pill"
        >
          昨天
        </button>
        <button
          type="button"
          data-sess-filter-trigger="true"
          aria-expanded={filterOpen}
          aria-label="展开高级筛选"
          title="展开高级筛选"
          onClick={onToggleFilterOpen}
          className="sess-date-pill ml-auto px-2"
        >
          <Calendar size={12} aria-hidden="true" />
          {activeCount > 0 ? <span className="sess-filter-dot" /> : null}
        </button>
      </div>

      {/* Active Filter Chips */}
      {chips.length > 0 ? (
        <div className="sess-active-chips" data-testid="rail-active-chips">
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

      {/* Deferred mode-specific filter hint (honest API contract alignment) */}
      {deferredNote ? (
        <div
          className="mb-2 rounded-[var(--radius-sm)] border border-[var(--color-separator)] bg-white/75 px-2 py-1 text-[11px] text-[var(--color-text-muted)]"
          data-testid="rail-deferred-filter-hint"
        >
          {deferredNote}
        </div>
      ) : null}

      {/* Main List: Mutually Exclusive Search Hits vs Timeline */}
      <div className="sess-rail-list-wrap">
        {searchMode ? (
          <div data-testid="rail-search-results">
            <div className="sess-search-mode-bar">
              <span>
                命中 <strong className="tabular-nums text-[var(--color-text)]">{searchHits.length}</strong> 条
              </span>
              <button type="button" onClick={onClearSearch} className="sess-link-btn">
                返回全部
              </button>
            </div>

            {loadingList ? (
              <div className="px-2 py-5 text-center text-xs text-[var(--color-text-muted)]">
                正在检索记忆…
              </div>
            ) : searchHits.length === 0 ? (
              <div className="rounded-[var(--radius-md)] border border-dashed border-[var(--color-border)] bg-white/55 px-3 py-5 text-center text-xs text-[var(--color-text-muted)]">
                未找到匹配片段
              </div>
            ) : (
              searchHits.map((hit, idx) => {
                const active =
                  hit.session_id === selectedSessionId &&
                  (hit.segment_seq === undefined || hit.segment_seq === highlightSeq);
                const clock = formatUtteranceClock(hit.started_at, hit.start_ms, hit.start_at);
                const spLabel = labelSpeaker(hit.speaker, hit.speaker_label);
                return (
                  <button
                    key={`${hit.session_id}-${hit.segment_seq ?? idx}-${hit.start_ms}`}
                    type="button"
                    data-active={active ? "true" : "false"}
                    onClick={() => onOpenSearchHit(hit)}
                    className="heard-rail-item"
                  >
                    <div className="sess-rail-item-top">
                      <span
                        className={cn(
                          "min-w-0 truncate text-[13px] text-[var(--color-text)]",
                          active ? "font-semibold" : "font-medium",
                        )}
                      >
                        {hit.title || "未命名会话"}
                      </span>
                      <Badge tone="neutral" className="h-[18px] shrink-0 px-1.5 text-[10.5px]">
                        {labelMatchType(hit.match_type)}
                      </Badge>
                    </div>
                    <div className="sess-rail-item-meta tabular-nums">
                      <span>{spLabel}</span>
                      <span>·</span>
                      <span>{dateBucketLabel(hit.started_at)} {clock}</span>
                    </div>
                    <div className="sess-rail-item-snippet">
                      <HighlightText text={hit.snippet} query={filters.q} />
                    </div>
                  </button>
                );
              })
            )}
          </div>
        ) : (
          <div data-testid="rail-timeline-list">
            {loadingList && sessions.length === 0 ? (
              <div className="px-2 py-5 text-center text-xs text-[var(--color-text-muted)]">
                正在加载会话…
              </div>
            ) : grouped.length === 0 ? (
              <div className="rounded-[var(--radius-md)] border border-dashed border-[var(--color-border)] bg-white/55 px-3 py-5 text-center text-xs leading-relaxed text-[var(--color-text-muted)]">
                {activeCount > 0
                  ? "当前筛选条件下暂无会话"
                  : "暂无会话记忆，点击下方「上传」导入音频"}
              </div>
            ) : (
              <>
                {grouped.map((group) => (
                  <div key={group.label}>
                    <div className="px-1 pt-2.5 pb-1 text-[11px] font-semibold text-[var(--color-text-muted)] first:pt-0.5">
                      {group.label}
                    </div>
                    {group.items.map((item) => {
                      const active = item.session_id === selectedSessionId;
                      const appLabel = labelSourceApp(item.source_app);
                      const hasPending =
                        active && (activeDetail?.pending_drafts_count ?? 0) > 0;
                      return (
                        <button
                          key={item.session_id}
                          type="button"
                          data-active={active ? "true" : "false"}
                          aria-current={active ? "page" : undefined}
                          onClick={() => onSelectSession(item.session_id)}
                          className="heard-rail-item"
                        >
                          <div className="sess-rail-item-top">
                            <span
                              className={cn(
                                "min-w-0 truncate text-[13px] text-[var(--color-text)]",
                                active ? "font-semibold" : "font-medium",
                              )}
                            >
                              {item.title || "未命名会话"}
                            </span>
                            {hasPending ? (
                              <span
                                className="h-1.5 w-1.5 shrink-0 rounded-full bg-[var(--color-live)]"
                                title="存在待审草稿"
                              />
                            ) : null}
                          </div>
                          <div className="sess-rail-item-meta tabular-nums">
                            <SourceTypeIcon sourceType={item.source_type} size={11} />
                            <span>{formatShortClock(item.started_at)}</span>
                            <span>·</span>
                            <span>{formatMMSS(item.duration_ms)}</span>
                            {appLabel ? (
                              <>
                                <span>·</span>
                                <span className="truncate">{appLabel}</span>
                              </>
                            ) : null}
                          </div>
                        </button>
                      );
                    })}
                  </div>
                ))}

                {hasMore ? (
                  <div className="pt-2">
                    <Button
                      variant="secondary"
                      size="xs"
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
        )}
      </div>

      {/* Prominent White Processing Card pinned right above Rail Footer */}
      <RailProcessingCard
        detail={activeDetail}
        open={railOpsOpen}
        onToggleOpen={onToggleRailOps}
        showAllDiffs={showAllDiffs}
        onToggleShowAllDiffs={onToggleShowAllDiffs}
        onOpenDuplicate={onOpenDuplicate}
        onUndeduplicate={onUndeduplicate}
      />
    </div>
  );
}
