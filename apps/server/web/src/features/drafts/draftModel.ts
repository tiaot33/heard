import type { DraftRecord } from "./draftsApi";

export const DRAFT_TYPE_LABELS: Record<string, string> = {
  rename_speaker: "重命名说话人",
  update_title: "更新标题",
  update_summary: "更新摘要",
  update_kind: "更新类型",
  update_tags: "更新标签",
};

export const DRAFT_SOURCE_LABELS: Record<string, string> = {
  voiceprint: "声纹匹配",
  llm: "AI 推断",
  pipeline: "AI 推断",
  hybrid: "声纹 + AI 联合",
  voiceprint_llm: "声纹 + AI 联合",
  external: "外部 Agent",
  external_agent: "外部 Agent",
  mcp: "外部 Agent",
};

export const DRAFT_STATUS_LABELS: Record<string, string> = {
  pending_review: "待审",
  approved: "已批准",
  rejected: "已拒绝",
};

export const SESSION_KIND_LABELS: Record<string, string> = {
  meeting: "会议",
  conversation: "对话",
  voice_note: "语音备忘",
  media_or_noise: "媒体/杂音",
  casual: "日常闲聊",
  brainstorm: "头脑风暴",
};

export function getDraftTypeLabel(editType: string): string {
  return DRAFT_TYPE_LABELS[editType] ?? "编辑建议";
}

export function getDraftSourceLabel(source: string): string {
  const key = (source || "").trim().toLowerCase();
  return DRAFT_SOURCE_LABELS[key] ?? "系统生成";
}

export function getDraftStatusLabel(status: string): string {
  return DRAFT_STATUS_LABELS[status] ?? "已处理";
}

export function getSessionKindLabel(kind: string): string {
  const key = (kind || "").trim().toLowerCase();
  return SESSION_KIND_LABELS[key] ?? kind;
}

export function getDraftSessionTitle(draft: DraftRecord): string {
  const title = (draft.session_title ?? "").trim();
  if (title) return title;
  return "未命名会话";
}

export function safeParsePayload(payloadJson: string): Record<string, unknown> {
  if (!payloadJson) return {};
  try {
    const parsed: unknown = JSON.parse(payloadJson);
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      return parsed as Record<string, unknown>;
    }
  } catch {
    // Malformed payload is handled safely in fallback rendering.
  }
  return {};
}

export function formatPrettyPayload(payloadJson: string): string {
  if (!payloadJson) return "{}";
  try {
    return JSON.stringify(JSON.parse(payloadJson), null, 2);
  } catch {
    return payloadJson;
  }
}

export type ParsedDraftDiff =
  | { kind: "rename"; fromLabel: string; toName: string }
  | { kind: "session_kind"; fromLabel: string; toLabel: string }
  | { kind: "tags"; keep: string[]; add: string[]; remove: string[] }
  | {
      kind: "text";
      oldText: string;
      newText: string;
      keyConclusions?: string[];
    };

function parseBracketList(raw: string): string[] {
  const trimmed = raw.trim().replace(/^\[/, "").replace(/\]$/, "").trim();
  if (!trimmed) return [];
  return trimmed
    .split(",")
    .map((item) => item.trim())
    .filter(Boolean);
}

export function parseDraftDiff(draft: DraftRecord): ParsedDraftDiff {
  const payload = safeParsePayload(draft.payload_json);
  const preview = (draft.diff_preview ?? "").trim();

  if (draft.edit_type === "rename_speaker") {
    const speakerLabel =
      draft.voiceprint?.speaker_label ||
      (typeof payload.speaker_label === "string" ? payload.speaker_label : "");
    const displayName =
      draft.voiceprint?.display_name ||
      (typeof payload.display_name === "string" ? payload.display_name : "");

    let fromLabel = speakerLabel || "未命名说话人";
    let toName = displayName;

    // Parse "spk_2: 旧称呼 -> 赵明远"
    const arrowIdx = preview.indexOf("->");
    if (arrowIdx >= 0) {
      const left = preview.slice(0, arrowIdx).trim();
      const right = preview.slice(arrowIdx + 2).trim();
      const colonIdx = left.indexOf(":");
      const parsedFrom = colonIdx >= 0 ? left.slice(colonIdx + 1).trim() : left;
      if (parsedFrom) fromLabel = parsedFrom;
      if (!toName && right) toName = right;
    }

    return {
      kind: "rename",
      fromLabel,
      toName: toName || "已命名说话人",
    };
  }

  if (draft.edit_type === "update_kind") {
    const payloadKind = typeof payload.kind === "string" ? payload.kind : "";
    let oldKind = "";
    let newKind = payloadKind;
    const match = preview.match(/^(?:kind:\s*)?(.+?)\s*->\s*(.+)$/i);
    if (match) {
      oldKind = match[1].trim();
      if (!newKind) newKind = match[2].trim();
    }
    return {
      kind: "session_kind",
      fromLabel: oldKind ? getSessionKindLabel(oldKind) : "原类型",
      toLabel: newKind ? getSessionKindLabel(newKind) : "新类型",
    };
  }

  if (draft.edit_type === "update_tags") {
    const afterTags = Array.isArray(payload.tags)
      ? payload.tags.map((t) => String(t).trim()).filter(Boolean)
      : [];
    let beforeTags: string[] = [];
    const match = preview.match(/^(?:tags:\s*)?\[([^\]]*)\]\s*->\s*\[([^\]]*)\]$/i);
    if (match) {
      beforeTags = parseBracketList(match[1]);
      if (afterTags.length === 0) {
        afterTags.push(...parseBracketList(match[2]));
      }
    }
    const beforeSet = new Set(beforeTags);
    const afterSet = new Set(afterTags);
    const keep = afterTags.filter((t) => beforeSet.has(t));
    const add = afterTags.filter((t) => !beforeSet.has(t));
    const remove = beforeTags.filter((t) => !afterSet.has(t));

    return { kind: "tags", keep, add, remove };
  }

  if (draft.edit_type === "update_title") {
    const payloadTitle = typeof payload.title === "string" ? payload.title.trim() : "";
    let oldText = "";
    let newText = payloadTitle;
    const arrowIdx = preview.indexOf("->");
    if (arrowIdx >= 0) {
      oldText = preview.slice(0, arrowIdx).trim();
      if (oldText === "(untitled)") oldText = "未命名会话";
      if (!newText) newText = preview.slice(arrowIdx + 2).trim();
    } else if (!oldText) {
      oldText = getDraftSessionTitle(draft);
    }
    return {
      kind: "text",
      oldText: oldText || "原标题",
      newText: newText || preview || "新标题",
    };
  }

  // update_summary or generic text diff
  const payloadSummary = typeof payload.summary === "string" ? payload.summary.trim() : "";
  const keyConclusions = Array.isArray(payload.key_conclusions)
    ? payload.key_conclusions.map((x) => String(x).trim()).filter(Boolean)
    : undefined;

  let oldSummary = "";
  let newSummary = payloadSummary;
  const cleanedPreview = preview.replace(/^summary:\s*/i, "");
  const arrowIdx = cleanedPreview.indexOf("->");
  if (arrowIdx >= 0) {
    oldSummary = cleanedPreview.slice(0, arrowIdx).trim();
    if (oldSummary === "(empty)") oldSummary = "（原摘要为空）";
    if (!newSummary) {
      newSummary = cleanedPreview
        .slice(arrowIdx + 2)
        .replace(/\s*\(key_conclusions:\s*\d+\)\s*$/i, "")
        .trim();
    }
  }
  return {
    kind: "text",
    oldText: oldSummary || "（原摘要内容）",
    newText: newSummary || preview || "（已更新摘要）",
    keyConclusions,
  };
}

export function getDraftOneLineSummary(draft: DraftRecord): string {
  const diff = parseDraftDiff(draft);
  switch (diff.kind) {
    case "rename":
      return `${diff.fromLabel} → ${diff.toName}`;
    case "session_kind":
      return `${diff.fromLabel} → ${diff.toLabel}`;
    case "tags": {
      if (diff.add.length > 0) {
        return `新增标签 ${diff.add.map((t) => `#${t}`).join(" ")}`;
      }
      if (diff.remove.length > 0) {
        return `移除标签 ${diff.remove.map((t) => `#${t}`).join(" ")}`;
      }
      return diff.keep.length > 0 ? diff.keep.map((t) => `#${t}`).join(" ") : "调整标签";
    }
    case "text":
      return diff.newText;
  }
}

export function getRenameTargetName(draft: DraftRecord): string {
  if (draft.edit_type !== "rename_speaker") return "";
  if (draft.voiceprint?.display_name) return draft.voiceprint.display_name.trim();
  const payload = safeParsePayload(draft.payload_json);
  if (typeof payload.display_name === "string") return payload.display_name.trim();
  const diff = parseDraftDiff(draft);
  return diff.kind === "rename" ? diff.toName : "";
}

export interface RenameSpeakerGroup {
  name: string;
  draftIds: string[];
}

export function computeRenameGroups(pendingDrafts: DraftRecord[]): RenameSpeakerGroup[] {
  const map = new Map<string, string[]>();
  for (const d of pendingDrafts) {
    if (d.status !== "pending_review" || d.edit_type !== "rename_speaker") continue;
    const name = getRenameTargetName(d);
    if (!name) continue;
    const existing = map.get(name);
    if (existing) {
      existing.push(d.draft_id);
    } else {
      map.set(name, [d.draft_id]);
    }
  }
  const groups: RenameSpeakerGroup[] = [];
  for (const [name, draftIds] of map.entries()) {
    if (draftIds.length >= 2) {
      groups.push({ name, draftIds });
    }
  }
  return groups.sort((a, b) => b.draftIds.length - a.draftIds.length);
}

export function formatTimeMMSS(ms: number): string {
  const totalSec = Math.max(0, Math.floor(ms / 1000));
  const mins = Math.floor(totalSec / 60);
  const secs = totalSec % 60;
  return `${String(mins).padStart(2, "0")}:${String(secs).padStart(2, "0")}`;
}

export function formatClipRange(startMs?: number, endMs?: number): string {
  const s = Math.max(0, Math.round(Number(startMs) || 0));
  const e = Math.max(0, Math.round(Number(endMs) || 0));
  if (e <= s) return "原声片段";
  const clampedEnd = Math.min(e, s + 10_000);
  return `${formatTimeMMSS(s)}–${formatTimeMMSS(clampedEnd)}`;
}

export function formatDraftDateTime(iso: string): string {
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
  return `${d.getMonth() + 1}月${d.getDate()}日 ${hhmm}`;
}

export function hasAudioPreview(draft: DraftRecord): boolean {
  if (draft.edit_type !== "rename_speaker") return false;
  if (draft.voiceprint) return true;
  return Boolean(draft.session_id);
}
