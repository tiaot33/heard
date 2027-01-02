import {
  formatDateTimeReadable,
  formatKindLabel,
  formatLocalDateISO,
  formatSourceAppLabel,
  formatSourceTypeLabel,
} from "@/features/digests";
import type { NavigateTarget } from "@/lib/router";
import type { SessionSummary, SourceBreakdown, VoiceStatsOutput } from "@/lib/types";

export type StatsGranularity = "24h" | "7d" | "30d";
export type StatsDimensionTab = "source_app" | "source_type" | "kind";

export const GRANULARITY_OPTIONS: ReadonlyArray<{
  value: StatsGranularity;
  label: string;
}> = [
  { value: "24h", label: "近 24 小时" },
  { value: "7d", label: "近 7 天" },
  { value: "30d", label: "近 30 天" },
];

export function parseGranularity(raw?: string): StatsGranularity {
  if (raw === "24h" || raw === "7d" || raw === "30d") return raw;
  return "7d";
}

export function getGranularityLabel(granularity: StatsGranularity): string {
  return GRANULARITY_OPTIONS.find((opt) => opt.value === granularity)?.label ?? "近 7 天";
}

export interface TrendBucket {
  key: string;
  label: string;
  dateKey: string;
  mins: number;
  sessions: number;
}

export interface DimensionRow {
  rawKey: string;
  label: string;
  param: StatsDimensionTab;
  session_count: number;
  duration_ms: number;
  ratio: number;
}

export function formatStatsRange(fromIso?: string, toIso?: string): string {
  const fromStr = formatDateTimeReadable(fromIso);
  const toStr = formatDateTimeReadable(toIso);
  if (fromStr && toStr) return `${fromStr} ~ ${toStr}`;
  return fromStr || toStr || "当前滚动窗口";
}

export function buildDimensionRows(
  stats: VoiceStatsOutput,
  dimTab: StatsDimensionTab,
): DimensionRow[] {
  const sourceMap: Record<string, SourceBreakdown> =
    dimTab === "source_app"
      ? stats.by_source_app || {}
      : dimTab === "source_type"
        ? stats.by_source_type || {}
        : stats.by_kind || {};

  const rows: DimensionRow[] = Object.entries(sourceMap).map(([rawKey, item]) => ({
    rawKey,
    label:
      dimTab === "source_app"
        ? formatSourceAppLabel(rawKey)
        : dimTab === "source_type"
          ? formatSourceTypeLabel(rawKey)
          : formatKindLabel(rawKey),
    param: dimTab,
    session_count: item?.session_count ?? 0,
    duration_ms: item?.duration_ms ?? 0,
    ratio: item?.ratio ?? 0,
  }));

  rows.sort((a, b) => b.duration_ms - a.duration_ms || b.session_count - a.session_count);
  return rows;
}

export type DrilldownParam = "source_app" | "source_type" | "kind" | "tag" | "date";

export function buildDrilldownTarget(
  param: DrilldownParam,
  value: string,
  granularity?: StatsGranularity,
): NavigateTarget {
  const query: Record<string, string | undefined> = {
    [param]: value,
  };
  if (granularity && param !== "date") {
    query.granularity = granularity;
  }
  return {
    route: "sessions",
    query,
  };
}

/**
 * Bucket sessions into clean monochrome trend bars matching the rolling stats window:
 * - 24h: 8 slots x 3 hours ending at `to`
 * - 7d:  7 daily calendar slots ending at `to`'s local day
 * - 30d: 10 slots x 3 days ending at `to`'s local day
 */
export function buildTrendBuckets(
  granularity: StatsGranularity,
  fromIso: string,
  toIso: string,
  sessions: SessionSummary[],
): TrendBucket[] {
  const parsedTo = toIso ? new Date(toIso) : new Date();
  const endDate = Number.isNaN(parsedTo.getTime()) ? new Date() : parsedTo;

  const parsedFrom = fromIso ? new Date(fromIso) : null;
  const startDate =
    parsedFrom && !Number.isNaN(parsedFrom.getTime())
      ? parsedFrom
      : new Date(
          endDate.getTime() -
            (granularity === "24h" ? 24 : granularity === "7d" ? 7 * 24 : 30 * 24) * 3_600_000,
        );

  const validSessions = sessions
    .map((s) => ({
      ts: new Date(s.started_at).getTime(),
      durationMs: Math.max(0, s.duration_ms || 0),
    }))
    .filter((s) => Number.isFinite(s.ts));

  if (granularity === "24h") {
    const slotCount = 8;
    const totalMs = Math.max(3_600_000, endDate.getTime() - startDate.getTime());
    const stepMs = totalMs / slotCount;
    const buckets: TrendBucket[] = [];

    for (let i = 0; i < slotCount; i += 1) {
      const slotStart = startDate.getTime() + i * stepMs;
      const slotEnd = i === slotCount - 1 ? endDate.getTime() + 1 : slotStart + stepMs;
      const midDate = new Date(slotStart + stepMs / 2);
      const hh = String(midDate.getHours()).padStart(2, "0");
      const dateKey = formatLocalDateISO(midDate);
      let durMs = 0;
      let count = 0;
      for (const s of validSessions) {
        if (s.ts >= slotStart && s.ts < slotEnd) {
          durMs += s.durationMs;
          count += 1;
        }
      }
      buckets.push({
        key: `24h-${i}`,
        label: `${hh}时`,
        dateKey,
        mins: Math.round(durMs / 60_000),
        sessions: count,
      });
    }
    return buckets;
  }

  // Local calendar day buckets for 7d (7 x 1 day) and 30d (10 x 3 days).
  const endDayStart = new Date(endDate.getFullYear(), endDate.getMonth(), endDate.getDate());
  const bucketCount = granularity === "7d" ? 7 : 10;
  const daysPerBucket = granularity === "7d" ? 1 : 3;
  const totalDays = bucketCount * daysPerBucket;
  const firstDayStart = new Date(endDayStart);
  firstDayStart.setDate(endDayStart.getDate() - (totalDays - 1));

  const buckets: TrendBucket[] = [];
  for (let i = 0; i < bucketCount; i += 1) {
    const bStart = new Date(firstDayStart);
    bStart.setDate(firstDayStart.getDate() + i * daysPerBucket);
    const bEnd = new Date(bStart);
    bEnd.setDate(bStart.getDate() + daysPerBucket);

    const anchorDay = new Date(bEnd);
    anchorDay.setDate(bEnd.getDate() - 1);
    const dateKey = formatLocalDateISO(anchorDay);
    const label = `${String(anchorDay.getMonth() + 1).padStart(2, "0")}-${String(anchorDay.getDate()).padStart(2, "0")}`;

    let durMs = 0;
    let count = 0;
    for (const s of validSessions) {
      if (s.ts >= bStart.getTime() && s.ts < bEnd.getTime()) {
        durMs += s.durationMs;
        count += 1;
      }
    }
    buckets.push({
      key: `${granularity}-${dateKey}`,
      label,
      dateKey,
      mins: Math.round(durMs / 60_000),
      sessions: count,
    });
  }

  return buckets;
}
