import { ChevronDown, GitCompareArrows, Layers } from "lucide-react";
import type { SessionDetailFull } from "./types";
import { formatMMSS, labelSourceType, totalRefinementCount } from "./utils";

export interface RailProcessingCardProps {
  detail: SessionDetailFull | null;
  open: boolean;
  onToggleOpen: () => void;
  showAllDiffs: boolean;
  onToggleShowAllDiffs: () => void;
  onOpenDuplicate: (sessionId: string) => void;
  onUndeduplicate?: () => void;
}

export function RailProcessingCard({
  detail,
  open,
  onToggleOpen,
  showAllDiffs,
  onToggleShowAllDiffs,
  onOpenDuplicate,
  onUndeduplicate,
}: RailProcessingCardProps) {
  if (!detail) return null;

  const ref = detail.refinement_summary;
  const refTotal = totalRefinementCount(ref);
  const echoCount =
    detail.echo_detected && (detail.echo_segments_removed ?? 0) > 0
      ? detail.echo_segments_removed ?? 0
      : 0;
  const dups = detail.duplicate_sessions ?? [];
  const isDuplicateOf = Boolean(detail.duplicate_of_session_id);
  const hasAnyDiffCapability = Boolean(
    refTotal > 0 || detail.has_corrected_segments || detail.has_raw_transcript,
  );

  if (!refTotal && !echoCount && dups.length === 0 && !isDuplicateOf && !hasAnyDiffCapability) {
    return null;
  }

  return (
    <div className="sess-rail-ops-sticky" data-testid="rail-processing-card">
      <div className="sess-rail-ops-card" data-open={open ? "true" : "false"}>
        <button
          type="button"
          className="sess-rail-ops-head"
          aria-expanded={open}
          onClick={onToggleOpen}
          data-testid="rail-ops-toggle"
        >
          <span className="sess-rail-ops-title">
            <Layers size={13} aria-hidden="true" />
            <span>当前会话处理</span>
          </span>
          <span className="sess-rail-ops-toggle">
            <span>{open ? "收起" : "明细"}</span>
            <ChevronDown size={13} className="sess-rail-ops-chev" aria-hidden="true" />
          </span>
        </button>

        {refTotal > 0 || echoCount > 0 || dups.length > 0 || isDuplicateOf ? (
          <div className="sess-rail-ops-chips tabular-nums">
            {refTotal > 0 ? (
              <span className="sess-ops-chip" data-tone="ok">
                精校 {refTotal}
              </span>
            ) : null}
            {echoCount > 0 ? (
              <span className="sess-ops-chip" data-tone="warn">
                回声去重 {echoCount}
              </span>
            ) : null}
            {dups.length > 0 ? (
              <span className="sess-ops-chip" data-tone="neutral">
                副本 {dups.length}
              </span>
            ) : null}
            {isDuplicateOf ? (
              <span className="sess-ops-chip" data-tone="warn">
                已折叠副本
              </span>
            ) : null}
          </div>
        ) : null}

        <div className="sess-rail-ops-switch-row">
          <span className="inline-flex items-center gap-1.5">
            <GitCompareArrows size={12} aria-hidden="true" />
            <span>原文对比</span>
          </span>
          <button
            type="button"
            role="switch"
            aria-checked={showAllDiffs}
            aria-label="在正文中显示校对原文"
            data-testid="rail-ops-diff-switch"
            onClick={onToggleShowAllDiffs}
            className="sess-toggle-switch"
          />
        </div>

        {open ? (
          <div className="sess-rail-ops-body heard-scroll" data-testid="rail-ops-details">
            {refTotal > 0 && ref ? (
              <div className="sess-rail-ops-sub">
                <div className="sess-rail-ops-kicker">音频精校变动</div>
                <div className="flex flex-wrap gap-1 tabular-nums">
                  {ref.rewritten > 0 ? (
                    <span className="sess-ops-chip" data-tone="ok">
                      改字 {ref.rewritten}
                    </span>
                  ) : null}
                  {ref.split_sources > 0 ? (
                    <span className="sess-ops-chip" data-tone="neutral">
                      拆分 {ref.split_sources}→{ref.split_segments}
                    </span>
                  ) : null}
                  {ref.speaker_fixed > 0 ? (
                    <span className="sess-ops-chip" data-tone="warn">
                      改说话人 {ref.speaker_fixed}
                    </span>
                  ) : null}
                  {ref.dropped > 0 ? (
                    <span className="sess-ops-chip" data-tone="neutral">
                      清理 {ref.dropped}
                    </span>
                  ) : null}
                </div>
              </div>
            ) : null}

            {echoCount > 0 ? (
              <div className="sess-rail-ops-echo">
                <strong>外放回声已去重 {echoCount} 句</strong>：检测到串轨回声，建议下次佩戴耳机。
              </div>
            ) : null}

            {dups.length > 0 ? (
              <div className="sess-rail-ops-sub">
                <div className="sess-rail-ops-kicker">已折叠副本（{dups.length} 份）</div>
                {dups.map((dup) => (
                  <div
                    key={dup.session_id}
                    className="flex items-center justify-between gap-1.5 text-[11.5px]"
                  >
                    <div className="min-w-0">
                      <div className="truncate font-semibold text-[var(--color-text)]">
                        {dup.title || "未命名副本"}
                      </div>
                      <div className="tabular-nums text-[10.5px] text-[#667085]">
                        {labelSourceType(dup.source_type)} · {formatMMSS(dup.duration_ms)}
                      </div>
                    </div>
                    <button
                      type="button"
                      onClick={() => onOpenDuplicate(dup.session_id)}
                      className="sess-link-btn text-[11px]"
                    >
                      原稿
                    </button>
                  </div>
                ))}
              </div>
            ) : null}

            {isDuplicateOf && onUndeduplicate ? (
              <div className="sess-rail-ops-sub">
                <div className="sess-rail-ops-kicker">当前正在查看被折叠的副本</div>
                <div className="flex items-center justify-between gap-2 text-[11.5px]">
                  <button
                    type="button"
                    onClick={() => onOpenDuplicate(detail.duplicate_of_session_id!)}
                    className="sess-link-btn text-[11px]"
                  >
                    返回主会话
                  </button>
                  <button
                    type="button"
                    onClick={onUndeduplicate}
                    className="sess-link-btn text-[11px]"
                  >
                    保留为独立会话
                  </button>
                </div>
              </div>
            ) : null}
          </div>
        ) : null}
      </div>
    </div>
  );
}
