import { BarChart3, ChevronRight } from "lucide-react";
import { useEffect, useMemo, useState } from "react";
import { useShell } from "@/app/shell-context";
import { cn } from "@/lib/cn";
import { useRouter } from "@/lib/router";
import { fetchDigestByPeriodDate } from "./api";
import {
  type DigestPeriod,
  formatDuration,
  formatLocalDateISO,
  formatTimezoneShort,
  getISOWeekParts,
  normalizeDigestResponse,
  shiftDateISO,
} from "./format";

export interface DigestsRailSlotProps {
  activeSection: "digests" | "stats";
  activePeriod?: DigestPeriod;
  activeDate?: string;
}

interface RecentHistoryEntry {
  key: string;
  period: DigestPeriod;
  date: string;
  title: string;
  subtitle: string;
  dot: "ok" | "warn" | "muted";
  eligibleCount?: number;
}

function buildInitialHistoryEntries(todayISO: string): RecentHistoryEntry[] {
  const yesterdayISO = shiftDateISO(todayISO, -1);
  const twoDaysAgoISO = shiftDateISO(todayISO, -2);
  const { week, mondayISO } = getISOWeekParts(todayISO);

  const fmtMonthDay = (iso: string) => {
    const [, m, d] = iso.split("-");
    return `${m} 月 ${d} 日`;
  };

  return [
    {
      key: `daily:${todayISO}`,
      period: "daily",
      date: todayISO,
      title: `今天 · ${fmtMonthDay(todayISO)}`,
      subtitle: "按日回顾今日对话",
      dot: "muted",
    },
    {
      key: `daily:${yesterdayISO}`,
      period: "daily",
      date: yesterdayISO,
      title: `昨天 · ${fmtMonthDay(yesterdayISO)}`,
      subtitle: "查看昨日缓存简报",
      dot: "muted",
    },
    {
      key: `daily:${twoDaysAgoISO}`,
      period: "daily",
      date: twoDaysAgoISO,
      title: `前天 · ${fmtMonthDay(twoDaysAgoISO)}`,
      subtitle: "查看近期历史简报",
      dot: "muted",
    },
    {
      key: `weekly:${mondayISO}`,
      period: "weekly",
      date: mondayISO,
      title: `第 ${week} 周 · 周报`,
      subtitle: "本周跨场主线与对话人",
      dot: "muted",
    },
  ];
}

export function DigestsRailSlot({
  activeSection,
  activePeriod = "daily",
  activeDate,
}: DigestsRailSlotProps) {
  const { navigate } = useRouter();
  const { capabilities } = useShell();
  const todayISO = useMemo(() => formatLocalDateISO(new Date()), []);
  const [history, setHistory] = useState<RecentHistoryEntry[]>(() =>
    buildInitialHistoryEntries(todayISO),
  );
  const [counts, setCounts] = useState<{ daily?: number; weekly?: number }>({});

  useEffect(() => {
    const controller = new AbortController();
    const targets = buildInitialHistoryEntries(todayISO);
    // Intentionally bounded to the 4 most recent digest entries (3 daily + current weekly)
    // to keep sidebar preview lightweight without adding a new backend list endpoint.
    void Promise.allSettled(
      targets.map(async (entry) => {
        const raw = await fetchDigestByPeriodDate(entry.period, entry.date, controller.signal);
        return { entry, norm: normalizeDigestResponse(raw, entry.period, entry.date) };
      }),
    ).then((results) => {
      if (controller.signal.aborted) return;
      let dailyCount: number | undefined;
      let weeklyCount: number | undefined;
      const updated = targets.map((entry, idx) => {
        const res = results[idx];
        if (!res || res.status !== "fulfilled") return entry;
        const norm = res.value.norm;
        if (entry.period === "daily" && entry.date === todayISO) {
          dailyCount = norm.eligible_session_count;
        }
        if (entry.period === "weekly") {
          weeklyCount = norm.eligible_session_count;
        }
        const dot: "ok" | "warn" | "muted" = norm.cached
          ? norm.stale
            ? "warn"
            : "ok"
          : "muted";
        let subtitle = entry.subtitle;
        if (norm.cached && norm.stale) {
          subtitle = `${norm.eligible_session_count} 场会话 · 有新增内容`;
        } else if (norm.cached) {
          subtitle =
            norm.total_duration_ms > 0
              ? `${norm.eligible_session_count} 场会话 · ${formatDuration(norm.total_duration_ms)}`
              : `${norm.eligible_session_count} 场会话 · 已缓存`;
        } else if (norm.eligible_session_count > 0) {
          subtitle = `${norm.eligible_session_count} 场待生成简报`;
        } else {
          subtitle = "暂无有效会话";
        }
        return {
          ...entry,
          dot,
          subtitle,
          eligibleCount: norm.eligible_session_count,
        };
      });
      setHistory(updated);
      setCounts({ daily: dailyCount, weekly: weeklyCount });
    });

    return () => controller.abort();
  }, [todayISO]);

  const tzShort = formatTimezoneShort(capabilities?.timezone);
  const dailyActive = activeSection === "digests" && activePeriod === "daily";
  const weeklyActive = activeSection === "digests" && activePeriod === "weekly";

  return (
    <div>
      <button
        type="button"
        data-active={activeSection === "stats" ? "true" : "false"}
        aria-current={activeSection === "stats" ? "page" : undefined}
        onClick={() => void navigate({ route: "stats" })}
        className="heard-rail-shortcut"
      >
        <span className="inline-flex items-center gap-2">
          <BarChart3
            size={15}
            className={
              activeSection === "stats"
                ? "text-[var(--color-text)]"
                : "text-[var(--color-text-secondary)]"
            }
          />
          <span>统计看板</span>
        </span>
        <ChevronRight size={14} className="text-[var(--color-text-muted)]" />
      </button>

      <div className="px-1 pt-2 pb-1 text-[11px] font-semibold text-[var(--color-text-muted)]">
        记忆简报
      </div>

      <button
        type="button"
        data-active={dailyActive ? "true" : "false"}
        aria-current={dailyActive ? "page" : undefined}
        onClick={() =>
          void navigate({
            route: "digests",
            query: { period: "daily", date: activeDate || todayISO },
          })
        }
        className="heard-rail-item"
      >
        <div className="flex w-full items-center justify-between gap-2">
          <span
            className={cn(
              "truncate text-[13px] text-[var(--color-text)]",
              dailyActive ? "font-semibold" : "font-medium",
            )}
          >
            每日记忆简报
          </span>
          {typeof counts.daily === "number" && counts.daily > 0 ? (
            <span className="tabular-nums shrink-0 text-[11px] font-medium text-[var(--color-text-muted)]">
              {counts.daily} 场
            </span>
          ) : null}
        </div>
        <div className="text-xs text-[var(--color-text-muted)]">按日聚合关键结论与待办</div>
      </button>

      <button
        type="button"
        data-active={weeklyActive ? "true" : "false"}
        aria-current={weeklyActive ? "page" : undefined}
        onClick={() =>
          void navigate({
            route: "digests",
            query: { period: "weekly", date: activeDate || todayISO },
          })
        }
        className="heard-rail-item"
      >
        <div className="flex w-full items-center justify-between gap-2">
          <span
            className={cn(
              "truncate text-[13px] text-[var(--color-text)]",
              weeklyActive ? "font-semibold" : "font-medium",
            )}
          >
            每周记忆周报
          </span>
          {typeof counts.weekly === "number" && counts.weekly > 0 ? (
            <span className="tabular-nums shrink-0 text-[11px] font-medium text-[var(--color-text-muted)]">
              {counts.weekly} 场
            </span>
          ) : null}
        </div>
        <div className="text-xs text-[var(--color-text-muted)]">按周回顾主题与核心参与人</div>
      </button>

      <div className="mt-2 flex items-center justify-between px-1 pt-2 pb-1 text-[11px] font-semibold text-[var(--color-text-muted)]">
        <span>近期简报记录</span>
        <span className="font-mono-code font-normal">{tzShort}</span>
      </div>

      {history.map((item) => {
        const selected =
          activeSection === "digests" &&
          activePeriod === item.period &&
          (item.period === "weekly" || activeDate === item.date);
        const dotTitle =
          item.dot === "ok"
            ? "已缓存"
            : item.dot === "warn"
              ? "内容有更新，建议刷新"
              : "尚未生成";
        return (
          <button
            key={item.key}
            type="button"
            data-active={selected ? "true" : "false"}
            onClick={() =>
              void navigate({
                route: "digests",
                query: { period: item.period, date: item.date },
              })
            }
            className="heard-rail-item"
          >
            <div className="flex w-full items-center justify-between gap-2">
              <span
                className={cn(
                  "truncate text-[12.5px] text-[var(--color-text)]",
                  selected ? "font-semibold" : "font-medium",
                )}
              >
                {item.title}
              </span>
              <span
                title={dotTitle}
                aria-label={dotTitle}
                className={cn(
                  "h-1.5 w-1.5 shrink-0 rounded-full",
                  item.dot === "ok"
                    ? "bg-[var(--color-ok)]"
                    : item.dot === "warn"
                      ? "bg-[#d97706]"
                      : "bg-[#b4b9c5]",
                )}
              />
            </div>
            <div className="tabular-nums truncate text-[11.5px] text-[var(--color-text-muted)]">
              {item.subtitle}
            </div>
          </button>
        );
      })}
    </div>
  );
}
