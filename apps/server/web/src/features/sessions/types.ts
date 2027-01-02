import type {
  DuplicateSessionRef,
  PendingDraftSummary,
  SessionAudioAsset,
  SessionJobStatus,
  SpeakerOverview,
} from "@/lib/types";

export interface RefinementSummary {
  rewritten: number;
  split_sources: number;
  split_segments: number;
  speaker_fixed: number;
  dropped: number;
}

export interface RawTranscriptSource {
  text: string;
  speaker_label: string;
  start_ms: number;
  end_ms: number;
}

/**
 * Matches the real Go `service.SessionAudioAsset` JSON shape (`asset_id`),
 * while tolerating `id` from Phase 0 type stubs.
 */
export interface SessionAudioAssetFull extends Omit<SessionAudioAsset, "id" | "session_id" | "is_final_chunk" | "source_app"> {
  asset_id?: string;
  id?: string;
  session_id?: string;
  is_final_chunk?: boolean;
  source_app?: string;
}

export interface SessionDetailFull {
  session_id: string;
  title: string;
  kind: string;
  self_participated: boolean;
  duplicate_of_session_id?: string;
  dedup_dismissed?: boolean;
  duplicate_sessions?: DuplicateSessionRef[];
  started_at: string;
  ended_at: string;
  duration_ms: number;
  source_type: string;
  source_app: string;
  status: string;
  summary: string;
  key_conclusions: string[];
  tags: string[];
  speakers: SpeakerOverview[];
  echo_detected?: boolean;
  echo_segments_removed?: number;
  echo_bleed_ratio?: number;
  audio_pruned?: boolean;
  asr_provider?: string;
  correction_mode?: string;
  has_raw_transcript?: boolean;
  has_manual_edits?: boolean;
  has_corrected_segments?: boolean;
  refinement_summary?: RefinementSummary | null;
  transcript_total_pages: number;
  pending_drafts: PendingDraftSummary[];
  pending_drafts_count: number;
  audio_assets: SessionAudioAssetFull[];
  job?: SessionJobStatus;
}

export interface TranscriptEntryFull {
  seq: number;
  speaker_label: string;
  speaker?: string;
  channel?: string;
  start_ms: number;
  end_ms: number;
  start_at?: string;
  end_at?: string;
  text: string;
  raw_text?: string;
  confidence?: number;
  refinement_kind?: string;
  source_raw_id?: number;
  is_truncated_part?: boolean;
}

export interface TranscriptPageFull {
  session_id: string;
  started_at?: string;
  entries: TranscriptEntryFull[];
  raw_sources?: Record<string, RawTranscriptSource>;
  transcript_version?: string;
  page: number;
  total_pages: number;
  has_more: boolean;
  next_page?: number;
  next_from_ms?: number;
}

export interface SearchHit {
  session_id: string;
  title: string;
  kind?: string;
  self_participated?: boolean;
  duplicate_of_session_id?: string;
  started_at: string;
  source_type: string;
  source_app: string;
  start_ms: number;
  end_ms: number;
  start_at?: string;
  end_at?: string;
  segment_seq?: number;
  speaker: string;
  speaker_label: string;
  snippet: string;
  score: number;
  match_type: string;
}

export interface SearchMemoriesOutput {
  results: SearchHit[];
  total: number;
  hidden_noise_count?: number;
  hidden_duplicate_count?: number;
}

export interface SessionFilters {
  q: string;
  kind: string;
  source_type: string;
  source_app: string;
  speaker: string;
  tag: string;
  date: string;
  from: string;
  to: string;
  granularity: string;
  include_noise: boolean;
  include_duplicates: boolean;
  include_not_participated: boolean;
}

export interface FoldCounts {
  noise: number;
  duplicates: number;
  not_participated: number;
}

export type TrackViewMode = "dual" | "left" | "right";

export interface AudioTimelineEntry {
  asset: SessionAudioAssetFull;
  assetId: string;
  ordinal: number;
  offsetMs: number;
  durationMs: number;
  sourceOffsetMs: number;
  sourceEndMs: number;
  usesServerSlice: boolean;
}

export interface WaveformKeyPoint {
  index: number;
  num: string;
  shortLabel: string;
  fullLabel: string;
  lead: string;
  body: string;
  ms: number | null;
  ratio: number | null;
  seq: number | null;
}

export interface SplitDraftPart {
  text: string;
  speaker_label: string;
}

export interface SplitTranscriptDraft {
  seq: number;
  parts: [SplitDraftPart, SplitDraftPart];
  splitAnchor: string;
}
