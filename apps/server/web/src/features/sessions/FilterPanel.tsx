import { X } from "lucide-react";
import { useEffect, useRef } from "react";
import { createPortal } from "react-dom";
import { Button, Drawer } from "@/components/ui";
import type { SpeakerDirectoryItem } from "@/lib/types";
import type { FoldCounts, SessionFilters } from "./types";
import {
  getTodayDateKey,
  getYesterdayDateKey,
  labelSourceAppFilter,
} from "./utils";

const KIND_OPTIONS = [
  { id: "meeting", label: "会议" },
  { id: "conversation", label: "对话" },
  { id: "voice_note", label: "语音备忘" },
] as const;

const SOURCE_OPTIONS = [
  { id: "desktop_macos", label: "macOS 电脑" },
  { id: "desktop_windows", label: "Windows 电脑" },
  { id: "offline_bean", label: "离线录音豆" },
  { id: "phone_memo", label: "手机备忘录" },
  { id: "phone_call", label: "手机通话" },
  { id: "manual_import", label: "手动导入" },
] as const;

const APP_OPTIONS = [
  "feishu",
  "tencent_meeting",
  "dingtalk",
  "zoom",
  "teams",
  "wechat",
  "browser",
  "unknown",
] as const;

export interface FilterPanelProps {
  open: boolean;
  isMobile: boolean;
  searchMode: boolean;
  filters: SessionFilters;
  foldCounts: FoldCounts;
  speakers: readonly SpeakerDirectoryItem[];
  availableTags: readonly string[];
  availableApps: readonly string[];
  onClose: () => void;
  onChangeFilters: (patch: Partial<SessionFilters>) => void;
  onResetFilters: () => void;
}

function FilterBody({
  searchMode,
  filters,
  foldCounts,
  speakers,
  availableTags,
  availableApps,
  onChangeFilters,
}: Omit<FilterPanelProps, "open" | "isMobile" | "onClose" | "onResetFilters">) {
  const today = getTodayDateKey();
  const yesterday = getYesterdayDateKey();

  const mergedApps = Array.from(
    new Set([
      ...APP_OPTIONS,
      ...availableApps.filter((a) => Boolean(a)),
      ...(filters.source_app ? [filters.source_app] : []),
    ]),
  );

  const matchedSpeakerById = speakers.find((s) => s.speaker_id === filters.speaker);
  const effectiveSpeakerSelectValue = matchedSpeakerById
    ? matchedSpeakerById.display_name || matchedSpeakerById.speaker_id
    : filters.speaker;

  const mergedTags = Array.from(
    new Set([...availableTags, ...(filters.tag ? [filters.tag] : [])]),
  );

  return (
    <div className="flex flex-col gap-3">
      <div>
        <div className="mb-1.5 text-[11.5px] font-semibold text-[var(--color-text-muted)]">
          会话类型
        </div>
        <div className="flex flex-wrap gap-1.5">
          {KIND_OPTIONS.map((k) => {
            const active = filters.kind === k.id;
            return (
              <button
                key={k.id}
                type="button"
                aria-pressed={active}
                onClick={() => onChangeFilters({ kind: active ? "" : k.id })}
                className="sess-sel-chip"
              >
                {k.label}
              </button>
            );
          })}
        </div>
      </div>

      <div>
        <div className="mb-1.5 text-[11.5px] font-semibold text-[var(--color-text-muted)]">
          录音来源
        </div>
        <div className="flex flex-wrap gap-1.5">
          {SOURCE_OPTIONS.map((src) => {
            const active = filters.source_type === src.id;
            return (
              <button
                key={src.id}
                type="button"
                aria-pressed={active}
                onClick={() => onChangeFilters({ source_type: active ? "" : src.id })}
                className="sess-sel-chip"
              >
                {src.label}
              </button>
            );
          })}
        </div>
      </div>

      <div className="grid grid-cols-2 gap-2">
        <div>
          <label
            htmlFor="sess-filter-app"
            className="mb-1 block text-[11.5px] font-semibold text-[var(--color-text-muted)]"
          >
            来源应用
          </label>
          <select
            id="sess-filter-app"
            value={filters.source_app}
            onChange={(e) => onChangeFilters({ source_app: e.target.value })}
            className="sess-field-select"
          >
            <option value="">全部应用</option>
            {mergedApps.map((app) => (
              <option key={app} value={app}>
                {labelSourceAppFilter(app) || app}
              </option>
            ))}
          </select>
        </div>

        <div>
          <label
            htmlFor="sess-filter-speaker"
            className="mb-1 block text-[11.5px] font-semibold text-[var(--color-text-muted)]"
          >
            参与说话人
          </label>
          <select
            id="sess-filter-speaker"
            value={effectiveSpeakerSelectValue}
            onChange={(e) => onChangeFilters({ speaker: e.target.value })}
            className="sess-field-select"
          >
            <option value="">全部说话人</option>
            {speakers.map((sp) => {
              const name = sp.display_name || sp.speaker_id;
              return (
                <option key={sp.speaker_id} value={name}>
                  {name}
                  {sp.is_self ? "（本人）" : ""}
                </option>
              );
            })}
            {effectiveSpeakerSelectValue &&
            !speakers.some((s) => (s.display_name || s.speaker_id) === effectiveSpeakerSelectValue) ? (
              <option value={effectiveSpeakerSelectValue}>{effectiveSpeakerSelectValue}</option>
            ) : null}
          </select>
        </div>
      </div>

      <div className="grid grid-cols-2 gap-2">
        <div>
          <label
            htmlFor="sess-filter-tag"
            className="mb-1 block text-[11.5px] font-semibold text-[var(--color-text-muted)]"
          >
            标签{searchMode ? "（仅列表）" : ""}
          </label>
          <select
            id="sess-filter-tag"
            disabled={searchMode}
            value={filters.tag}
            onChange={(e) => onChangeFilters({ tag: e.target.value })}
            className="sess-field-select disabled:cursor-not-allowed disabled:bg-[var(--color-rail)] disabled:opacity-60"
          >
            <option value="">{searchMode ? "清空搜索后可用" : "全部标签"}</option>
            {mergedTags.map((tg) => (
              <option key={tg} value={tg}>
                #{tg}
              </option>
            ))}
          </select>
        </div>

        <div>
          <label
            htmlFor="sess-filter-date"
            className="mb-1 block text-[11.5px] font-semibold text-[var(--color-text-muted)]"
          >
            指定日期
          </label>
          <input
            id="sess-filter-date"
            type="date"
            value={filters.date}
            onChange={(e) =>
              onChangeFilters({
                date: e.target.value,
                from: "",
                to: "",
                granularity: "",
              })
            }
            className="sess-field-input tabular-nums"
          />
          <div className="mt-1 flex items-center gap-2 text-[11px] text-[var(--color-text-muted)]">
            <button
              type="button"
              onClick={() =>
                onChangeFilters({ date: today, from: "", to: "", granularity: "" })
              }
              className="sess-link-btn text-[11px]"
            >
              今天
            </button>
            <button
              type="button"
              onClick={() =>
                onChangeFilters({ date: yesterday, from: "", to: "", granularity: "" })
              }
              className="sess-link-btn text-[11px]"
            >
              昨天
            </button>
            {filters.date || filters.from || filters.to || filters.granularity ? (
              <button
                type="button"
                onClick={() =>
                  onChangeFilters({ date: "", from: "", to: "", granularity: "" })
                }
                className="sess-link-btn text-[11px]"
              >
                清除
              </button>
            ) : null}
          </div>
        </div>
      </div>

      <div className="flex flex-col gap-2 border-t border-[var(--color-separator)] pt-2.5">
        <div className="flex items-center justify-between text-[12.5px] text-[var(--color-text-secondary)]">
          <span>
            显示媒体/杂音{" "}
            <span className="tabular-nums text-[var(--color-text-muted)]">
              ({foldCounts.noise})
            </span>
          </span>
          <button
            type="button"
            role="switch"
            aria-label="显示媒体/杂音"
            aria-checked={filters.include_noise}
            onClick={() => onChangeFilters({ include_noise: !filters.include_noise })}
            className="sess-toggle-switch"
          />
        </div>

        <div className="flex items-center justify-between text-[12.5px] text-[var(--color-text-secondary)]">
          <span>
            显示重复副本{" "}
            <span className="tabular-nums text-[var(--color-text-muted)]">
              ({foldCounts.duplicates})
            </span>
          </span>
          <button
            type="button"
            role="switch"
            aria-label="显示重复副本"
            aria-checked={filters.include_duplicates}
            onClick={() =>
              onChangeFilters({ include_duplicates: !filters.include_duplicates })
            }
            className="sess-toggle-switch"
          />
        </div>

        <div className="flex items-center justify-between text-[12.5px] text-[var(--color-text-secondary)]">
          <span className={searchMode ? "opacity-55" : undefined}>
            显示我未参与{" "}
            <span className="tabular-nums text-[var(--color-text-muted)]">
              ({foldCounts.not_participated})
            </span>
            {searchMode ? (
              <span className="ml-1 text-[11px] text-[var(--color-text-muted)]">仅列表</span>
            ) : null}
          </span>
          <button
            type="button"
            role="switch"
            disabled={searchMode}
            aria-label="显示我未参与"
            aria-checked={!searchMode && filters.include_not_participated}
            onClick={() =>
              onChangeFilters({
                include_not_participated: !filters.include_not_participated,
              })
            }
            className="sess-toggle-switch disabled:cursor-not-allowed disabled:opacity-45"
          />
        </div>
      </div>
    </div>
  );
}

export function FilterPanel({
  open,
  isMobile,
  searchMode,
  filters,
  foldCounts,
  speakers,
  availableTags,
  availableApps,
  onClose,
  onChangeFilters,
  onResetFilters,
}: FilterPanelProps) {
  const popoverRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    if (!open || isMobile) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") onClose();
    };
    const onPointerDown = (e: MouseEvent) => {
      const target = e.target as Node | null;
      if (!target) return;
      if (popoverRef.current?.contains(target)) return;
      // Ignore clicks on the filter toggle button itself so it toggles cleanly.
      if (
        target instanceof HTMLElement &&
        target.closest("[aria-label='筛选条件'], [data-sess-filter-trigger]")
      ) {
        return;
      }
      onClose();
    };
    window.addEventListener("keydown", onKeyDown);
    document.addEventListener("mousedown", onPointerDown);
    return () => {
      window.removeEventListener("keydown", onKeyDown);
      document.removeEventListener("mousedown", onPointerDown);
    };
  }, [open, isMobile, onClose]);

  if (!open) return null;

  if (isMobile) {
    return (
      <Drawer
        open={open}
        onOpenChange={(next) => {
          if (!next) onClose();
        }}
        side="bottom"
        title="筛选会话记忆"
        footer={
          <div className="grid w-full grid-cols-[1fr_1.5fr] gap-2.5">
            <Button variant="secondary" size="md" onClick={onResetFilters}>
              重置
            </Button>
            <Button variant="primary" size="md" onClick={onClose}>
              查看结果
            </Button>
          </div>
        }
      >
        <FilterBody
          searchMode={searchMode}
          filters={filters}
          foldCounts={foldCounts}
          speakers={speakers}
          availableTags={availableTags}
          availableApps={availableApps}
          onChangeFilters={onChangeFilters}
        />
      </Drawer>
    );
  }

  const popover = (
    <div
      ref={popoverRef}
      role="dialog"
      aria-label="高级筛选"
      data-testid="desktop-filter-popover"
      className="sess-filter-popover heard-scroll"
    >
      <div className="mb-3 flex items-center justify-between">
        <span className="text-[13.5px] font-semibold text-[var(--color-text)]">筛选会话</span>
        <button
          type="button"
          onClick={onClose}
          aria-label="关闭筛选"
          className="inline-flex h-7 w-7 items-center justify-center rounded-[var(--radius-sm)] border-0 bg-transparent text-[var(--color-text-muted)] hover:bg-[var(--color-surface-hover)] hover:text-[var(--color-text)] cursor-pointer"
        >
          <X size={15} />
        </button>
      </div>

      <FilterBody
        searchMode={searchMode}
        filters={filters}
        foldCounts={foldCounts}
        speakers={speakers}
        availableTags={availableTags}
        availableApps={availableApps}
        onChangeFilters={onChangeFilters}
      />

      <div className="mt-3 flex items-center justify-between border-t border-[var(--color-separator)] pt-2.5">
        <Button variant="ghost" size="xs" onClick={onResetFilters}>
          重置全部
        </Button>
        <Button variant="primary" size="xs" onClick={onClose}>
          完成
        </Button>
      </div>
    </div>
  );

  return typeof document !== "undefined" ? createPortal(popover, document.body) : popover;
}
