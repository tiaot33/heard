import { apiRequest } from "@/lib/api";
import type { LocalInferNodeStatus, OpsStatus } from "@/lib/types";

export interface JobItem {
  job_id: string;
  session_id: string;
  session_title?: string;
  asset_id: string;
  raw_recording_id?: string;
  job_type: string;
  status: "queued" | "processing" | "done" | "failed" | (string & {});
  stage: string;
  failed_stage?: string;
  attempts: number;
  max_attempts: number;
  next_retry_at?: string;
  last_error?: string;
  created_at: string;
  updated_at: string;
}

export interface RetryAllFailedResponse {
  retried_count: number;
  skipped_count: number;
  job_ids: string[];
}

export interface RawRecordingItem {
  raw_recording_id: string;
  original_filename: string;
  source_type: string;
  source_app?: string;
  device_name?: string;
  codec: string;
  duration_ms: number;
  byte_size: number;
  started_at: string;
  ended_at: string;
  status: string;
  effective_status: string;
  done_empty?: boolean;
  episode_count: number;
  archive_exists: boolean;
  audio_pruned?: boolean;
  latest_job_id?: string;
  latest_job_status?: string;
  latest_job_stage?: string;
  latest_job_failed_stage?: string;
  latest_job_error?: string;
  created_at: string;
  updated_at: string;
}

export interface InboxFailedItem {
  path: string;
  name: string;
  subdir?: string;
  byte_size: number;
  modified_at: string;
  has_sidecar?: boolean;
  error_message?: string;
}

export interface InboxFailedDeleteResult {
  deleted: boolean;
  filename: string;
  subdir?: string;
  removed_companions?: string[];
}

export interface InboxFailedRetryResult {
  retried: boolean;
  filename: string;
  subdir?: string;
  dest_path: string;
}

export interface LocalInferPauseResponse {
  status: string;
  paused: boolean;
  paused_at: string;
  reason: string;
  aborted_jobs: number;
  local_infer?: LocalInferNodeStatus;
}

export interface LocalInferResumeResponse {
  status: string;
  paused: boolean;
  woken_jobs: number;
  local_infer?: LocalInferNodeStatus;
}

export interface LocalInferUnloadResponse {
  status: string;
  unloaded: boolean;
}

export interface StorageCategoryStats {
  sessions: number;
  files: number;
  bytes: number;
}

export interface StorageBreakdown {
  total_files: number;
  total_bytes: number;
  pruned_sessions: number;
  categories: Record<string, StorageCategoryStats>;
}

export interface PruneStorageOutput {
  categories: string[];
  older_than_days: number;
  sessions_pruned: number;
  files_deleted: number;
  bytes_freed: number;
  files_skipped?: number;
}

export interface BackupInfo {
  filename: string;
  byte_size: number;
  created_at: string;
}

export interface CreateBackupOutput {
  backup: BackupInfo;
  integrity_ok: boolean;
  pruned_old_backups?: number;
  total_backups: number;
}

export interface RetentionRule {
  id: string;
  name: string;
  enabled: boolean;
  priority: number;
  older_than_days: number;
  kinds: string[];
  source_types: string[];
  only_self_not_participated: boolean;
  exclude_tags: string[];
  expr?: string;
  is_preset?: boolean;
  created_at: string;
  updated_at: string;
}

export interface RetentionConfigView {
  enabled: boolean;
  cron_expr: string;
  timezone: string;
  next_run_at?: string;
  last_run_at?: string;
  last_run_trigger?: string;
  last_run_sessions?: number;
  last_run_files_deleted?: number;
  last_run_bytes_freed?: number;
  last_run_files_skipped?: number;
  last_run_error?: string;
}

export interface RetentionStateOutput {
  config: RetentionConfigView;
  rules: RetentionRule[];
  protected_tag: string;
  saved_rule?: RetentionRule;
}

export interface RetentionRuleInput {
  id?: string;
  name: string;
  enabled: boolean;
  priority?: number;
  older_than_days: number;
  kinds?: string[];
  source_types?: string[];
  only_self_not_participated: boolean;
  exclude_tags?: string[];
  expr?: string;
}

export interface RetentionDryRunOutput {
  evaluated_sessions: number;
  matched_sessions: number;
  estimated_files_deleted: number;
  estimated_bytes_freed: number;
  skipped_guardrails: {
    not_done: number;
    pending_drafts: number;
    protected_tag: number;
    younger_than_min_age: number;
  };
  rule_matches: Array<{
    rule_id: string;
    rule_name: string;
    matched_sessions: number;
    estimated_bytes_freed: number;
  }>;
  samples: Array<{
    session_id: string;
    title: string;
    kind: string;
    source_type: string;
    age_days: number;
    audio_bytes: number;
    matched_rule_name: string;
  }>;
  expr_valid: boolean;
}

export interface RetentionRunOutput {
  triggered_at: string;
  trigger: string;
  matched_sessions: number;
  sessions_pruned: number;
  files_deleted: number;
  bytes_freed: number;
  files_skipped?: number;
  config: RetentionConfigView;
}

export interface EmbeddingStatusOutput {
  enabled: boolean;
  model: string;
  total_done_sessions: number;
  indexed_sessions: number;
  missing_vector_sessions: number;
  stale_model_sessions: number;
  pending_backfill_sessions: number;
  indexed_chunks: number;
  total_chunks: number;
  active_jobs: number;
  failed_jobs: number;
}

export interface EmbeddingBackfillOutput {
  model: string;
  force: boolean;
  enqueued_count: number;
  skipped_count: number;
}

export interface VoiceprintStatusOutput {
  enabled: boolean;
  mode: string;
  model_id?: string;
  health: {
    ok: boolean;
    mode?: string;
    model_id?: string;
    message?: string;
  };
  verified_embeddings: number;
  unmatched_embeddings: number;
  pending_backfill_sessions: number;
  active_jobs: number;
  failed_jobs: number;
}

export interface VoiceprintBackfillOutput {
  enqueued_count: number;
  skipped_count: number;
  model_id: string;
}

export interface PlaudTokenStatus {
  configured: boolean;
  valid: boolean;
  auth_mode?: string;
  has_refresh_token: boolean;
  has_client_id: boolean;
  expires_at?: string;
  expired: boolean;
  permissions?: string;
  error?: string;
}

export interface AnkerLarkBinaryStatus {
  configured_bin: string;
  resolved_path?: string;
  available: boolean;
  error?: string;
}

export interface PullSyncSourceStatus {
  source: string;
  enabled: boolean;
  poll_interval?: string;
  cursor: string;
  last_sync_at?: string;
  last_error?: string;
  running: boolean;
  consecutive_failures: number;
  next_attempt_at?: string;
  deleted_count?: number;
  failed_count?: number;
  token?: PlaudTokenStatus;
  binary?: AnkerLarkBinaryStatus;
}

export interface PullSyncStatusResponse {
  sources: PullSyncSourceStatus[];
}

export interface PullSyncItem {
  source_name: string;
  external_id: string;
  asset_id?: string;
  session_id?: string;
  raw_recording_id?: string;
  sha256?: string;
  status?: string;
  last_error?: string;
  created_at: string;
  updated_at?: string;
}

export interface PullSyncTriggerStats {
  source?: string;
  fetched?: number;
  ingested?: number;
  deduplicated?: number;
  failed?: number;
}

/* ── Queue & Compute API ───────────────────────────────────────────────── */

export function fetchOpsStatus(probe = false): Promise<OpsStatus> {
  return apiRequest<OpsStatus>(probe ? "/api/v1/ops/status?probe=1" : "/api/v1/ops/status");
}

export function pauseLocalInfer(abortInFlight = true): Promise<LocalInferPauseResponse> {
  return apiRequest<LocalInferPauseResponse>("/api/v1/ops/local-infer/pause", {
    method: "POST",
    body: { abort_in_flight: abortInFlight },
  });
}

export function resumeLocalInfer(): Promise<LocalInferResumeResponse> {
  return apiRequest<LocalInferResumeResponse>("/api/v1/ops/local-infer/resume", {
    method: "POST",
    body: {},
  });
}

export function unloadLocalInfer(): Promise<LocalInferUnloadResponse> {
  return apiRequest<LocalInferUnloadResponse>("/api/v1/ops/local-infer/unload", {
    method: "POST",
    body: {},
  });
}

export function fetchJobs(limit = 50, status?: string): Promise<{ jobs: JobItem[] }> {
  const qs = new URLSearchParams({ limit: String(limit) });
  if (status && status !== "all") {
    qs.set("status", status);
  }
  return apiRequest<{ jobs: JobItem[] }>(`/api/v1/jobs?${qs.toString()}`);
}

export function retryJob(jobId: string): Promise<JobItem> {
  return apiRequest<JobItem>(`/api/v1/jobs/${encodeURIComponent(jobId)}/retry`, {
    method: "POST",
    body: {},
  });
}

export function cancelJob(jobId: string): Promise<JobItem> {
  return apiRequest<JobItem>(`/api/v1/jobs/${encodeURIComponent(jobId)}/cancel`, {
    method: "POST",
    body: {},
  });
}

export function retryAllFailedJobs(): Promise<RetryAllFailedResponse> {
  return apiRequest<RetryAllFailedResponse>("/api/v1/jobs/retry-failed", {
    method: "POST",
    body: {},
  });
}

export function fetchRawRecordings(limit = 30): Promise<{ raw_recordings: RawRecordingItem[] }> {
  return apiRequest<{ raw_recordings: RawRecordingItem[] }>(
    `/api/v1/raw-recordings?limit=${limit}`,
  );
}

export function resliceRawRecording(rawId: string): Promise<Record<string, unknown>> {
  return apiRequest<Record<string, unknown>>(
    `/api/v1/raw-recordings/${encodeURIComponent(rawId)}/reslice`,
    { method: "POST", body: {} },
  );
}

export function fetchInboxFailed(): Promise<{ items: InboxFailedItem[] }> {
  return apiRequest<{ items: InboxFailedItem[] }>("/api/v1/inbox/failed");
}

function inboxFailedQuery(subdir?: string): string {
  const clean = (subdir ?? "").trim();
  return clean ? `?subdir=${encodeURIComponent(clean)}` : "";
}

export function retryInboxFailed(
  filename: string,
  subdir?: string,
): Promise<InboxFailedRetryResult> {
  return apiRequest<InboxFailedRetryResult>(
    `/api/v1/inbox/failed/${encodeURIComponent(filename)}/retry${inboxFailedQuery(subdir)}`,
    { method: "POST", body: {} },
  );
}

export function deleteInboxFailed(
  filename: string,
  subdir?: string,
): Promise<InboxFailedDeleteResult> {
  return apiRequest<InboxFailedDeleteResult>(
    `/api/v1/inbox/failed/${encodeURIComponent(filename)}${inboxFailedQuery(subdir)}`,
    { method: "DELETE" },
  );
}

/* ── Storage, Backups & Retention API ──────────────────────────────────── */

export function fetchStorageBreakdown(): Promise<StorageBreakdown> {
  return apiRequest<StorageBreakdown>("/api/v1/ops/storage");
}

export function pruneStorage(
  categories: string[],
  olderThanDays = 0,
): Promise<PruneStorageOutput> {
  return apiRequest<PruneStorageOutput>("/api/v1/ops/storage/prune", {
    method: "POST",
    body: { categories, older_than_days: olderThanDays },
  });
}

export function fetchBackups(): Promise<{ backups: BackupInfo[] }> {
  return apiRequest<{ backups: BackupInfo[] }>("/api/v1/ops/backups");
}

export function createBackup(): Promise<CreateBackupOutput> {
  return apiRequest<CreateBackupOutput>("/api/v1/ops/backup", {
    method: "POST",
    body: {},
  });
}

export function fetchRetentionState(): Promise<RetentionStateOutput> {
  return apiRequest<RetentionStateOutput>("/api/v1/ops/retention/rules");
}

export function updateRetentionSchedule(payload: {
  enabled?: boolean;
  cron_expr?: string;
  rule?: RetentionRuleInput;
}): Promise<RetentionStateOutput> {
  return apiRequest<RetentionStateOutput>("/api/v1/ops/retention/rules", {
    method: "PUT",
    body: payload,
  });
}

export function updateRetentionRuleById(
  ruleId: string,
  rule: RetentionRuleInput,
): Promise<RetentionStateOutput> {
  return apiRequest<RetentionStateOutput>(
    `/api/v1/ops/retention/rules/${encodeURIComponent(ruleId)}`,
    { method: "PUT", body: rule },
  );
}

export function deleteRetentionRule(ruleId: string): Promise<RetentionStateOutput> {
  return apiRequest<RetentionStateOutput>(
    `/api/v1/ops/retention/rules/${encodeURIComponent(ruleId)}`,
    { method: "DELETE" },
  );
}

export function dryRunRetention(payload?: {
  rule?: RetentionRuleInput;
  rule_id?: string;
  sample_limit?: number;
}): Promise<RetentionDryRunOutput> {
  return apiRequest<RetentionDryRunOutput>("/api/v1/ops/retention/dry-run", {
    method: "POST",
    body: payload ?? {},
  });
}

export function runRetentionNow(): Promise<RetentionRunOutput> {
  return apiRequest<RetentionRunOutput>("/api/v1/ops/retention/run", {
    method: "POST",
    body: {},
  });
}

/* ── Engines (Embedding + Voiceprint) API ──────────────────────────────── */

export function fetchEmbeddingStatus(): Promise<EmbeddingStatusOutput> {
  return apiRequest<EmbeddingStatusOutput>("/api/v1/ops/embeddings/status");
}

export function triggerEmbeddingBackfill(force: boolean): Promise<EmbeddingBackfillOutput> {
  return apiRequest<EmbeddingBackfillOutput>("/api/v1/ops/embeddings/backfill", {
    method: "POST",
    body: { force },
  });
}

export function fetchVoiceprintStatus(): Promise<VoiceprintStatusOutput> {
  return apiRequest<VoiceprintStatusOutput>("/api/v1/voiceprint/status");
}

export function triggerVoiceprintBackfill(force: boolean): Promise<VoiceprintBackfillOutput> {
  return apiRequest<VoiceprintBackfillOutput>("/api/v1/voiceprint/backfill", {
    method: "POST",
    body: { force },
  });
}

/* ── Hardware PullSync API ─────────────────────────────────────────────── */

export function fetchPullSyncStatus(): Promise<PullSyncStatusResponse> {
  return apiRequest<PullSyncStatusResponse>("/api/v1/pullsync/status");
}

export function triggerPullSync(source: string): Promise<PullSyncTriggerStats> {
  return apiRequest<PullSyncTriggerStats>(
    `/api/v1/pullsync/${encodeURIComponent(source)}/sync`,
    { method: "POST", body: {} },
  );
}

export function fetchPullSyncItems(
  source: string,
  limit = 20,
): Promise<{ items: PullSyncItem[] }> {
  return apiRequest<{ items: PullSyncItem[] }>(
    `/api/v1/pullsync/${encodeURIComponent(source)}/items?limit=${limit}`,
  );
}

export function clearPullSyncTombstones(
  source: string,
  status: "deleted" | "failed",
  resetCursor = true,
): Promise<{ cleared: number }> {
  return apiRequest<{ cleared: number }>(
    `/api/v1/pullsync/${encodeURIComponent(source)}/tombstones?status=${encodeURIComponent(status)}&reset_cursor=${resetCursor ? "true" : "false"}`,
    { method: "DELETE" },
  );
}

export function importPlaudToken(rawTokenPayload: string): Promise<PlaudTokenStatus> {
  return apiRequest<PlaudTokenStatus>("/api/v1/pullsync/plaud/token", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: rawTokenPayload,
  });
}
