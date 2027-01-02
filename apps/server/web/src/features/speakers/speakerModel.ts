import type { SpeakerDirectoryItem } from "@/lib/types";
import type { SpeakerEmbeddingRecord, VoiceprintClusterRecord } from "./speakersApi";

export const SOURCE_TYPE_LABELS: Record<string, string> = {
  desktop_macos: "macOS 电脑",
  desktop_windows: "Windows 电脑",
  offline_bean: "离线录音豆",
  phone_memo: "手机备忘录",
  phone_call: "手机通话",
  manual_import: "手动导入",
};

export function getSourceTypeLabel(sourceType: string): string {
  return SOURCE_TYPE_LABELS[sourceType] ?? (sourceType || "未知来源");
}

export function formatSourceBreakdown(map?: Record<string, number>): string {
  if (!map) return "";
  const entries = Object.entries(map).filter(([, count]) => Number(count) > 0);
  if (entries.length === 0) return "";
  return entries
    .map(([key, count]) => `${getSourceTypeLabel(key)} ${count}`)
    .join(" · ");
}

export function formatClusterSources(map?: Record<string, number>): string {
  if (!map) return "多源录音";
  const entries = Object.entries(map).filter(([, count]) => Number(count) > 0);
  if (entries.length === 0) return "未知来源";
  return entries
    .map(([key, count]) => `${getSourceTypeLabel(key)}${count > 1 ? ` ×${count}` : ""}`)
    .join(" · ");
}

export function getSpeakerInitial(displayName: string, isSelf?: boolean): string {
  const trimmed = (displayName ?? "").trim();
  if (!trimmed) return isSelf ? "我" : "?";
  return Array.from(trimmed)[0] ?? "?";
}

export function filterSpeakersDirectory(
  speakers: SpeakerDirectoryItem[],
  query: string,
): SpeakerDirectoryItem[] {
  const q = query.trim().toLowerCase();
  if (!q) return speakers;
  return speakers.filter(
    (s) =>
      (s.display_name || "").toLowerCase().includes(q) ||
      (s.notes || "").toLowerCase().includes(q),
  );
}

export function filterClusters(
  clusters: VoiceprintClusterRecord[],
  query: string,
): VoiceprintClusterRecord[] {
  const q = query.trim().toLowerCase();
  if (!q) return clusters;
  return clusters.filter((c) => {
    if (c.suggested_name?.display_name.toLowerCase().includes(q)) return true;
    return c.members.some((m) =>
      (m.session_title || "").toLowerCase().includes(q),
    );
  });
}

export function formatTimeMMSS(ms: number): string {
  const totalSec = Math.max(0, Math.floor(ms / 1000));
  const mins = Math.floor(totalSec / 60);
  const secs = totalSec % 60;
  return `${String(mins).padStart(2, "0")}:${String(secs).padStart(2, "0")}`;
}

export function formatClipRangeMs(startMs?: number, endMs?: number): string {
  const s = Math.max(0, Math.round(Number(startMs) || 0));
  const e = Math.max(0, Math.round(Number(endMs) || 0));
  if (e <= s) return "原声片段";
  const clamped = Math.min(e, s + 8000);
  return `${formatTimeMMSS(s)}–${formatTimeMMSS(clamped)}`;
}

export function formatSpeechSeconds(ms?: number): string {
  const sec = Math.max(0, Number(ms) || 0) / 1000;
  return `${sec.toFixed(1)}s`;
}

export function formatShortDate(iso?: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  const now = new Date();
  const startToday = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime();
  const startTarget = new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();
  const diffDays = Math.round((startToday - startTarget) / 86_400_000);
  const hhmm = d.toLocaleTimeString("zh-CN", {
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  });
  if (diffDays === 0) return `今天 ${hhmm}`;
  if (diffDays === 1) return `昨天 ${hhmm}`;
  return `${d.getMonth() + 1}月${d.getDate()}日`;
}

export function extractUniqueSessionsFromEmbeddings(
  embeddings: SpeakerEmbeddingRecord[],
): Array<{ session_id: string; session_title: string; source_type: string; created_at: string }> {
  const seen = new Set<string>();
  const out: Array<{
    session_id: string;
    session_title: string;
    source_type: string;
    created_at: string;
  }> = [];
  for (const emb of embeddings) {
    if (!emb.session_id || seen.has(emb.session_id)) continue;
    seen.add(emb.session_id);
    out.push({
      session_id: emb.session_id,
      session_title: emb.session_title || "未命名会话",
      source_type: emb.source_type,
      created_at: emb.created_at,
    });
  }
  return out;
}
