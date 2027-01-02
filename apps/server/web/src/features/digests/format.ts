import type { DigestResponse } from "@/lib/types";

export type DigestPeriod = "daily" | "weekly";

export interface NormalizedDigestItem {
  text: string;
  session_ids: string[];
  headline?: string;
  owner?: string;
  due?: string;
  recorded_at?: string;
  device?: string;
}

export interface NormalizedDigestSpeaker {
  speaker_label: string;
  speaker_id?: string;
  display_name: string;
  is_self: boolean;
  session_count: number;
  talk_duration_ms: number;
  ratio: number;
  session_ids: string[];
}

export interface NormalizedDigestSessionRef {
  session_id: string;
  title: string;
  short_title: string;
  kind: string;
  started_at: string;
  clock_label: string;
  duration_ms: number;
  source_app?: string;
}

export interface NormalizedDigestContent {
  overview: string;
  main_conclusions: NormalizedDigestItem[];
  follow_ups: NormalizedDigestItem[];
  voice_notes: NormalizedDigestItem[];
  top_speakers: NormalizedDigestSpeaker[];
  sessions: NormalizedDigestSessionRef[];
}

export interface NormalizedDigestResponse {
  period_type: DigestPeriod;
  period_key: string;
  date: string;
  from: string;
  to: string;
  timezone: string;
  cached: boolean;
  from_cache: boolean;
  stale: boolean;
  eligible_session_count: number;
  session_count: number;
  total_duration_ms: number;
  generated_at?: string;
  empty_reason?: string;
  digest: NormalizedDigestContent | null;
}

export const SOURCE_TYPE_LABELS: Readonly<Record<string, string>> = {
  desktop_macos: "macOS 电脑内录",
  desktop_windows: "Windows 电脑内录",
  offline_bean: "离线录音豆",
  phone_memo: "手机备忘录",
  phone_call: "手机通话",
  manual_import: "手动导入",
};

export const KIND_LABELS: Readonly<Record<string, string>> = {
  meeting: "会议",
  conversation: "对话",
  voice_note: "语音备忘",
  media_or_noise: "媒体/杂音",
};

const WEEKDAY_ZH = ["星期日", "星期一", "星期二", "星期三", "星期四", "星期五", "星期六"];
const WEEKDAY_SHORT_ZH = ["周日", "周一", "周二", "周三", "周四", "周五", "周六"];

export function formatSourceTypeLabel(raw: string): string {
  const key = (raw || "").trim().toLowerCase();
  if (!key || key === "unknown") return "其他来源";
  return SOURCE_TYPE_LABELS[key] ?? "其他来源";
}

export function formatKindLabel(raw: string): string {
  const key = (raw || "").trim().toLowerCase();
  if (!key || key === "unknown") return "其他片段";
  return KIND_LABELS[key] ?? "其他片段";
}

export function formatSourceAppLabel(raw: string): string {
  const trimmed = (raw || "").trim();
  if (!trimmed || trimmed.toLowerCase() === "unknown" || trimmed.toLowerCase() === "local") {
    return "未标注应用";
  }
  const lower = trimmed.toLowerCase();
  if (lower in SOURCE_TYPE_LABELS) {
    return SOURCE_TYPE_LABELS[lower];
  }
  return trimmed;
}

/**
 * Resolve browser IANA timezone without ever returning "Local" or empty string.
 */
export function resolveBrowserTimezone(): string {
  try {
    const tz = Intl.DateTimeFormat().resolvedOptions().timeZone;
    if (tz && tz.toLowerCase() !== "local") {
      return tz;
    }
  } catch {
    // Fallback below.
  }
  return "Asia/Shanghai";
}

function computeUtcOffsetLabel(timeZone: string, refDate = new Date()): string {
  try {
    const parts = new Intl.DateTimeFormat("en-US", {
      timeZone,
      timeZoneName: "shortOffset",
    }).formatToParts(refDate);
    const tzName = parts.find((p) => p.type === "timeZoneName")?.value ?? "";
    if (tzName === "GMT" || tzName === "UTC") return "UTC+0";
    if (tzName.startsWith("GMT")) {
      return `UTC${tzName.slice(3)}`;
    }
    if (tzName.startsWith("UTC")) {
      return tzName;
    }
  } catch {
    // Fallback to local offset.
  }
  const offsetMin = -refDate.getTimezoneOffset();
  const sign = offsetMin >= 0 ? "+" : "-";
  const abs = Math.abs(offsetMin);
  const hh = Math.floor(abs / 60);
  const mm = abs % 60;
  return mm > 0 ? `UTC${sign}${hh}:${String(mm).padStart(2, "0")}` : `UTC${sign}${hh}`;
}

/**
 * Convert raw server/browser timezone into a clean human-readable label.
 * Never exposes literal "Local".
 */
export function formatTimezoneReadable(raw?: string, refDate = new Date()): string {
  const trimmed = (raw ?? "").trim();
  const isLocal = !trimmed || trimmed.toLowerCase() === "local";
  const resolved = isLocal ? resolveBrowserTimezone() : trimmed;

  // Already contains an explicit "(UTC...)" suffix.
  if (/\(UTC[+-]?\d/i.test(resolved)) {
    return resolved;
  }
  // Fixed offset like "+08:00" or "-05:00"
  if (/^[+-]\d{2}:\d{2}$/.test(resolved)) {
    const sign = resolved[0];
    const hh = Number.parseInt(resolved.slice(1, 3), 10);
    const mm = Number.parseInt(resolved.slice(4, 6), 10);
    const label = mm > 0 ? `UTC${sign}${hh}:${String(mm).padStart(2, "0")}` : `UTC${sign}${hh}`;
    return `固定时区 (${label})`;
  }
  if (resolved.toUpperCase() === "UTC" || resolved.toUpperCase() === "ETC/UTC") {
    return "UTC (UTC+0)";
  }
  const offset = computeUtcOffsetLabel(resolved, refDate);
  return `${resolved} (${offset})`;
}

export function formatTimezoneShort(raw?: string, refDate = new Date()): string {
  const full = formatTimezoneReadable(raw, refDate);
  const match = full.match(/\((UTC[^)]+)\)/);
  return match ? match[1] : full;
}

export function formatDuration(ms: number): string {
  const totalMin = Math.max(0, Math.round((Number.isFinite(ms) ? ms : 0) / 60_000));
  if (totalMin < 60) return `${totalMin} 分钟`;
  const h = Math.floor(totalMin / 60);
  const m = totalMin % 60;
  return m > 0 ? `${h} 小时 ${m} 分` : `${h} 小时`;
}

export function formatDurationCompact(ms: number): string {
  const totalMin = Math.max(0, Math.round((Number.isFinite(ms) ? ms : 0) / 60_000));
  if (totalMin < 60) return `${totalMin}m`;
  const h = Math.floor(totalMin / 60);
  const m = totalMin % 60;
  return m > 0 ? `${h}h ${m}m` : `${h}h`;
}

export function formatPercent(ratio: number): string {
  const clamped = Math.max(0, Math.min(1, Number.isFinite(ratio) ? ratio : 0));
  return `${(clamped * 100).toFixed(1)}%`;
}

export function formatLocalDateISO(d: Date): string {
  const y = d.getFullYear();
  const m = String(d.getMonth() + 1).padStart(2, "0");
  const day = String(d.getDate()).padStart(2, "0");
  return `${y}-${m}-${day}`;
}

export function isValidDateISO(raw?: string): boolean {
  if (!raw || !/^\d{4}-\d{2}-\d{2}$/.test(raw)) return false;
  const [y, m, d] = raw.split("-").map((v) => Number.parseInt(v, 10));
  const dt = new Date(y, m - 1, d);
  return dt.getFullYear() === y && dt.getMonth() === m - 1 && dt.getDate() === d;
}

export function parseDateISO(raw?: string, fallbackDate = new Date()): string {
  if (raw && isValidDateISO(raw.trim())) return raw.trim();
  return formatLocalDateISO(fallbackDate);
}

export function shiftDateISO(isoDate: string, deltaDays: number): string {
  const safe = parseDateISO(isoDate);
  const [y, m, d] = safe.split("-").map((v) => Number.parseInt(v, 10));
  const dt = new Date(y, m - 1, d);
  dt.setDate(dt.getDate() + deltaDays);
  return formatLocalDateISO(dt);
}

export function getISOWeekParts(isoDate: string): { year: number; week: number; mondayISO: string } {
  const safe = parseDateISO(isoDate);
  const [y, m, d] = safe.split("-").map((v) => Number.parseInt(v, 10));
  const dt = new Date(Date.UTC(y, m - 1, d));
  const dayNum = dt.getUTCDay() || 7; // Mon=1 .. Sun=7
  const monday = new Date(dt);
  monday.setUTCDate(dt.getUTCDate() - (dayNum - 1));
  const thursday = new Date(monday);
  thursday.setUTCDate(monday.getUTCDate() + 3);
  const isoYear = thursday.getUTCFullYear();
  const jan1 = new Date(Date.UTC(isoYear, 0, 1));
  const week = Math.ceil(((thursday.getTime() - jan1.getTime()) / 86_400_000 + 1) / 7);
  const mondayISO = `${monday.getUTCFullYear()}-${String(monday.getUTCMonth() + 1).padStart(2, "0")}-${String(monday.getUTCDate()).padStart(2, "0")}`;
  return { year: isoYear, week, mondayISO };
}

export function formatMastheadTitle(
  periodType: DigestPeriod,
  dateStr: string,
  periodKey?: string,
): string {
  if (periodType === "weekly") {
    const match = (periodKey || "").match(/^(\d{4})-W(\d{2})$/i);
    if (match) {
      return `${match[1]} 第 ${Number.parseInt(match[2], 10)} 周 · 个人记忆周刊`;
    }
    const { year, week } = getISOWeekParts(dateStr);
    return `${year} 第 ${week} 周 · 个人记忆周刊`;
  }
  const safe = parseDateISO(dateStr);
  const [y, m, d] = safe.split("-").map((v) => Number.parseInt(v, 10));
  const weekday = WEEKDAY_ZH[new Date(y, m - 1, d).getDay()];
  return `${y} · ${String(m).padStart(2, "0")}月${String(d).padStart(2, "0")}日 ${weekday} · 个人记忆日报`;
}

export function formatDisplayDateTitle(
  periodType: DigestPeriod,
  dateStr: string,
  periodKey?: string,
): string {
  if (periodType === "weekly") {
    const match = (periodKey || "").match(/^(\d{4})-W(\d{2})$/i);
    if (match) {
      return `${match[1]} 第 ${Number.parseInt(match[2], 10)} 周 · 周报`;
    }
    const { year, week } = getISOWeekParts(dateStr);
    return `${year} 第 ${week} 周 · 周报`;
  }
  const safe = parseDateISO(dateStr);
  const [y, m, d] = safe.split("-").map((v) => Number.parseInt(v, 10));
  const weekday = WEEKDAY_SHORT_ZH[new Date(y, m - 1, d).getDay()];
  return `${y} 年 ${m} 月 ${d} 日 · ${weekday}`;
}

export function formatDigestRangeLabel(periodType: DigestPeriod, dateStr: string): string {
  if (periodType === "weekly") {
    const { mondayISO } = getISOWeekParts(dateStr);
    const sundayISO = shiftDateISO(mondayISO, 6);
    return `${mondayISO} ~ ${sundayISO}`;
  }
  return "00:00 ~ 23:59";
}

function parseFixedOffsetMinutes(raw: string): number | null {
  const m = raw.match(/^([+-])(\d{2}):(\d{2})$/);
  if (!m) return null;
  const sign = m[1] === "-" ? -1 : 1;
  const hh = Number.parseInt(m[2], 10);
  const mm = Number.parseInt(m[3], 10);
  return sign * (hh * 60 + mm);
}

function formatDatePartsInTimeZone(
  d: Date,
  rawTimeZone?: string,
): { y: string; mo: string; day: string; hh: string; mm: string } {
  const trimmed = (rawTimeZone ?? "").trim();
  const isLocal = !trimmed || trimmed.toLowerCase() === "local";
  if (!isLocal) {
    const fixedMin = parseFixedOffsetMinutes(trimmed);
    if (fixedMin !== null) {
      const shifted = new Date(d.getTime() + fixedMin * 60_000);
      return {
        y: String(shifted.getUTCFullYear()),
        mo: String(shifted.getUTCMonth() + 1).padStart(2, "0"),
        day: String(shifted.getUTCDate()).padStart(2, "0"),
        hh: String(shifted.getUTCHours()).padStart(2, "0"),
        mm: String(shifted.getUTCMinutes()).padStart(2, "0"),
      };
    }
    try {
      const parts = new Intl.DateTimeFormat("en-CA", {
        timeZone: trimmed,
        year: "numeric",
        month: "2-digit",
        day: "2-digit",
        hour: "2-digit",
        minute: "2-digit",
        hourCycle: "h23",
      }).formatToParts(d);
      const pick = (type: string) => parts.find((p) => p.type === type)?.value ?? "";
      const y = pick("year");
      const mo = pick("month");
      const day = pick("day");
      const hh = pick("hour") === "24" ? "00" : pick("hour");
      const mm = pick("minute");
      if (y && mo && day && hh && mm) {
        return { y, mo, day, hh, mm };
      }
    } catch {
      // Invalid IANA timezone; fall through to local wall clock.
    }
  }
  return {
    y: String(d.getFullYear()),
    mo: String(d.getMonth() + 1).padStart(2, "0"),
    day: String(d.getDate()).padStart(2, "0"),
    hh: String(d.getHours()).padStart(2, "0"),
    mm: String(d.getMinutes()).padStart(2, "0"),
  };
}

export function formatSessionClock(raw: string, timeZone?: string): string {
  if (!raw) return "";
  if (/^\d{2}:\d{2}$/.test(raw.trim())) return raw.trim();
  const d = new Date(raw);
  if (Number.isNaN(d.getTime())) return raw.slice(0, 16);
  const { hh, mm } = formatDatePartsInTimeZone(d, timeZone);
  return `${hh}:${mm}`;
}

export function formatGeneratedTime(raw?: string, timeZone?: string): string {
  if (!raw) return "";
  const d = new Date(raw);
  if (Number.isNaN(d.getTime())) return raw;
  const { hh, mm } = formatDatePartsInTimeZone(d, timeZone);
  return `${hh}:${mm}`;
}

export function formatDateTimeReadable(raw?: string, timeZone?: string): string {
  if (!raw) return "";
  const d = new Date(raw);
  if (Number.isNaN(d.getTime())) return raw;
  const { y, mo, day, hh, mm } = formatDatePartsInTimeZone(d, timeZone);
  return `${y}-${mo}-${day} ${hh}:${mm}`;
}

/**
 * Compute a deterministic content-based persistence key for a follow-up item
 * so regenerating a digest with reordered/inserted items does not transfer
 * completion checkboxes to unrelated commitments.
 */
export function buildFollowupKey(
  periodKey: string,
  item: Pick<NormalizedDigestItem, "text" | "session_ids">,
): string {
  const normText = item.text.trim().replace(/\s+/g, " ");
  const normSids = Array.from(new Set(item.session_ids.map((s) => s.trim()).filter(Boolean)))
    .sort()
    .join(",");
  const payload = `${normText}\u001f${normSids}`;
  // 32-bit FNV-1a hash — compact, deterministic, collision-safe for per-digest follow-up lists.
  let hash = 0x811c9dc5;
  for (let i = 0; i < payload.length; i += 1) {
    hash ^= payload.charCodeAt(i);
    hash = Math.imul(hash, 0x01000193);
  }
  return `${periodKey}:${(hash >>> 0).toString(36)}`;
}

export function resolveAppBaseUrl(): string {
  if (typeof window === "undefined") return "";
  const origin = window.location?.origin ?? "";
  if (!/^https?:\/\//i.test(origin)) return "";
  const pathname = window.location?.pathname || "/";
  return `${origin}${pathname}`;
}

export function formatShortTitle(title: string, maxLen = 14): string {
  const clean = (title || "").trim() || "未命名会话";
  if (clean.length <= maxLen) return clean;
  return `${clean.slice(0, maxLen - 1)}…`;
}

function asRecord(value: unknown): Record<string, unknown> | null {
  return typeof value === "object" && value !== null ? (value as Record<string, unknown>) : null;
}

function parseDigestItem(raw: unknown): NormalizedDigestItem | null {
  if (typeof raw === "string" && raw.trim()) {
    return { text: raw.trim(), session_ids: [] };
  }
  const obj = asRecord(raw);
  if (!obj) return null;
  const text = typeof obj.text === "string" ? obj.text.trim() : "";
  if (!text) return null;
  const sessionIds = Array.isArray(obj.session_ids)
    ? obj.session_ids.filter((id): id is string => typeof id === "string" && id.trim() !== "")
    : [];
  return {
    text,
    session_ids: sessionIds,
    headline: typeof obj.headline === "string" && obj.headline.trim() ? obj.headline.trim() : undefined,
    owner: typeof obj.owner === "string" && obj.owner.trim() ? obj.owner.trim() : undefined,
    due: typeof obj.due === "string" && obj.due.trim() ? obj.due.trim() : undefined,
    recorded_at:
      typeof obj.recorded_at === "string" && obj.recorded_at.trim()
        ? obj.recorded_at.trim()
        : undefined,
    device: typeof obj.device === "string" && obj.device.trim() ? obj.device.trim() : undefined,
  };
}

export function normalizeDigestResponse(
  raw: Partial<DigestResponse> | null | undefined,
  fallbackPeriod: DigestPeriod,
  fallbackDate: string,
): NormalizedDigestResponse {
  const periodType: DigestPeriod = raw?.period_type === "weekly" ? "weekly" : fallbackPeriod;
  const date = parseDateISO(raw?.date || fallbackDate);
  const periodKey =
    (raw?.period_key && raw.period_key.trim()) ||
    (periodType === "weekly"
      ? (() => {
          const { year, week } = getISOWeekParts(date);
          return `${year}-W${String(week).padStart(2, "0")}`;
        })()
      : date);

  let content: NormalizedDigestContent | null = null;
  let totalDurationMs = 0;

  if (raw?.digest) {
    const rawSessions = Array.isArray(raw.digest.sessions) ? raw.digest.sessions : [];
    const sessions: NormalizedDigestSessionRef[] = [];
    for (const entry of rawSessions) {
      const obj = asRecord(entry);
      if (!obj || typeof obj.session_id !== "string" || !obj.session_id.trim()) continue;
      const title =
        typeof obj.title === "string" && obj.title.trim() ? obj.title.trim() : "未命名会话";
      const dur = typeof obj.duration_ms === "number" && Number.isFinite(obj.duration_ms)
        ? Math.max(0, obj.duration_ms)
        : 0;
      totalDurationMs += dur;
      const startedAt = typeof obj.started_at === "string" ? obj.started_at : "";
      sessions.push({
        session_id: obj.session_id.trim(),
        title,
        short_title:
          typeof obj.short_title === "string" && obj.short_title.trim()
            ? obj.short_title.trim()
            : formatShortTitle(title),
        kind: typeof obj.kind === "string" ? obj.kind : "meeting",
        started_at: startedAt,
        clock_label: formatSessionClock(startedAt, raw?.timezone),
        duration_ms: dur,
        source_app: typeof obj.source_app === "string" ? obj.source_app : undefined,
      });
    }

    const rawSpeakers = Array.isArray(raw.digest.top_speakers) ? raw.digest.top_speakers : [];
    const parsedSpeakers: Array<Omit<NormalizedDigestSpeaker, "ratio"> & { rawRatio?: number }> = [];
    let totalTalkMs = 0;
    for (const entry of rawSpeakers) {
      const obj = asRecord(entry);
      if (!obj) continue;
      const displayName =
        (typeof obj.display_name === "string" && obj.display_name.trim()) ||
        (typeof obj.speaker_label === "string" && obj.speaker_label.trim()) ||
        "未知说话人";
      const talkMs =
        typeof obj.talk_duration_ms === "number" && Number.isFinite(obj.talk_duration_ms)
          ? Math.max(0, obj.talk_duration_ms)
          : 0;
      totalTalkMs += talkMs;
      parsedSpeakers.push({
        speaker_label: typeof obj.speaker_label === "string" ? obj.speaker_label : displayName,
        speaker_id:
          typeof obj.speaker_id === "string" && obj.speaker_id.trim()
            ? obj.speaker_id.trim()
            : undefined,
        display_name: displayName,
        is_self: Boolean(obj.is_self),
        session_count:
          typeof obj.session_count === "number" && Number.isFinite(obj.session_count)
            ? obj.session_count
            : 0,
        talk_duration_ms: talkMs,
        rawRatio:
          typeof obj.ratio === "number" && Number.isFinite(obj.ratio) ? obj.ratio : undefined,
        session_ids: Array.isArray(obj.session_ids)
          ? obj.session_ids.filter((id): id is string => typeof id === "string" && id.trim() !== "")
          : [],
      });
    }

    const topSpeakers: NormalizedDigestSpeaker[] = parsedSpeakers.map((sp) => ({
      speaker_label: sp.speaker_label,
      speaker_id: sp.speaker_id,
      display_name: sp.display_name,
      is_self: sp.is_self,
      session_count: sp.session_count,
      talk_duration_ms: sp.talk_duration_ms,
      ratio:
        sp.rawRatio !== undefined
          ? Math.max(0, Math.min(1, sp.rawRatio))
          : totalTalkMs > 0
            ? sp.talk_duration_ms / totalTalkMs
            : 0,
      session_ids: sp.session_ids,
    }));

    const mainConclusions = (
      Array.isArray(raw.digest.main_conclusions) ? raw.digest.main_conclusions : []
    )
      .map(parseDigestItem)
      .filter((item): item is NormalizedDigestItem => item !== null);

    const followUps = (Array.isArray(raw.digest.follow_ups) ? raw.digest.follow_ups : [])
      .map(parseDigestItem)
      .filter((item): item is NormalizedDigestItem => item !== null);

    const voiceNotes = (Array.isArray(raw.digest.voice_notes) ? raw.digest.voice_notes : [])
      .map(parseDigestItem)
      .filter((item): item is NormalizedDigestItem => item !== null);

    content = {
      overview: typeof raw.digest.overview === "string" ? raw.digest.overview.trim() : "",
      main_conclusions: mainConclusions,
      follow_ups: followUps,
      voice_notes: voiceNotes,
      top_speakers: topSpeakers,
      sessions,
    };
  }

  return {
    period_type: periodType,
    period_key: periodKey,
    date,
    from: raw?.from ?? "",
    to: raw?.to ?? "",
    timezone: raw?.timezone ?? "",
    cached: Boolean(raw?.cached),
    from_cache: Boolean(raw?.from_cache),
    stale: Boolean(raw?.stale),
    eligible_session_count:
      typeof raw?.eligible_session_count === "number" ? raw.eligible_session_count : 0,
    session_count: typeof raw?.session_count === "number" ? raw.session_count : 0,
    total_duration_ms: totalDurationMs,
    generated_at: raw?.generated_at,
    empty_reason: raw?.empty_reason,
    digest: content,
  };
}

/**
 * Build clean Obsidian / Feishu / personal-note ready Markdown from a digest.
 */
export function buildDigestMarkdown(
  resp: NormalizedDigestResponse,
  checkedFollowups: Record<string, boolean> = {},
  baseUrl?: string,
): string {
  const kindTitle = resp.period_type === "weekly" ? "每周记忆周报" : "每日记忆简报";
  if (!resp.digest) {
    return `# heard ${kindTitle} · ${resp.period_key}\n\n暂无已生成简报内容。\n`;
  }
  const d = resp.digest;
  const sessMap = new Map(d.sessions.map((s) => [s.session_id, s]));
  const linkBase = baseUrl !== undefined ? baseUrl : resolveAppBaseUrl();
  const buildSessionUrl = (sessionId: string) =>
    `${linkBase}#/sessions/${encodeURIComponent(sessionId)}`;

  const formatRefs = (ids: string[]): string => {
    if (!ids.length) return "";
    const parts = ids.map((id) => {
      const s = sessMap.get(id);
      if (!s) return id;
      const prefix = s.clock_label ? `${s.clock_label} ` : "";
      return `[${prefix}${s.title}](${buildSessionUrl(s.session_id)})`;
    });
    return `  \n  来源：${parts.join(" · ")}`;
  };

  const displayTitle = formatDisplayDateTitle(resp.period_type, resp.date, resp.period_key);
  const rangeLabel = formatDigestRangeLabel(resp.period_type, resp.date);
  const sessionCount = resp.eligible_session_count || resp.session_count || d.sessions.length;

  const lines: string[] = [
    `# ${kindTitle} · ${resp.period_key}`,
    "",
    `- **周期范围**：${displayTitle}（${rangeLabel}）`,
    `- **时区**：${formatTimezoneReadable(resp.timezone)}`,
    `- **覆盖会话**：${sessionCount} 场有效会话${resp.total_duration_ms > 0 ? ` · 总计 ${formatDuration(resp.total_duration_ms)}` : ""}`,
  ];
  if (resp.generated_at) {
    lines.push(`- **生成时间**：${formatDateTimeReadable(resp.generated_at, resp.timezone)}`);
  }

  lines.push("", "## 本周期总览", "", d.overview || "（无总览）");

  if (d.main_conclusions.length > 0) {
    lines.push("", "## 主线结论", "");
    d.main_conclusions.forEach((item, idx) => {
      const head = item.headline ? `**${item.headline}**：` : "";
      lines.push(`${idx + 1}. ${head}${item.text}${formatRefs(item.session_ids)}`);
    });
  }

  if (d.follow_ups.length > 0) {
    lines.push("", "## 待跟进承诺", "");
    d.follow_ups.forEach((item) => {
      const key = buildFollowupKey(resp.period_key, item);
      const checked = Boolean(checkedFollowups[key]);
      const meta = [item.owner, item.due].filter(Boolean).join(" · ");
      lines.push(
        `- [${checked ? "x" : " "}] ${item.text}${meta ? `（${meta}）` : ""}${formatRefs(item.session_ids)}`,
      );
    });
  }

  if (d.voice_notes.length > 0) {
    lines.push("", "## 语音闪念", "");
    d.voice_notes.forEach((item) => {
      const refSess = item.session_ids[0] ? sessMap.get(item.session_ids[0]) : undefined;
      const stamp = item.recorded_at || refSess?.clock_label || "";
      lines.push(`> ${item.text}${stamp ? ` — ${stamp}` : ""}`);
      if (refSess) {
        lines.push(`> 来源：[${refSess.title}](${buildSessionUrl(refSess.session_id)})`);
      }
      lines.push("");
    });
  }

  if (d.top_speakers.length > 0) {
    lines.push(
      "## 高频参与人分布",
      "",
      "| 参与人 | 参与场次 | 发言时长 | 占比 |",
      "| --- | ---: | ---: | ---: |",
    );
    d.top_speakers.forEach((sp) => {
      const label = sp.is_self ? `${sp.display_name}（本人）` : sp.display_name;
      lines.push(
        `| ${label} | ${sp.session_count} 场 | ${formatDuration(sp.talk_duration_ms)} | ${formatPercent(sp.ratio)} |`,
      );
    });
  }

  return `${lines.join("\n").trimEnd()}\n`;
}

export async function copyTextToClipboard(text: string): Promise<boolean> {
  if (typeof navigator !== "undefined" && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // Fall through to execCommand fallback.
    }
  }
  if (typeof document === "undefined") return false;
  const textarea = document.createElement("textarea");
  textarea.value = text;
  textarea.setAttribute("readonly", "");
  textarea.className = "sr-only";
  document.body.appendChild(textarea);
  textarea.select();
  let ok = false;
  try {
    ok = document.execCommand("copy");
  } catch {
    ok = false;
  } finally {
    document.body.removeChild(textarea);
  }
  return ok;
}

export function downloadMarkdownFile(filename: string, content: string): void {
  const blob = new Blob([content], { type: "text/markdown;charset=utf-8" });
  const url = URL.createObjectURL(blob);
  const link = document.createElement("a");
  link.href = url;
  link.download = filename;
  link.rel = "noopener";
  document.body.appendChild(link);
  link.click();
  document.body.removeChild(link);
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}
