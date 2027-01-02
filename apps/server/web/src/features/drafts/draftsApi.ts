import { ApiClientError, apiRequest, getStoredToken, localizeApiError } from "@/lib/api";

export interface DraftMatchCandidate {
  speaker_id?: string;
  display_name: string;
  is_self?: boolean;
  score: number;
  same_device?: boolean;
  sample_count?: number;
}

export interface DraftVoiceprintMeta {
  speaker_label?: string;
  display_name?: string;
  speaker_id?: string;
  confidence?: number;
  margin?: number;
  speech_ms?: number;
  attribution?: string;
  conflict?: boolean;
  conflict_reason?: string;
  llm_hint?: string;
  candidates?: DraftMatchCandidate[];
  sample_start_ms?: number;
  sample_end_ms?: number;
}

export interface DraftRecord {
  draft_id: string;
  session_id: string;
  session_title?: string;
  edit_type: string;
  payload_json: string;
  diff_preview: string;
  reason: string;
  status: string;
  source: string;
  created_at: string;
  reviewed_at?: string;
  voiceprint?: DraftVoiceprintMeta;
  retroactive_drafts_created?: number;
}

export interface ListDraftsResponse {
  drafts: DraftRecord[];
  total: number;
}

export interface BatchReviewResult {
  action: string;
  processed: number;
  drafts: DraftRecord[];
  failed?: Array<{ draft_id: string; error: string }>;
  retroactive_drafts_created?: number;
}

export async function fetchDrafts(params: {
  status?: string;
  session_id?: string;
  limit?: number;
} = {}): Promise<ListDraftsResponse> {
  const qs = new URLSearchParams();
  if (params.status) qs.set("status", params.status);
  if (params.session_id) qs.set("session_id", params.session_id);
  if (params.limit) qs.set("limit", String(params.limit));
  const suffix = qs.toString();
  return apiRequest<ListDraftsResponse>(`/api/v1/drafts${suffix ? `?${suffix}` : ""}`);
}

export async function approveDraft(draftId: string): Promise<DraftRecord> {
  return apiRequest<DraftRecord>(`/api/v1/drafts/${encodeURIComponent(draftId)}/approve`, {
    method: "POST",
    body: {},
  });
}

export async function rejectDraft(draftId: string): Promise<DraftRecord> {
  return apiRequest<DraftRecord>(`/api/v1/drafts/${encodeURIComponent(draftId)}/reject`, {
    method: "POST",
    body: {},
  });
}

export async function batchReviewDrafts(
  draftIds: string[],
  action: "approve" | "reject",
): Promise<{
  processed: number;
  failed: number;
  retroactive_drafts_created: number;
}> {
  const CHUNK_SIZE = 100;
  let processed = 0;
  let failed = 0;
  let retroactive = 0;

  for (let i = 0; i < draftIds.length; i += CHUNK_SIZE) {
    const chunk = draftIds.slice(i, i + CHUNK_SIZE);
    const res = await apiRequest<BatchReviewResult>("/api/v1/drafts/batch-review", {
      method: "POST",
      body: { draft_ids: chunk, action },
    });
    processed += Number(res.processed) || 0;
    failed += Array.isArray(res.failed) ? res.failed.length : 0;
    retroactive += Number(res.retroactive_drafts_created) || 0;
  }

  return {
    processed,
    failed,
    retroactive_drafts_created: retroactive,
  };
}

export async function fetchDraftAudioPreviewBlob(
  draft: DraftRecord,
): Promise<Blob> {
  const token = getStoredToken().trim();
  const headers: Record<string, string> = {};
  if (token) {
    headers.Authorization = `Bearer ${token}`;
  }

  const primaryResp = await fetch(
    `/api/v1/drafts/${encodeURIComponent(draft.draft_id)}/audio-preview`,
    {
      method: "GET",
      headers,
      credentials: "same-origin",
    },
  );
  const primaryCT = primaryResp.headers.get("content-type") ?? "";
  if (primaryResp.ok && primaryCT.startsWith("audio/")) {
    return primaryResp.blob();
  }

  // Fallback to cropped session audio preview when clip range is known.
  const startMs = Math.max(0, Math.round(Number(draft.voiceprint?.sample_start_ms) || 0));
  const rawEndMs = Math.round(Number(draft.voiceprint?.sample_end_ms) || 0);
  if (draft.session_id && rawEndMs > startMs) {
    const endMs = Math.min(rawEndMs, startMs + 8000);
    const qs = new URLSearchParams({
      start_ms: String(startMs),
      end_ms: String(endMs),
    });
    if (draft.voiceprint?.speaker_label) {
      qs.set("speaker_label", draft.voiceprint.speaker_label);
    }
    const fallbackResp = await fetch(
      `/api/v1/sessions/${encodeURIComponent(draft.session_id)}/audio-preview?${qs.toString()}`,
      {
        method: "GET",
        headers,
        credentials: "same-origin",
      },
    );
    const fallbackCT = fallbackResp.headers.get("content-type") ?? "";
    if (fallbackResp.ok && fallbackCT.startsWith("audio/")) {
      return fallbackResp.blob();
    }
  }

  let rawMsg = "";
  try {
    const errBody = (await primaryResp.json()) as { error?: string };
    rawMsg = errBody?.error ?? "";
  } catch {
    // Ignore non-JSON error body.
  }
  throw new ApiClientError(
    localizeApiError(primaryResp.status, rawMsg || "该草稿暂无可试听的原声片段。"),
    primaryResp.status,
    rawMsg,
  );
}
