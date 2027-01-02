import { Check, ChevronDown, Copy, FileText } from "lucide-react";
import { Button } from "@/components/ui";
import { notify } from "@/lib/toast";
import type { SessionDetailFull, WaveformKeyPoint } from "./types";
import { formatMMSS } from "./utils";

export interface EditorialBentoProps {
  detail: SessionDetailFull;
  keyPoints: readonly WaveformKeyPoint[];
  activeKeyPointIndex: number;
  collapsed: boolean;
  onToggleCollapsed: () => void;
  onSelectTag: (tag: string) => void;
  onSelectKeyPoint: (kp: WaveformKeyPoint) => void;
}

export function EditorialBento({
  detail,
  keyPoints,
  activeKeyPointIndex,
  collapsed,
  onToggleCollapsed,
  onSelectTag,
  onSelectKeyPoint,
}: EditorialBentoProps) {
  const summaryText = (detail.summary ?? "").trim();
  const tags = detail.tags ?? [];

  async function handleCopySummary() {
    const lines = [summaryText];
    if (keyPoints.length > 0) {
      lines.push("", "关键要点：");
      for (const kp of keyPoints) {
        lines.push(`${kp.num}. ${kp.lead}${kp.body}`);
      }
    }
    const payload = lines.filter((l, i) => i === 0 || l !== undefined).join("\n").trim();
    if (!payload) {
      notify.info("当前暂无可复制的摘要内容");
      return;
    }
    try {
      await navigator.clipboard.writeText(payload);
      notify.success("已复制 AI 摘要到剪贴板");
    } catch {
      notify.error("浏览器未授予剪贴板写入权限");
    }
  }

  if (collapsed) {
    return (
      <div className="sess-summary-collapsed" data-testid="bento-collapsed-bar">
        <span className="min-w-0 truncate">
          <strong className="font-semibold text-[var(--color-text)]">AI 摘要：</strong>
          {summaryText || "暂无 AI 摘要"}
        </span>
        <Button
          variant="ghost"
          size="xs"
          onClick={onToggleCollapsed}
          className="h-[24px] shrink-0 px-2 text-xs"
        >
          <span>展开纪要条</span>
          <ChevronDown size={12} aria-hidden="true" />
        </Button>
      </div>
    );
  }

  return (
    <div className="sess-bento-band" data-testid="editorial-bento">
      {/* Left Card: AI Summary + Tags */}
      <section className="sess-bento-card" data-variant="summary" aria-label="AI 摘要">
        <div className="flex flex-col gap-2">
          <div className="flex items-center justify-between gap-2">
            <div className="inline-flex items-center gap-[7px]">
              <span className="sess-bento-icon" aria-hidden="true">
                <FileText size={13} />
              </span>
              <span className="text-[12.5px] font-semibold tracking-[-0.01em] text-[var(--color-text)]">
                AI 摘要
              </span>
            </div>
            <Button
              variant="ghost"
              size="xs"
              onClick={() => void handleCopySummary()}
              className="h-[22px] px-[7px] text-[11.5px]"
            >
              <Copy size={12} aria-hidden="true" />
              <span>复制摘要</span>
            </Button>
          </div>
          <p className="m-0 text-[13.5px] leading-[1.66] text-[#344054]">
            {summaryText || "暂无 AI 摘要；可在右上角「…」菜单中重跑 AI 摘要，或在「方案配置」启用大模型。"}
          </p>
        </div>

        {tags.length > 0 ? (
          <div className="flex flex-wrap items-center gap-1.5">
            {tags.map((tag) => (
              <button
                key={tag}
                type="button"
                onClick={() => onSelectTag(tag)}
                className="sess-tag-pill"
              >
                #{tag}
              </button>
            ))}
          </div>
        ) : null}
      </section>

      {/* Right Card: Key Points with 01/02/03 jump links */}
      <section className="sess-bento-card" aria-label="关键要点">
        <div className="flex flex-col gap-2">
          <div className="flex items-center justify-between gap-2">
            <div className="inline-flex items-center gap-[7px]">
              <span className="sess-bento-icon" data-accent="true" aria-hidden="true">
                <Check size={13} />
              </span>
              <span className="text-[12.5px] font-semibold tracking-[-0.01em] text-[var(--color-text)]">
                关键要点
              </span>
              {keyPoints.length > 0 ? (
                <span className="sess-bento-count tabular-nums">{keyPoints.length}</span>
              ) : null}
            </div>
            <Button
              variant="ghost"
              size="xs"
              onClick={onToggleCollapsed}
              className="h-[22px] px-[7px] text-[11.5px]"
            >
              收起纪要
            </Button>
          </div>

          {keyPoints.length > 0 ? (
            <ol className="sess-points-list">
              {keyPoints.map((kp) => {
                const isActive = kp.index === activeKeyPointIndex;
                const hasAnchor = kp.ms !== null;
                return (
                  <li key={kp.num} className="sess-point-wrap">
                    {hasAnchor ? (
                      <button
                        type="button"
                        data-active={isActive ? "true" : "false"}
                        data-testid={`bento-kp-${kp.num}`}
                        title="点击跳播至该关键点"
                        onClick={() => onSelectKeyPoint(kp)}
                        className="sess-point-item"
                      >
                        <span className="sess-point-num tabular-nums">{kp.num}</span>
                        <span className="min-w-0">
                          {kp.lead ? (
                            <span className="font-semibold text-[var(--color-text)]">{kp.lead}</span>
                          ) : null}
                          {kp.body}
                        </span>
                        <span className="sess-point-time tabular-nums">
                          {formatMMSS(kp.ms ?? 0)}
                        </span>
                      </button>
                    ) : (
                      <div
                        data-testid={`bento-kp-${kp.num}`}
                        className="sess-point-item cursor-default hover:bg-transparent"
                      >
                        <span className="sess-point-num tabular-nums">{kp.num}</span>
                        <span className="min-w-0">
                          {kp.lead ? (
                            <span className="font-semibold text-[var(--color-text)]">{kp.lead}</span>
                          ) : null}
                          {kp.body}
                        </span>
                        <span className="sess-point-time" />
                      </div>
                    )}
                  </li>
                );
              })}
            </ol>
          ) : (
            <div className="text-[12.5px] text-[var(--color-text-muted)]">暂无提炼要点</div>
          )}
        </div>
      </section>
    </div>
  );
}
