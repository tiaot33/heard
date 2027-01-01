export interface LocalInferRuntimeStatus {
  backend?: string;
  threads: number;
  preload: boolean;
  idle_unload_sec: number;
  max_upload_bytes: number;
  upload_timeout_sec: number;
  auto_download: boolean;
}

export interface LocalInferNodeStatus {
  configured: boolean;
  discovered: boolean;
  active: boolean;
  online: boolean;
  url?: string;
  device?: string;
  asr_backend?: string;
  diarizer_backend?: string;
  aligner_backend?: string;
  models_loaded: boolean;
  active_jobs: number;
  queued_jobs: number;
  max_queue_size: number;
  queue_depth: number;
  paused: boolean;
  paused_at?: string;
  pause_reason?: string;
  runtime?: LocalInferRuntimeStatus;
  last_checked_at?: string;
  last_error?: string;
}

export interface UsageBudgetStatus {
  daily_cost_limit_usd: number;
  daily_cloud_asr_minutes: number;
  today_paid_cost_usd: number;
  today_cloud_asr_ms: number;
  today_cloud_asr_minutes: number;
  cost_ratio: number;
  asr_ratio: number;
  tripped: boolean;
  trip_reason?: string;
  message?: string;
  override_active: boolean;
  override_date?: string;
  local_date: string;
  resumes_at: string;
  updated_at?: string;
  woken_jobs?: number;
}

export interface Capabilities {
  version: string;
  max_upload_bytes: number;
  timezone: string;
  asr_configured: boolean;
  asr_backend: string;
  local_infer_active: boolean;
  local_infer_online: boolean;
  local_infer?: LocalInferNodeStatus;
  llm_configured: boolean;
  correction_enabled: boolean;
  correction_audio_grounded?: boolean;
  correction_audio_mode?: string;
  embedding_configured: boolean;
  voiceprint_enabled: boolean;
  budget?: UsageBudgetStatus;
}

export interface OpsStatus {
  asr_configured: boolean;
  asr_backend: string;
  voiceprint_enabled: boolean;
  local_infer?: LocalInferNodeStatus;
  budget?: UsageBudgetStatus;
}

export interface AudioSessionResponse {
  ok: boolean;
  session_id: string;
  expires_in_seconds: number;
}

export interface DraftCountResponse {
  count: number;
  status: string;
}

export interface SessionSummary {
  session_id: string;
  title: string;
  kind: string;
  self_participated: boolean;
  duplicate_of_session_id?: string;
  started_at: string;
  ended_at: string;
  duration_ms: number;
  source_type: string;
  source_app: string;
  status: string;
  tags: string[];
  summary_preview: string;
}

export interface ListSessionsOutput {
  sessions: SessionSummary[];
  next_cursor?: string;
  has_more: boolean;
  hidden_noise_count?: number;
  hidden_duplicate_count?: number;
  hidden_not_participated_count?: number;
}

export interface SpeakerOverview {
  speaker_label: string;
  speaker_id?: string;
  display_name?: string;
  is_self?: boolean;
  talk_duration_ms: number;
  turn_count: number;
  talk_ratio: number;
  resolution_source?: string;
  confidence?: number;
  confirmed_at?: string;
  sample_start_ms?: number;
  sample_end_ms?: number;
}

export interface PendingDraftSummary {
  draft_id: string;
  edit_type: string;
  diff_preview: string;
  reason: string;
  source: string;
  created_at: string;
}

export interface DuplicateSessionRef {
  session_id: string;
  title: string;
  source_type: string;
  started_at: string;
  ended_at: string;
  duration_ms: number;
  status: string;
}

export interface SessionAudioAsset {
  id: string;
  session_id: string;
  chunk_index: number;
  is_final_chunk: boolean;
  role: string;
  source_type: string;
  source_app: string;
  channel_layout: string;
  sample_rate_hz: number;
  codec: string;
  started_at: string;
  ended_at: string;
  duration_ms: number;
  byte_size: number;
  original_filename: string;
  audio_pruned?: boolean;
  source_offset_ms?: number;
  source_end_ms?: number;
}

export interface SessionJobStatus {
  job_id: string;
  job_type: string;
  status: string;
  stage: string;
  failed_stage?: string;
  attempts: number;
  max_attempts: number;
  last_error?: string;
  updated_at?: string;
}

export interface SessionOverview {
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
  transcript_total_pages: number;
  pending_drafts: PendingDraftSummary[];
  pending_drafts_count: number;
}

export interface SessionDetailResponse extends SessionOverview {
  has_corrected_segments?: boolean;
  audio_assets: SessionAudioAsset[];
  job?: SessionJobStatus;
}

export interface TranscriptEntry {
  seq: number;
  speaker_label: string;
  speaker?: string;
  channel: string;
  start_ms: number;
  end_ms: number;
  text: string;
  raw_text?: string;
  confidence?: number;
  refinement_kind?: string;
}

export interface TranscriptPageOutput {
  session_id: string;
  page: number;
  total_pages: number;
  has_more: boolean;
  started_at?: string;
  entries: TranscriptEntry[];
}

export interface SourceBreakdown {
  session_count: number;
  duration_ms: number;
  ratio: number;
}

export interface TagCount {
  tag: string;
  count: number;
}

export interface VoiceStatsOutput {
  period: string;
  from: string;
  to: string;
  total_duration_ms: number;
  session_count: number;
  hidden_noise_count?: number;
  hidden_duplicate_count?: number;
  by_kind: Record<string, SourceBreakdown>;
  by_source_type: Record<string, SourceBreakdown>;
  by_source_app: Record<string, SourceBreakdown>;
  self_talk_duration_ms: number;
  self_talk_ratio: number;
  remote_talk_duration_ms: number;
  total_turns: number;
  top_tags: TagCount[];
}

export interface DigestResponse {
  period_type: string;
  period_key: string;
  date: string;
  from: string;
  to: string;
  timezone: string;
  cached: boolean;
  from_cache?: boolean;
  stale: boolean;
  eligible_session_count: number;
  session_count: number;
  generated_at?: string;
  empty_reason?: string;
  digest?: {
    overview?: string;
    main_conclusions?: unknown[];
    follow_ups?: unknown[];
    voice_notes?: unknown[];
    top_speakers?: unknown[];
    sessions?: unknown[];
  };
}

export interface SpeakerDirectoryItem {
  speaker_id: string;
  display_name: string;
  is_self?: boolean;
  notes: string;
  session_count: number;
  verified_embedding_count: number;
  embeddings_by_source_type?: Record<string, number>;
  created_at: string;
  updated_at: string;
}

export interface UnmatchedClustersOutput {
  enabled: boolean;
  model_id?: string;
  threshold: number;
  total_unmatched: number;
  pending_draft_samples: number;
  multi_session_clusters: number;
  singleton_clusters: number;
  clusters: Array<Record<string, unknown>>;
}

export interface HotwordItem {
  term: string;
  created_at: string;
}

export interface EditDraftItem {
  draft_id: string;
  session_id: string;
  edit_type: string;
  payload_json: string;
  diff_preview: string;
  reason: string;
  status: string;
  source: string;
  created_at: string;
  reviewed_at?: string;
}

export type RouteId =
  | "sessions"
  | "digests"
  | "stats"
  | "drafts"
  | "speakers"
  | "hotwords"
  | "settings"
  | "usage"
  | "ops"
  | "upload";

export type RailTab = "memories" | "digests" | "people";

export type OpsSubtab = "queue" | "storage" | "compute" | "sync" | (string & {});

export interface RouteState {
  route: RouteId;
  sessionId?: string;
  opsSubtab?: OpsSubtab;
  query: Record<string, string>;
  hash: string;
}
