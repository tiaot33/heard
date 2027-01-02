import {
  ApiClientError,
  apiRequest,
  getStoredToken,
  localizeApiError,
} from "@/lib/api";
import type { SpeakerDirectoryItem } from "@/lib/types";

export interface SpeakerEmbeddingRecord {
  id: string;
  speaker_id: string;
  session_id: string;
  session_title: string;
  speaker_label: string;
  source_type: string;
  model_id: string;
  speech_ms: number;
  quality_score: number;
  verified: boolean;
  sample_start_ms: number;
  sample_end_ms: number;
  created_at: string;
}

export interface ClusterMemberRecord {
  embedding_id: string;
  session_id: string;
  session_title: string;
  session_started_at?: string;
  speaker_label: string;
  source_type: string;
  speech_ms: number;
  quality_score: number;
  sample_start_ms: number;
  sample_end_ms: number;
  similarity: number;
}

export interface ClusterNameCandidate {
  display_name: string;
  hit_sessions: number;
  avg_confidence?: number;
}

export interface VoiceprintClusterRecord {
  cluster_id: string;
  session_count: number;
  total_speech_ms: number;
  source_types?: Record<string, number>;
  representative?: ClusterMemberRecord;
  members: ClusterMemberRecord[];
  suggested_name?: ClusterNameCandidate;
  name_candidates?: ClusterNameCandidate[];
}

export interface VoiceprintClustersResponse {
  enabled: boolean;
  model_id?: string;
  threshold: number;
  total_unmatched: number;
  pending_draft_samples: number;
  multi_session_clusters: number;
  singleton_clusters: number;
  clusters: VoiceprintClusterRecord[];
}

export interface VoiceprintStatusResponse {
  enabled: boolean;
  mode: string;
  model_id?: string;
  verified_embeddings: number;
  unmatched_embeddings: number;
}

export interface MergeSpeakersResponse {
  target_speaker_id: string;
  source_speaker_id: string;
  display_name: string;
  rebound_sessions: number;
  rebound_embeddings: number;
  retroactive_drafts_created?: number;
}

export interface AssignSpeakerResponse {
  session_id: string;
  speaker_label: string;
  speaker_id?: string;
  display_name?: string;
  retroactive_drafts_created?: number;
}

export async function fetchSpeakersDirectory(): Promise<SpeakerDirectoryItem[]> {
  const res = await apiRequest<{ speakers?: SpeakerDirectoryItem[] }>("/api/v1/speakers");
  return Array.isArray(res.speakers) ? res.speakers : [];
}

export async function fetchVoiceprintClustersDetailed(): Promise<VoiceprintClustersResponse> {
  const res = await apiRequest<VoiceprintClustersResponse>("/api/v1/voiceprint/clusters");
  return {
    enabled: Boolean(res.enabled),
    model_id: res.model_id,
    threshold: Number(res.threshold) || 0,
    total_unmatched: Number(res.total_unmatched) || 0,
    pending_draft_samples: Number(res.pending_draft_samples) || 0,
    multi_session_clusters: Number(res.multi_session_clusters) || 0,
    singleton_clusters: Number(res.singleton_clusters) || 0,
    clusters: Array.isArray(res.clusters) ? res.clusters : [],
  };
}

export async function fetchVoiceprintStatus(): Promise<VoiceprintStatusResponse | null> {
  try {
    return await apiRequest<VoiceprintStatusResponse>("/api/v1/voiceprint/status");
  } catch {
    return null;
  }
}

export async function fetchSpeakerEmbeddings(
  speakerId: string,
): Promise<SpeakerEmbeddingRecord[]> {
  const res = await apiRequest<{ embeddings?: SpeakerEmbeddingRecord[] }>(
    `/api/v1/speakers/${encodeURIComponent(speakerId)}/embeddings`,
  );
  return Array.isArray(res.embeddings) ? res.embeddings : [];
}

export async function updateSpeakerProfile(
  speakerId: string,
  payload: { display_name: string; notes: string },
): Promise<SpeakerDirectoryItem> {
  return apiRequest<SpeakerDirectoryItem>(
    `/api/v1/speakers/${encodeURIComponent(speakerId)}`,
    {
      method: "PATCH",
      body: payload,
    },
  );
}

export async function mergeDuplicateSpeaker(
  targetSpeakerId: string,
  sourceSpeakerId: string,
): Promise<MergeSpeakersResponse> {
  return apiRequest<MergeSpeakersResponse>(
    `/api/v1/speakers/${encodeURIComponent(targetSpeakerId)}/merge`,
    {
      method: "POST",
      body: { source_speaker_id: sourceSpeakerId },
    },
  );
}

export async function deleteVoiceprintSample(embeddingId: string): Promise<void> {
  await apiRequest<{ embedding_id: string; deleted: boolean }>(
    `/api/v1/voiceprint/embeddings/${encodeURIComponent(embeddingId)}`,
    {
      method: "DELETE",
      body: {},
    },
  );
}

export async function assignClusterSpeaker(
  sessionId: string,
  speakerLabel: string,
  payload: { speaker_id?: string; display_name?: string; mark_self?: boolean },
): Promise<AssignSpeakerResponse> {
  return apiRequest<AssignSpeakerResponse>(
    `/api/v1/sessions/${encodeURIComponent(sessionId)}/speakers/${encodeURIComponent(speakerLabel)}`,
    {
      method: "PUT",
      body: payload,
    },
  );
}

export async function fetchSessionAudioPreviewBlob(
  sessionId: string,
  startMs: number,
  endMs: number,
  speakerLabel?: string,
): Promise<Blob> {
  const token = getStoredToken().trim();
  const headers: Record<string, string> = {};
  if (token) {
    headers.Authorization = `Bearer ${token}`;
  }
  const safeStart = Math.max(0, Math.round(Number(startMs) || 0));
  const rawEnd = Math.round(Number(endMs) || 0);
  const safeEnd = rawEnd > safeStart ? Math.min(rawEnd, safeStart + 8000) : safeStart + 6000;

  const qs = new URLSearchParams({
    start_ms: String(safeStart),
    end_ms: String(safeEnd),
  });
  if (speakerLabel) {
    qs.set("speaker_label", speakerLabel);
  }

  const resp = await fetch(
    `/api/v1/sessions/${encodeURIComponent(sessionId)}/audio-preview?${qs.toString()}`,
    {
      method: "GET",
      headers,
      credentials: "same-origin",
    },
  );
  const ct = resp.headers.get("content-type") ?? "";
  if (resp.ok && ct.startsWith("audio/")) {
    return resp.blob();
  }

  let rawMsg = "";
  try {
    const errBody = (await resp.json()) as { error?: string };
    rawMsg = errBody?.error ?? "";
  } catch {
    // Ignore non-JSON error body.
  }
  throw new ApiClientError(
    localizeApiError(resp.status, rawMsg || "该样本暂无可试听的原声片段。"),
    resp.status,
    rawMsg,
  );
}
