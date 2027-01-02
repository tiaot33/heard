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
  rangeLabel: string;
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
  drillable: boolean;
}

export function formatStatsRange(fromIso?: string, toIso?: string, timeZone?: string): string {
  const fromStr = formatDateTimeReadable(fromIso, timeZone);
  const toStr = formatDateTimeReadable(toIso, timeZone);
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

  const rows: DimensionRow[] = Object.entries(sourceMap).map(([rawKey, item]) => {
    const isUnknownPlaceholder =
      dimTab === "source_app" &&
      (!rawKey.trim() || rawKey.trim().toLowerCase() === "unknown");
    return {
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
      // Go GetVoiceStats maps empty source_app to "unknown", whereas ListSessions filters by
      // exact equality source_app='unknown' (0 rows). Keep placeholder rows read-only until
      // Phase 2 aligns empty-app filtering across backend and #131.
      drillable: !isUnknownPlaceholder,
    };
  });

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
 * Bucket completed (`status === "done"`) sessions into clean monochrome trend bars matching
 * the rolling stats window:
 * - 24h: 8 slots x 3 hours ending at `to`
 * - 7d:  7 daily calendar slots ending at `to`'s local day
 * - 30d: 10 slots x 3 days ending at `to`'s local day
 *
 * Sessions that start before the window left boundary but end inside the window are assigned
 * to the first bucket with their clamped overlap duration, matching Go's overlap semantics.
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
    .filter((s) => s.status === "done")
    .map((s) => {
      const startTs = new Date(s.started_at).getTime();
      const durationMs = Math.max(0, s.duration_ms || 0);
      const parsedEnd = s.ended_at ? new Date(s.ended_at).getTime() : Number.NaN;
      const endTs =
        Number.isFinite(parsedEnd) && parsedEnd >= startTs ? parsedEnd : startTs + durationMs;
      return { startTs, endTs, durationMs };
    })
    .filter((s) => Number.isFinite(s.startTs));

  if (granularity === "24h") {
    const slotCount = 8;
    const windowStartMs = startDate.getTime();
    const windowEndMs = endDate.getTime();
    const totalMs = Math.max(3_600_000, windowEndMs - windowStartMs);
    const stepMs = totalMs / slotCount;
    const buckets: TrendBucket[] = [];

    for (let i = 0; i < slotCount; i += 1) {
      const slotStart = windowStartMs + i * stepMs;
      const slotEnd = i === slotCount - 1 ? windowEndMs + 1 : slotStart + stepMs;
      const midDate = new Date(slotStart + stepMs / 2);
      const hh = String(midDate.getHours()).padStart(2, "0");
      const dateKey = formatLocalDateISO(midDate);
      let durMs = 0;
      let count = 0;
      for (const s of validSessions) {
        if (s.startTs >= slotStart && s.startTs < slotEnd) {
          durMs += s.durationMs;
          count += 1;
        } else if (i === 0 && s.startTs < windowStartMs && s.endTs > windowStartMs) {
          // Cross-left-boundary session overlapping into the rolling window -> attribute to first bucket.
          durMs += Math.max(0, Math.min(s.endTs, windowEndMs) - windowStartMs);
          count += 1;
        }
      }
      buckets.push({
        key: `24h-${i}`,
        label: `${hh}时`,
        dateKey,
        rangeLabel: `${dateKey} ${hh}时档`,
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
  const windowStartMs = firstDayStart.getTime();
  const windowEndMs = endDate.getTime();

  const buckets: TrendBucket[] = [];
  for (let i = 0; i < bucketCount; i += 1) {
    const bStart = new Date(firstDayStart);
    bStart.setDate(firstDayStart.getDate() + i * daysPerBucket);
    const bEnd = new Date(bStart);
    bEnd.setDate(bStart.getDate() + daysPerBucket);

    const anchorDay = new Date(bEnd);
    anchorDay.setDate(bEnd.getDate() - 1);
    const startKey = formatLocalDateISO(bStart);
    const dateKey = formatLocalDateISO(anchorDay);
    const label = `${String(anchorDay.getMonth() + 1).padStart(2, "0")}-${String(anchorDay.getDate()).padStart(2, "0")}`;
    const rangeLabel = daysPerBucket > 1 ? `${startKey} ~ ${dateKey}` : dateKey;

    let durMs = 0;
    let count = 0;
    for (const s of validSessions) {
      if (s.startTs >= bStart.getTime() && s.startTs < bEnd.getTime()) {
        durMs += s.durationMs;
        count += 1;
      } else if (i === 0 && s.startTs < windowStartMs && s.endTs > windowStartMs) {
        durMs += Math.max(0, Math.min(s.endTs, windowEndMs) - windowStartMs);
        count += 1;
      }
    }
    buckets.push({
      key: `${granularity}-${dateKey}`,
      label,
      dateKey,
      rangeLabel,
      mins: Math.round(durMs / 60_000),
      sessions: count,
    });
  }

  return buckets;
}
