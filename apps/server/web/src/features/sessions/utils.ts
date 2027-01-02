import type {
  AudioTimelineEntry,
  RawTranscriptSource,
  RefinementSummary,
  SessionDetailFull,
  SessionFilters,
  TranscriptEntryFull,
  WaveformKeyPoint,
} from "./types";

export const PLAYBACK_SPEEDS = [1.0, 1.25, 1.5, 2.0] as const;

export const KIND_LABELS: Record<string, string> = {
  meeting: "会议",
  conversation: "对话",
  voice_note: "语音备忘",
  media_or_noise: "媒体/杂音",
};

export const SOURCE_TYPE_LABELS: Record<string, string> = {
  desktop_macos: "macOS 电脑",
  desktop_windows: "Windows 电脑",
  offline_bean: "离线录音豆",
  phone_memo: "手机备忘录",
  phone_call: "手机通话",
  manual_import: "手动导入",
};

export const SOURCE_APP_LABELS: Record<string, string> = {
  tencent_meeting: "腾讯会议",
  feishu: "飞书会议",
  dingtalk: "钉钉会议",
  wechat: "微信语音",
  zoom: "Zoom",
  teams: "Teams",
  browser: "浏览器",
  unknown: "其他应用",
};

export const STATUS_LABELS: Record<string, string> = {
  queued: "排队中",
  processing: "处理中",
  done: "已整理",
  done_empty: "无有效语音",
  failed: "处理失败",
  skipped: "已跳过",
};

export const CORRECTION_MODE_LABELS: Record<string, string> = {
  audio_grounded: "音频精校",
  multimodal: "音频精校",
  text_sparse: "文本精校",
  sparse: "文本精校",
};

export const RESOLUTION_SOURCE_LABELS: Record<string, string> = {
  dual_track: "双轨",
  voiceprint: "声纹",
  llm: "推断",
  hybrid: "混合",
  manual: "已确认",
};

export const MATCH_TYPE_LABELS: Record<string, string> = {
  fts: "全文命中",
  semantic: "语义命中",
  hybrid: "混合命中",
};

export const DEFAULT_FILTERS: SessionFilters = {
  q: "",
  kind: "",
  source_type: "",
  source_app: "",
  speaker: "",
  tag: "",
  date: "",
  from: "",
  to: "",
  granularity: "",
  include_noise: false,
  include_duplicates: false,
  include_not_participated: false,
};

export function labelKind(kind?: string): string {
  if (!kind) return "记录";
  return KIND_LABELS[kind] ?? "记录";
}

export function labelSourceType(sourceType?: string): string {
  if (!sourceType) return "其他来源";
  return SOURCE_TYPE_LABELS[sourceType] ?? "其他来源";
}

export function labelSourceApp(sourceApp?: string): string {
  const trimmed = (sourceApp ?? "").trim();
  if (!trimmed || trimmed.toLowerCase() === "unknown") return "";
  return SOURCE_APP_LABELS[trimmed] ?? trimmed;
}

export function labelSourceAppFilter(sourceApp?: string): string {
  const trimmed = (sourceApp ?? "").trim();
  if (!trimmed) return "";
  if (trimmed.toLowerCase() === "unknown") return "未标注应用";
  return SOURCE_APP_LABELS[trimmed] ?? trimmed;
}

export function labelStatus(status?: string): string {
  if (!status) return "已整理";
  return STATUS_LABELS[status] ?? "处理中";
}

export function labelCorrectionMode(mode?: string): string {
  const trimmed = (mode ?? "").trim();
  const lower = trimmed.toLowerCase();
  if (!trimmed || lower === "off" || lower === "disabled" || lower === "none") return "";
  return CORRECTION_MODE_LABELS[lower] ?? "已精校";
}

export function labelMatchType(matchType?: string): string {
  if (!matchType) return "全文命中";
  return MATCH_TYPE_LABELS[matchType] ?? "命中";
}

export function labelSpeaker(speaker?: string, speakerLabel?: string): string {
  const display = (speaker ?? "").trim();
  const label = (speakerLabel ?? "").trim();
  if (display && display !== label) return display;
  if (label === "[我]") return "我";
  if (label.startsWith("spk_")) {
    const num = Number(label.slice(4));
    if (Number.isFinite(num)) return `说话人 ${num + 1}`;
  }
  const chunkMatch = /^c(\d+)_spk_(\d+)$/.exec(label);
  if (chunkMatch) {
    return `说话人 ${Number(chunkMatch[2]) + 1}`;
  }
  return display || label || "未知说话人";
}

export function formatSpeedLabel(speed: number): string {
  if (Number.isInteger(speed)) return `${speed.toFixed(1)}x`;
  return `${String(speed)}x`;
}

export function formatMMSS(ms: number): string {
  const totalSec = Math.max(0, Math.floor(ms / 1000));
  const hours = Math.floor(totalSec / 3600);
  const mins = Math.floor((totalSec % 3600) / 60);
  const secs = totalSec % 60;
  if (hours > 0) {
    return `${hours}:${String(mins).padStart(2, "0")}:${String(secs).padStart(2, "0")}`;
  }
  return `${String(mins).padStart(2, "0")}:${String(secs).padStart(2, "0")}`;
}

export function formatDurationReadable(ms: number): string {
  const totalSec = Math.max(0, Math.round(ms / 1000));
  if (totalSec < 60) return `${totalSec} 秒`;
  const mins = Math.floor(totalSec / 60);
  const secs = totalSec % 60;
  if (mins < 60) {
    return secs > 0 ? `${mins} 分 ${secs} 秒` : `${mins} 分钟`;
  }
  const hours = Math.floor(mins / 60);
  const remMins = mins % 60;
  return remMins > 0 ? `${hours} 小时 ${remMins} 分` : `${hours} 小时`;
}

export function getLocalDateKey(date: Date): string {
  const y = date.getFullYear();
  const m = String(date.getMonth() + 1).padStart(2, "0");
  const d = String(date.getDate()).padStart(2, "0");
  return `${y}-${m}-${d}`;
}

export function getTodayDateKey(now = new Date()): string {
  return getLocalDateKey(now);
}

export function getYesterdayDateKey(now = new Date()): string {
  const prev = new Date(now.getFullYear(), now.getMonth(), now.getDate() - 1);
  return getLocalDateKey(prev);
}

export function dateBucketLabel(iso?: string, now = new Date()): string {
  if (!iso) return "更早";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "更早";
  const startOfToday = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime();
  const startOfTarget = new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();
  const diffDays = Math.round((startOfToday - startOfTarget) / 86_400_000);
  if (diffDays === 0) return "今天";
  if (diffDays === 1) return "昨天";
  if (d.getFullYear() === now.getFullYear()) {
    return `${d.getMonth() + 1} 月 ${d.getDate()} 日`;
  }
  return `${d.getFullYear()} 年 ${d.getMonth() + 1} 月 ${d.getDate()} 日`;
}

export function formatShortClock(iso?: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return `${String(d.getHours()).padStart(2, "0")}:${String(d.getMinutes()).padStart(2, "0")}`;
}

export function formatTimeRange(startedAt?: string, endedAt?: string): string {
  const start = formatShortClock(startedAt);
  const end = formatShortClock(endedAt);
  if (start && end && start !== end) return `${start}–${end}`;
  return start;
}

export function formatUtteranceClock(
  startedAtIso: string | undefined,
  offsetMs: number,
  absoluteIso?: string,
): string {
  if (absoluteIso) {
    const absDate = new Date(absoluteIso);
    if (!Number.isNaN(absDate.getTime())) {
      return `${String(absDate.getHours()).padStart(2, "0")}:${String(absDate.getMinutes()).padStart(2, "0")}:${String(absDate.getSeconds()).padStart(2, "0")}`;
    }
  }
  if (startedAtIso) {
    const base = new Date(startedAtIso);
    if (!Number.isNaN(base.getTime())) {
      const target = new Date(base.getTime() + Math.max(0, offsetMs));
      return `${String(target.getHours()).padStart(2, "0")}:${String(target.getMinutes()).padStart(2, "0")}:${String(target.getSeconds()).padStart(2, "0")}`;
    }
  }
  return formatMMSS(offsetMs);
}

export function resolveRollingWindowFromGranularity(
  granularity?: string,
  now = new Date(),
): { from: string; to: string } | null {
  const g = (granularity ?? "").trim().toLowerCase();
  if (g === "24h") {
    const fromDate = new Date(now.getTime() - 24 * 3_600_000);
    return { from: fromDate.toISOString(), to: now.toISOString() };
  }
  if (g === "7d" || g === "30d") {
    const days = g === "30d" ? 30 : 7;
    const start = new Date(now.getFullYear(), now.getMonth(), now.getDate() - (days - 1), 0, 0, 0, 0);
    return { from: start.toISOString(), to: now.toISOString() };
  }
  return null;
}

export function formatRangeFilterLabel(filters: Pick<SessionFilters, "from" | "to" | "granularity">): string {
  const g = (filters.granularity ?? "").trim().toLowerCase();
  if (g === "24h") return "近 24 小时";
  if (g === "7d") return "近 7 天";
  if (g === "30d") return "近 30 天";
  const fmt = (iso: string): string => {
    const trimmed = iso.trim();
    if (!trimmed) return "";
    const d = new Date(trimmed);
    if (Number.isNaN(d.getTime())) return trimmed.slice(0, 10);
    return getLocalDateKey(d);
  };
  const fromLabel = fmt(filters.from);
  const toLabel = fmt(filters.to);
  if (fromLabel && toLabel) {
    return fromLabel === toLabel ? fromLabel : `${fromLabel} ~ ${toLabel}`;
  }
  if (fromLabel) return `自 ${fromLabel}`;
  if (toLabel) return `至 ${toLabel}`;
  return "";
}

export function parseFiltersFromQuery(query: Record<string, string>): SessionFilters {
  const rawGran = (query.granularity ?? "").trim().toLowerCase();
  const granularity = rawGran === "24h" || rawGran === "7d" || rawGran === "30d" ? rawGran : "";
  const date = (query.date ?? "").trim();
  const from = date ? "" : (query.from ?? "").trim();
  const to = date ? "" : (query.to ?? "").trim();
  return {
    q: (query.q ?? "").trim(),
    kind: (query.kind ?? "").trim(),
    source_type: (query.source_type ?? "").trim(),
    source_app: (query.source_app ?? "").trim(),
    speaker: (query.speaker ?? "").trim(),
    tag: (query.tag ?? "").trim(),
    date,
    from,
    to,
    granularity: date ? "" : granularity,
    include_noise: query.include_noise === "true" || query.include_noise === "1",
    include_duplicates: query.include_duplicates === "true" || query.include_duplicates === "1",
    include_not_participated:
      query.include_not_participated === "true" || query.include_not_participated === "1",
  };
}

export function filtersToQueryParams(
  filters: SessionFilters,
): Record<string, string | undefined> {
  const hasDate = Boolean(filters.date);
  return {
    q: filters.q.trim() || undefined,
    kind: filters.kind || undefined,
    source_type: filters.source_type || undefined,
    source_app: filters.source_app || undefined,
    speaker: filters.speaker || undefined,
    tag: filters.tag || undefined,
    date: filters.date || undefined,
    from: hasDate ? undefined : filters.from || undefined,
    to: hasDate ? undefined : filters.to || undefined,
    granularity: hasDate ? undefined : filters.granularity || undefined,
    include_noise: filters.include_noise ? "true" : undefined,
    include_duplicates: filters.include_duplicates ? "true" : undefined,
    include_not_participated: filters.include_not_participated ? "true" : undefined,
  };
}

export function countActiveFilters(
  filters: SessionFilters,
  searchMode = Boolean(filters.q.trim()),
): number {
  let count = 0;
  if (filters.kind) count += 1;
  if (filters.source_type) count += 1;
  if (filters.source_app) count += 1;
  if (filters.speaker) count += 1;
  if (!searchMode && filters.tag) count += 1;
  if (filters.date || filters.from || filters.to || filters.granularity) count += 1;
  if (filters.include_noise) count += 1;
  if (filters.include_duplicates) count += 1;
  if (!searchMode && filters.include_not_participated) count += 1;
  return count;
}

export function filtersEqual(a: SessionFilters, b: SessionFilters): boolean {
  return (
    a.q === b.q &&
    a.kind === b.kind &&
    a.source_type === b.source_type &&
    a.source_app === b.source_app &&
    a.speaker === b.speaker &&
    a.tag === b.tag &&
    a.date === b.date &&
    a.from === b.from &&
    a.to === b.to &&
    a.granularity === b.granularity &&
    a.include_noise === b.include_noise &&
    a.include_duplicates === b.include_duplicates &&
    a.include_not_participated === b.include_not_participated
  );
}

export interface HighlightSegment {
  text: string;
  matched: boolean;
}

export function splitHighlightSegments(text: string, query: string): HighlightSegment[] {
  const source = String(text ?? "");
  const term = query.trim();
  if (!source || !term) return [{ text: source, matched: false }];

  const tokens = term
    .split(/\s+/)
    .map((t) => t.trim())
    .filter(Boolean);
  if (tokens.length === 0) return [{ text: source, matched: false }];

  const pattern = tokens
    .map((t) => t.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"))
    .join("|");
  const regex = new RegExp(`(${pattern})`, "gi");
  const parts = source.split(regex);
  const lowerTokens = new Set(tokens.map((t) => t.toLowerCase()));

  return parts
    .filter((p) => p.length > 0)
    .map((part) => ({
      text: part,
      matched: lowerTokens.has(part.toLowerCase()),
    }));
}

export interface InlineDiffOp {
  type: "equal" | "del" | "ins";
  text: string;
}

/**
 * Character-level LCS diff for Chinese/English transcript corrections.
 * Caps DP grid size at 250,000 cells to stay instantaneous on unusually long segments.
 */
export function computeInlineDiffOps(rawText: string, correctedText: string): InlineDiffOp[] {
  const a = Array.from(String(rawText ?? ""));
  const b = Array.from(String(correctedText ?? ""));
  let prefix = 0;
  const minLen = Math.min(a.length, b.length);
  while (prefix < minLen && a[prefix] === b[prefix]) {
    prefix += 1;
  }
  let suffix = 0;
  while (
    suffix < minLen - prefix &&
    a[a.length - 1 - suffix] === b[b.length - 1 - suffix]
  ) {
    suffix += 1;
  }

  const ops: InlineDiffOp[] = [];
  const pushOp = (type: InlineDiffOp["type"], chars: string | string[]) => {
    const text = typeof chars === "string" ? chars : chars.join("");
    if (!text) return;
    const prev = ops[ops.length - 1];
    if (prev && prev.type === type) {
      prev.text += text;
    } else {
      ops.push({ type, text });
    }
  };

  if (prefix > 0) pushOp("equal", a.slice(0, prefix));

  const midA = a.slice(prefix, a.length - suffix);
  const midB = b.slice(prefix, b.length - suffix);

  if (midA.length === 0) {
    pushOp("ins", midB);
  } else if (midB.length === 0) {
    pushOp("del", midA);
  } else if (midA.length * midB.length > 250_000) {
    pushOp("del", midA);
    pushOp("ins", midB);
  } else {
    const m = midA.length;
    const n = midB.length;
    const stride = n + 1;
    const dp = new Int32Array((m + 1) * stride);
    for (let i = m - 1; i >= 0; i -= 1) {
      const rowOff = i * stride;
      const nextRowOff = (i + 1) * stride;
      for (let j = n - 1; j >= 0; j -= 1) {
        if (midA[i] === midB[j]) {
          dp[rowOff + j] = dp[nextRowOff + j + 1] + 1;
        } else {
          const down = dp[nextRowOff + j];
          const right = dp[rowOff + j + 1];
          dp[rowOff + j] = down >= right ? down : right;
        }
      }
    }
    let i = 0;
    let j = 0;
    while (i < m && j < n) {
      if (midA[i] === midB[j]) {
        pushOp("equal", midA[i]);
        i += 1;
        j += 1;
      } else if (dp[(i + 1) * stride + j] >= dp[i * stride + j + 1]) {
        pushOp("del", midA[i]);
        i += 1;
      } else {
        pushOp("ins", midB[j]);
        j += 1;
      }
    }
    while (i < m) {
      pushOp("del", midA[i]);
      i += 1;
    }
    while (j < n) {
      pushOp("ins", midB[j]);
      j += 1;
    }
  }

  if (suffix > 0) pushOp("equal", a.slice(a.length - suffix));
  return ops;
}

export function isSessionDualTrack(
  detail: SessionDetailFull | null | undefined,
  entries: readonly TranscriptEntryFull[] = [],
): boolean {
  const assets = detail?.audio_assets ?? [];
  if (assets.some((a) => a?.channel_layout === "dual_me_remote")) {
    return true;
  }
  return entries.some((e) => e?.channel === "left" || e?.channel === "right");
}

export function isLeftSelfChannelEntry(
  detail: SessionDetailFull | null | undefined,
  entries: readonly TranscriptEntryFull[],
  entry: TranscriptEntryFull | null | undefined,
): boolean {
  if (!entry) return false;
  if (entry.channel === "left") return true;
  return (
    isSessionDualTrack(detail, entries) &&
    entry.speaker_label === "[我]" &&
    entry.channel !== "right"
  );
}

export interface SelectableSpeakerOption {
  label: string;
  displayName: string;
  text: string;
}

/**
 * Builds selectable speaker labels for single-utterance editing and splitting.
 * Strictly excludes literal `[我]`: dual-track left `[我]` is locked, and
 * single-track sessions must hide `[我]` to prevent corrupting channel semantics.
 */
export function collectSelectableSpeakers(
  detail: SessionDetailFull | null | undefined,
  entries: readonly TranscriptEntryFull[],
  currentLabel?: string,
): SelectableSpeakerOption[] {
  const byLabel = new Map<string, string>();
  for (const sp of detail?.speakers ?? []) {
    const lbl = (sp.speaker_label ?? "").trim();
    if (!lbl || lbl === "[我]") continue;
    byLabel.set(lbl, (sp.display_name ?? "").trim());
  }
  for (const entry of entries) {
    const lbl = (entry.speaker_label ?? "").trim();
    if (!lbl || lbl === "[我]") continue;
    if (!byLabel.has(lbl)) {
      const spName = entry.speaker && entry.speaker !== lbl ? entry.speaker.trim() : "";
      byLabel.set(lbl, spName);
    }
  }
  const cur = (currentLabel ?? "").trim();
  if (cur && cur !== "[我]" && !byLabel.has(cur)) {
    byLabel.set(cur, "");
  }
  return Array.from(byLabel.entries()).map(([label, displayName]) => {
    const friendly = labelSpeaker(displayName, label);
    const text =
      displayName && displayName !== label
        ? `${displayName} (${labelSpeaker("", label)})`
        : friendly;
    return { label, displayName, text };
  });
}

/**
 * Splits a string at a UTF-16 textarea selection offset safely without slicing
 * inside surrogate pairs, returning null if either side is empty after trimming.
 */
export function safeSplitAtCursor(
  text: string,
  cursorOffset: number,
): { left: string; right: string } | null {
  const raw = String(text ?? "");
  if (!raw || !Number.isFinite(cursorOffset)) return null;
  let pos = Math.max(0, Math.min(raw.length, Math.floor(cursorOffset)));
  if (pos <= 0 || pos >= raw.length) return null;
  // Avoid splitting between a UTF-16 high surrogate and low surrogate.
  const prevCode = raw.charCodeAt(pos - 1);
  const nextCode = raw.charCodeAt(pos);
  if (prevCode >= 0xd800 && prevCode <= 0xdbff && nextCode >= 0xdc00 && nextCode <= 0xdfff) {
    pos += 1;
  }
  const left = raw.slice(0, pos).trim();
  const right = raw.slice(pos).trim();
  if (!left || !right) return null;
  return { left, right };
}

export function hasNonZeroRefinementSummary(
  summary: RefinementSummary | null | undefined,
): boolean {
  return totalRefinementCount(summary) > 0;
}

export function totalRefinementCount(
  summary: RefinementSummary | null | undefined,
): number {
  if (!summary) return 0;
  return (
    (summary.rewritten || 0) +
    (summary.split_sources || 0) +
    (summary.speaker_fixed || 0) +
    (summary.dropped || 0)
  );
}

export function hasCorrectionDiff(entry: TranscriptEntryFull): boolean {
  return Boolean(entry.raw_text && entry.raw_text !== entry.text);
}

export function isSplitRefinementKind(kind?: string): boolean {
  return kind === "split" || kind === "manual_split";
}

export function isSpeakerFixedRefinementKind(kind?: string): boolean {
  return kind === "speaker_fixed" || kind === "manual_speaker" || kind === "rewrite_speaker";
}

export function hasExpandableRefinement(
  entry: TranscriptEntryFull,
  rawSource?: RawTranscriptSource | null,
): boolean {
  if (hasCorrectionDiff(entry)) return true;
  if (isSplitRefinementKind(entry.refinement_kind)) return true;
  if (isSpeakerFixedRefinementKind(entry.refinement_kind)) return true;
  return Boolean(rawSource && rawSource.speaker_label && rawSource.speaker_label !== entry.speaker_label);
}

export function getSpeakerToneColor(
  speakerLabel: string,
  speakerIndexMap: ReadonlyMap<string, number>,
  isSelf?: boolean,
): string {
  if (isSelf || speakerLabel === "[我]") return "#e5484d";
  const palette = ["#272c36", "#5c7494", "#7b6c8d", "#4f7a65", "#9a6b4c"];
  const idx = speakerIndexMap.get(speakerLabel) ?? 0;
  return palette[idx % palette.length];
}

function extractBigrams(text: string): Set<string> {
  const cleaned = text
    .toLowerCase()
    .replace(/[\s，。、；：！？""''（）()【】[\]《》\-—·,.!?;:]+/g, "");
  const out = new Set<string>();
  const chars = Array.from(cleaned);
  for (let i = 0; i < chars.length - 1; i += 1) {
    out.add(chars[i] + chars[i + 1]);
  }
  return out;
}

function parseExplicitTimestampMs(text: string): number | null {
  const match = /(?:^|[\s[(（])(\d{1,2}):(\d{2})(?::(\d{2}))?(?:$|[\s\])），。:：])/.exec(text);
  if (!match) return null;
  const a = Number(match[1]);
  const b = Number(match[2]);
  const c = match[3] !== undefined ? Number(match[3]) : null;
  if (c !== null) {
    return (a * 3600 + b * 60 + c) * 1000;
  }
  return (a * 60 + b) * 1000;
}

function splitConclusionLeadAndBody(text: string): {
  lead: string;
  body: string;
  shortLabel: string;
} {
  const trimmed = text.trim();
  const colonIdx = trimmed.search(/[：:]/);
  if (colonIdx > 0 && colonIdx <= 14) {
    const lead = trimmed.slice(0, colonIdx + 1);
    const body = trimmed.slice(colonIdx + 1).trim();
    const shortRaw = trimmed.slice(0, colonIdx).trim();
    const shortLabel = Array.from(shortRaw).slice(0, 6).join("");
    return { lead, body, shortLabel: shortLabel || Array.from(trimmed).slice(0, 6).join("") };
  }
  const shortLabel = Array.from(trimmed).slice(0, 6).join("");
  return { lead: "", body: trimmed, shortLabel };
}

/**
 * Derives interactive waveform key points from `session.key_conclusions`.
 * Priority:
 * 1. Explicit timestamp inside conclusion text (e.g. `02:18 ...`)
 * 2. Strong character-bigram overlap (`>= 2`) against transcript utterances
 * 3. Otherwise leave `ms`/`ratio` as `null` rather than fabricating a false anchor.
 */
export function deriveKeyPoints(
  detail: SessionDetailFull | null | undefined,
  entries: readonly TranscriptEntryFull[],
): WaveformKeyPoint[] {
  const conclusions = (detail?.key_conclusions ?? [])
    .map((c) => String(c ?? "").trim())
    .filter(Boolean);
  if (!detail || conclusions.length === 0) return [];

  const durationMs = Math.max(
    1,
    detail.duration_ms ||
      entries.reduce((maxEnd, e) => Math.max(maxEnd, e.end_ms || 0), 0) ||
      60_000,
  );
  const usedSeqs = new Set<number>();

  return conclusions.slice(0, 5).map((conclusion, idx) => {
    const { lead, body, shortLabel } = splitConclusionLeadAndBody(conclusion);
    let matchedMs: number | null = parseExplicitTimestampMs(conclusion);
    let matchedSeq: number | null = null;

    if (matchedMs !== null) {
      matchedMs = Math.max(0, Math.min(durationMs, matchedMs));
      const nearest = entries.find((e) => matchedMs! >= e.start_ms && matchedMs! <= e.end_ms);
      if (nearest) matchedSeq = nearest.seq;
    } else if (entries.length > 0) {
      const targetBigrams = extractBigrams(conclusion);
      let bestScore = 0;
      let bestEntry: TranscriptEntryFull | null = null;
      for (const entry of entries) {
        if (targetBigrams.size === 0) break;
        const entryBigrams = extractBigrams(entry.text);
        let overlap = 0;
        for (const bg of targetBigrams) {
          if (entryBigrams.has(bg)) overlap += 1;
        }
        const penalty = usedSeqs.has(entry.seq) ? 0.5 : 1;
        const score = overlap * penalty;
        if (score > bestScore) {
          bestScore = score;
          bestEntry = entry;
        }
      }
      if (bestEntry && bestScore >= 2) {
        matchedMs = Math.max(0, Math.min(durationMs, bestEntry.start_ms));
        matchedSeq = bestEntry.seq;
        usedSeqs.add(bestEntry.seq);
      }
    }

    return {
      index: idx,
      num: String(idx + 1).padStart(2, "0"),
      shortLabel,
      fullLabel:
        conclusion.length > 26
          ? `${Array.from(conclusion).slice(0, 26).join("")}…`
          : conclusion,
      lead,
      body,
      ms: matchedMs,
      ratio:
        matchedMs !== null ? Math.max(0, Math.min(1, matchedMs / durationMs)) : null,
      seq: matchedSeq,
    };
  });
}

/**
 * Builds a deterministic session-level timeline across one or more primary audio_assets,
 * matching the Go backend & legacy Web timeline calculation.
 */
export function buildAudioAssetTimeline(
  detail: SessionDetailFull | null | undefined,
): AudioTimelineEntry[] {
  const rawAssets = (detail?.audio_assets ?? []).filter((a) => !a.audio_pruned);
  if (rawAssets.length === 0) return [];

  const sessionStartMs = detail?.started_at ? Date.parse(detail.started_at) : Number.NaN;
  const hasSessionStart = Number.isFinite(sessionStartMs);
  let cumulativeMs = 0;

  return rawAssets.map((asset, idx) => {
    const assetId = (asset.asset_id || asset.id || "").trim();
    const durationMs =
      Number.isFinite(asset.duration_ms) && asset.duration_ms > 0 ? asset.duration_ms : 0;
    const assetStartMs = asset.started_at ? Date.parse(asset.started_at) : Number.NaN;
    const offsetMs =
      hasSessionStart && Number.isFinite(assetStartMs)
        ? Math.max(0, assetStartMs - sessionStartMs)
        : cumulativeMs;
    cumulativeMs = offsetMs + durationMs;

    const sourceOffsetMs =
      Number.isFinite(asset.source_offset_ms) && (asset.source_offset_ms ?? 0) > 0
        ? Number(asset.source_offset_ms)
        : 0;
    const sourceEndMs =
      Number.isFinite(asset.source_end_ms) && (asset.source_end_ms ?? 0) > 0
        ? Number(asset.source_end_ms)
        : 0;

    return {
      asset,
      assetId,
      ordinal: idx + 1,
      offsetMs,
      durationMs,
      sourceOffsetMs,
      sourceEndMs,
      usesServerSlice: sourceEndMs > sourceOffsetMs,
    };
  });
}

export function resolveSessionTotalDurationMs(
  detail: SessionDetailFull | null | undefined,
  timeline: readonly AudioTimelineEntry[],
  singleAssetMeasuredMs = 0,
): number {
  const detailDur = Math.max(0, Number(detail?.duration_ms) || 0);
  if (timeline.length <= 1) {
    return Math.max(detailDur, singleAssetMeasuredMs, timeline[0]?.durationMs || 0);
  }
  let timelineEnd = 0;
  for (const item of timeline) {
    timelineEnd = Math.max(timelineEnd, item.offsetMs + item.durationMs);
  }
  return Math.max(detailDur, timelineEnd);
}

export function findAudioAssetForSessionMs(
  timeline: readonly AudioTimelineEntry[],
  sessionMs: number,
): AudioTimelineEntry | null {
  if (timeline.length === 0) return null;
  const target = Math.max(0, Number(sessionMs) || 0);
  for (let i = 0; i < timeline.length; i += 1) {
    const item = timeline[i];
    const end =
      item.durationMs > 0
        ? item.offsetMs + item.durationMs
        : i + 1 < timeline.length
          ? timeline[i + 1].offsetMs
          : Number.POSITIVE_INFINITY;
    if (target >= item.offsetMs && target < end) {
      return item;
    }
  }
  if (target < timeline[0].offsetMs) return timeline[0];
  return timeline[timeline.length - 1];
}

export function sessionMsToAssetLocalSec(
  entry: AudioTimelineEntry,
  sessionMs: number,
): number {
  const relMs = Math.max(0, (Number(sessionMs) || 0) - entry.offsetMs);
  const clampedRelMs = entry.durationMs > 0 ? Math.min(entry.durationMs, relMs) : relMs;
  if (entry.usesServerSlice) {
    return clampedRelMs / 1000;
  }
  return (entry.sourceOffsetMs + clampedRelMs) / 1000;
}

export function assetLocalSecToSessionMs(
  entry: AudioTimelineEntry,
  localSec: number,
): number {
  const localMs = Math.max(0, Math.round((Number(localSec) || 0) * 1000));
  if (entry.usesServerSlice) {
    return entry.offsetMs + localMs;
  }
  const relMs = Math.max(0, localMs - entry.sourceOffsetMs);
  return entry.offsetMs + relMs;
}

export function buildUniformRulerLabels(durationMs: number, steps = 5): string[] {
  const safeDur = Math.max(1000, durationMs);
  const labels: string[] = [];
  for (let i = 0; i <= steps; i += 1) {
    if (i === 0) {
      labels.push("00:00");
    } else if (i === steps) {
      labels.push(formatMMSS(safeDur));
    } else {
      const rawMs = Math.round((safeDur * i) / steps);
      const snapUnit = safeDur >= 600_000 ? 60_000 : safeDur >= 60_000 ? 10_000 : 1_000;
      const snapped = Math.round(rawMs / snapUnit) * snapUnit;
      labels.push(formatMMSS(snapped));
    }
  }
  return labels;
}
