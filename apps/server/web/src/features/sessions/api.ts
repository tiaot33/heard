import { apiRequest } from "@/lib/api";
import type { ListSessionsOutput } from "@/lib/types";
import type {
  SearchMemoriesOutput,
  SessionAudioAssetFull,
  SessionDetailFull,
  SessionFilters,
  TranscriptPageFull,
} from "./types";
import { resolveRollingWindowFromGranularity } from "./utils";

function browserTimezone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
  } catch {
    return "UTC";
  }
}

export function resolveAssetId(asset: SessionAudioAssetFull | null | undefined): string {
  if (!asset) return "";
  return (asset.asset_id || asset.id || "").trim();
}

export function isSlicedAsset(asset: SessionAudioAssetFull | null | undefined): boolean {
  if (!asset) return false;
  const start = Number(asset.source_offset_ms) || 0;
  const end = Number(asset.source_end_ms) || 0;
  return end > start;
}

export function buildAudioStreamUrl(
  sessionId: string,
  asset?: SessionAudioAssetFull | null,
): string {
  const base = `/api/v1/sessions/${encodeURIComponent(sessionId)}/audio`;
  const qs = new URLSearchParams();
  const assetId = resolveAssetId(asset);
  if (assetId) qs.set("asset_id", assetId);
  if (isSlicedAsset(asset)) qs.set("slice", "1");
  const suffix = qs.toString();
  return suffix ? `${base}?${suffix}` : base;
}

export async function fetchSessions(
  filters: SessionFilters,
  options: { limit?: number; cursor?: string; signal?: AbortSignal } = {},
): Promise<ListSessionsOutput> {
  const qs = new URLSearchParams();
  qs.set("limit", String(options.limit ?? 30));
  if (options.cursor) qs.set("cursor", options.cursor);
  if (filters.date) {
    qs.set("date", filters.date);
    qs.set("timezone", browserTimezone());
    qs.set("order", "desc");
  } else {
    let fromVal = filters.from;
    let toVal = filters.to;
    if (!fromVal && !toVal && filters.granularity) {
      const resolved = resolveRollingWindowFromGranularity(filters.granularity);
      if (resolved) {
        fromVal = resolved.from;
        toVal = resolved.to;
      }
    }
    if (fromVal) qs.set("from", fromVal);
    if (toVal) qs.set("to", toVal);
  }
  if (filters.kind) qs.set("kind", filters.kind);
  if (filters.source_type) qs.set("source_type", filters.source_type);
  if (filters.source_app) qs.set("source_app", filters.source_app);
  if (filters.speaker) qs.set("speaker", filters.speaker);
  if (filters.tag) qs.set("tag", filters.tag);
  if (filters.include_noise) qs.set("include_noise", "true");
  if (filters.include_duplicates) qs.set("include_duplicates", "true");
  if (filters.include_not_participated) qs.set("include_not_participated", "true");
  return apiRequest<ListSessionsOutput>(`/api/v1/sessions?${qs.toString()}`, {
    signal: options.signal,
  });
}

export async function searchMemories(
  filters: SessionFilters,
  options: { limit?: number; signal?: AbortSignal } = {},
): Promise<SearchMemoriesOutput> {
  const qs = new URLSearchParams();
  qs.set("q", filters.q.trim());
  qs.set("limit", String(options.limit ?? 40));
  if (filters.date) {
    qs.set("date", filters.date);
    qs.set("timezone", browserTimezone());
  } else {
    let fromVal = filters.from;
    let toVal = filters.to;
    if (!fromVal && !toVal && filters.granularity) {
      const resolved = resolveRollingWindowFromGranularity(filters.granularity);
      if (resolved) {
        fromVal = resolved.from;
        toVal = resolved.to;
      }
    }
    if (fromVal) qs.set("from", fromVal);
    if (toVal) qs.set("to", toVal);
  }
  if (filters.kind) qs.set("kind", filters.kind);
  if (filters.source_type) qs.set("source_type", filters.source_type);
  if (filters.source_app) qs.set("source_app", filters.source_app);
  if (filters.speaker) qs.set("speaker", filters.speaker);
  if (filters.include_noise) qs.set("include_noise", "true");
  if (filters.include_duplicates) qs.set("include_duplicates", "true");
  return apiRequest<SearchMemoriesOutput>(`/api/v1/search?${qs.toString()}`, {
    signal: options.signal,
  });
}

export async function fetchSessionDetail(
  sessionId: string,
  signal?: AbortSignal,
): Promise<SessionDetailFull> {
  return apiRequest<SessionDetailFull>(
    `/api/v1/sessions/${encodeURIComponent(sessionId)}`,
    { signal },
  );
}

export async function fetchTranscriptPage(
  sessionId: string,
  options: {
    page?: number;
    fromSeq?: number;
    fromMs?: number;
    pageSize?: number;
    includeRawSources?: boolean;
    signal?: AbortSignal;
  } = {},
): Promise<TranscriptPageFull> {
  const qs = new URLSearchParams();
  if (options.fromSeq !== undefined && options.fromSeq >= 0) {
    qs.set("from_seq", String(options.fromSeq));
  } else if (options.fromMs !== undefined && options.fromMs >= 0) {
    qs.set("from_ms", String(Math.round(options.fromMs)));
  } else {
    qs.set("page", String(options.page ?? 1));
  }
  if (options.pageSize) qs.set("page_size", String(options.pageSize));
  if (options.includeRawSources !== false) qs.set("include_raw_sources", "true");
  return apiRequest<TranscriptPageFull>(
    `/api/v1/sessions/${encodeURIComponent(sessionId)}/transcript?${qs.toString()}`,
    { signal: options.signal },
  );
}

export async function updateSessionMeta(
  sessionId: string,
  payload: {
    title?: string;
    kind?: string;
    tags?: string[];
    summary?: string;
    key_conclusions?: string[];
    undeduplicate?: boolean;
  },
): Promise<SessionDetailFull> {
  return apiRequest<SessionDetailFull>(
    `/api/v1/sessions/${encodeURIComponent(sessionId)}`,
    {
      method: "PATCH",
      body: payload,
    },
  );
}

export async function deleteSessionById(sessionId: string): Promise<void> {
  await apiRequest(`/api/v1/sessions/${encodeURIComponent(sessionId)}`, {
    method: "DELETE",
  });
}

export async function rerunSessionStage(
  sessionId: string,
  stage: "correct" | "summarize" | "embed",
): Promise<unknown> {
  return apiRequest(`/api/v1/sessions/${encodeURIComponent(sessionId)}/rerun`, {
    method: "POST",
    body: { stage },
  });
}

export async function restoreSessionRawTranscript(sessionId: string): Promise<unknown> {
  return apiRequest(
    `/api/v1/sessions/${encodeURIComponent(sessionId)}/transcript/restore-raw`,
    {
      method: "POST",
    },
  );
}

export async function editTranscriptSegment(
  sessionId: string,
  seq: number,
  payload: {
    corrected_text?: string;
    speaker_label?: string;
    expected_transcript_version?: string;
  },
): Promise<unknown> {
  return apiRequest(
    `/api/v1/sessions/${encodeURIComponent(sessionId)}/transcript/${encodeURIComponent(String(seq))}`,
    {
      method: "PATCH",
      body: payload,
    },
  );
}

export async function splitTranscriptSegment(
  sessionId: string,
  seq: number,
  payload: {
    parts: Array<{ text: string; speaker_label: string }>;
    split_anchor?: string;
    expected_transcript_version?: string;
  },
): Promise<unknown> {
  return apiRequest(
    `/api/v1/sessions/${encodeURIComponent(sessionId)}/transcript/${encodeURIComponent(String(seq))}/split`,
    {
      method: "POST",
      body: payload,
    },
  );
}

export async function assignSessionSpeaker(
  sessionId: string,
  speakerLabel: string,
  payload: {
    display_name?: string;
    speaker_id?: string;
    mark_self?: boolean;
    unbind?: boolean;
  },
): Promise<unknown> {
  return apiRequest(
    `/api/v1/sessions/${encodeURIComponent(sessionId)}/speakers/${encodeURIComponent(speakerLabel)}`,
    {
      method: "PUT",
      body: payload,
    },
  );
}
