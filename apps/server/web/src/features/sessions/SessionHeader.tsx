import {
  AudioLines,
  Copy,
  History,
  MoreHorizontal,
  Pencil,
  RefreshCw,
  Trash2,
} from "lucide-react";
import { Badge, Button, DropdownMenu, type DropdownMenuItem } from "@/components/ui";
import { notify } from "@/lib/toast";
import { SourceTypeIcon } from "./HighlightText";
import type { SessionDetailFull } from "./types";
import {
  dateBucketLabel,
  formatMMSS,
  formatTimeRange,
  hasNonZeroRefinementSummary,
  labelCorrectionMode,
  labelKind,
  labelSourceApp,
  labelSourceType,
  labelStatus,
} from "./utils";

export interface SessionHeaderProps {
  detail: SessionDetailFull;
  onEdit: () => void;
  onOpenDrafts: () => void;
  onRefresh: () => void;
  onRerunCorrect: () => void;
  onRerunSummarize: () => void;
  onRestoreRaw: () => void;
  onDelete: () => void;
}

export function buildOverflowMenuItems(
  detail: SessionDetailFull,
  handlers: {
    onRefresh?: () => void;
    onRerunCorrect: () => void;
    onRerunSummarize: () => void;
    onRestoreRaw: () => void;
    onDelete: () => void;
  },
): DropdownMenuItem[] {
  const canRestoreRaw = Boolean(
    detail.has_raw_transcript ||
      detail.has_corrected_segments ||
      hasNonZeroRefinementSummary(detail.refinement_summary),
  );
  const shortId =
    detail.session_id.length > 16
      ? `${detail.session_id.slice(0, 14)}…`
      : detail.session_id;

  const items: DropdownMenuItem[] = [
    {
      id: "copy-id",
      label: `复制 ID (${shortId})`,
      icon: <Copy size={14} />,
      onSelect: () => {
        void navigator.clipboard
          ?.writeText(detail.session_id)
          .then(() => notify.success("已复制会话 ID"))
          .catch(() => notify.error("复制会话 ID 失败"));
      },
    },
    ...(handlers.onRefresh
      ? [
          {
            id: "refresh-detail",
            label: "刷新详情与逐字稿",
            icon: <RefreshCw size={14} />,
            onSelect: handlers.onRefresh,
          },
        ]
      : []),
    {
      id: "rerun-correct",
      label: "重跑音频精校",
      icon: <AudioLines size={14} />,
      separatorBefore: true,
      onSelect: handlers.onRerunCorrect,
    },
    {
      id: "rerun-summarize",
      label: "重跑 AI 摘要",
      icon: <RefreshCw size={14} />,
      onSelect: handlers.onRerunSummarize,
    },
  ];

  if (canRestoreRaw) {
    items.push({
      id: "restore-raw",
      label: "还原原始转写",
      icon: <History size={14} />,
      onSelect: handlers.onRestoreRaw,
    });
  }

  items.push({
    id: "delete-session",
    label: "删除会话",
    icon: <Trash2 size={14} />,
    destructive: true,
    separatorBefore: true,
    onSelect: handlers.onDelete,
  });

  return items;
}

export function SessionHeader({
  detail,
  onEdit,
  onOpenDrafts,
  onRefresh,
  onRerunCorrect,
  onRerunSummarize,
  onRestoreRaw,
  onDelete,
}: SessionHeaderProps) {
  const srcLabel = labelSourceType(detail.source_type);
  const appLabel = labelSourceApp(detail.source_app);
  const kindLabel = labelKind(detail.kind);
  const statusLabel = labelStatus(detail.status);
  const corrLabel = labelCorrectionMode(detail.correction_mode);
  const dateLabel = dateBucketLabel(detail.started_at);
  const timeRange = formatTimeRange(detail.started_at, detail.ended_at);
  const statusTone =
    detail.status === "done"
      ? "ok"
      : detail.status === "failed"
        ? "danger"
        : detail.status === "processing" || detail.status === "queued"
          ? "warn"
          : "neutral";

  const menuItems = buildOverflowMenuItems(detail, {
    onRefresh,
    onRerunCorrect,
    onRerunSummarize,
    onRestoreRaw,
    onDelete,
  });

  return (
    <div className="sess-d-header" data-testid="session-detail-header">
      <div className="sess-d-inner flex items-start justify-between gap-4">
        <div className="min-w-0 flex-1">
          <h1 className="m-0 text-[20px] font-semibold leading-[1.3] tracking-[-0.02em] text-[var(--color-text)]">
            {detail.title || "未命名会话"}
          </h1>
          <div className="tabular-nums mt-1.5 flex flex-wrap items-center gap-2 text-[12.5px] text-[var(--color-text-secondary)]">
            <span>
              {dateLabel} {timeRange}
            </span>
            <span className="text-[var(--color-border-strong)]">·</span>
            <span>{formatMMSS(detail.duration_ms)}</span>
            <span className="text-[var(--color-border-strong)]">·</span>
            <span className="inline-flex items-center gap-1">
              <SourceTypeIcon sourceType={detail.source_type} size={13} />
              <span>
                {srcLabel}
                {appLabel ? ` · ${appLabel}` : ""}
              </span>
            </span>
            <Badge tone="neutral">{kindLabel}</Badge>
            <Badge tone={statusTone}>{statusLabel}</Badge>
            {corrLabel ? <Badge tone="neutral">{corrLabel}</Badge> : null}
            {detail.pending_drafts_count > 0 ? (
              <button
                type="button"
                onClick={onOpenDrafts}
                data-testid="pending-drafts-chip"
                className="tabular-nums inline-flex h-[22px] items-center gap-1 rounded-md border border-[var(--color-live-border)] bg-[var(--color-live-soft)] px-2 text-xs font-semibold text-[var(--color-live)] hover:brightness-95 cursor-pointer"
              >
                待审草稿 {detail.pending_drafts_count}
              </button>
            ) : null}
          </div>
        </div>

        <div className="flex shrink-0 items-center gap-1.5">
          <Button
            variant="secondary"
            size="sm"
            onClick={onEdit}
            className="h-[30px] px-2.5 text-[12.5px]"
          >
            <Pencil size={13} aria-hidden="true" />
            <span>编辑</span>
          </Button>
          <DropdownMenu
            aria-label="更多操作"
            triggerClassName="h-[30px] w-[30px] border border-[var(--color-border)] bg-[var(--color-canvas)] text-[var(--color-text)] hover:border-[var(--color-border-strong)] hover:bg-[var(--color-surface-wash)]"
            trigger={<MoreHorizontal size={15} />}
            items={menuItems}
          />
        </div>
      </div>
    </div>
  );
}
