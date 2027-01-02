import type { LocalInferNodeStatus } from "@/lib/types";

export type FieldSource = "env_locked" | "db" | "yaml" | "default" | string;
export type KnownASRMode = "seed_asr" | "local_infer" | "disabled";
export type ASRMode = KnownASRMode | (string & {});
export type CloudLLMProvider = "openai_compat" | "gemini";
export type CorrectionMode = "off" | "text_sparse" | "audio_grounded";
export type CorrectionAudioMode = "auto" | "manual";
export type PipelineTestTarget = "seed_asr" | "local_infer" | "llm" | "correction";

export interface SeedASRSettingsView {
  api_key_configured: boolean;
  api_key_masked: string;
  api_key_source: FieldSource;
  resource_id: string;
  resource_id_source: FieldSource;
  base_url: string;
  base_url_source: FieldSource;
}

export interface LocalInferSettingsView {
  url: string;
  url_source: FieldSource;
  api_key_configured: boolean;
  api_key_masked: string;
  api_key_source: FieldSource;
  node?: LocalInferNodeStatus;
}

export interface LLMSettingsView {
  provider: string;
  provider_source: FieldSource;
  base_url: string;
  base_url_source: FieldSource;
  api_key_configured: boolean;
  api_key_masked: string;
  api_key_source: FieldSource;
  model: string;
  model_source: FieldSource;
  reasoning_effort: string;
  reasoning_effort_source: FieldSource;
}

export interface CorrectionSettingsView {
  enabled: boolean;
  enabled_source: FieldSource;
  audio_grounded: boolean;
  audio_grounded_source: FieldSource;
  audio_mode: string;
  audio_mode_source: FieldSource;
  provider: string;
  provider_effective: string;
  provider_source: FieldSource;
  base_url: string;
  base_url_effective: string;
  base_url_source: FieldSource;
  api_key_configured: boolean;
  api_key_effective_configured: boolean;
  api_key_masked: string;
  api_key_source: FieldSource;
  model: string;
  model_effective: string;
  model_source: FieldSource;
  reasoning_effort: string;
  reasoning_effort_effective: string;
  reasoning_effort_source: FieldSource;
}

export interface PipelineReadiness {
  asr_configured: boolean;
  asr_backend: string;
  seed_asr_ready: boolean;
  local_infer_ready: boolean;
  llm_ready: boolean;
  correction_ready: boolean;
  audio_grounded_ready: boolean;
}

export interface PipelineSettingsResponse {
  asr_mode: string;
  asr_mode_source: FieldSource;
  seed_asr: SeedASRSettingsView;
  local_infer: LocalInferSettingsView;
  llm: LLMSettingsView;
  correction: CorrectionSettingsView;
  readiness: PipelineReadiness;
  updated_at?: string;
}

export interface SeedASRSettingsUpdate {
  api_key?: string;
  resource_id?: string;
  base_url?: string;
}

export interface LocalInferSettingsUpdate {
  url?: string;
  api_key?: string;
}

export interface LLMSettingsUpdate {
  provider?: string;
  base_url?: string;
  api_key?: string;
  model?: string;
  reasoning_effort?: string;
}

export interface CorrectionSettingsUpdate {
  enabled?: boolean;
  audio_grounded?: boolean;
  audio_mode?: string;
  provider?: string;
  base_url?: string;
  api_key?: string;
  model?: string;
  reasoning_effort?: string;
}

export interface PipelineSettingsUpdateRequest {
  asr_mode?: string;
  seed_asr?: SeedASRSettingsUpdate;
  local_infer?: LocalInferSettingsUpdate;
  llm?: LLMSettingsUpdate;
  correction?: CorrectionSettingsUpdate;
}

export interface PipelineTestRequest {
  target: PipelineTestTarget;
  seed_asr?: SeedASRSettingsUpdate;
  local_infer?: LocalInferSettingsUpdate;
  llm?: LLMSettingsUpdate;
  correction?: CorrectionSettingsUpdate;
}

export interface PipelineTestResponse {
  ok: boolean;
  target: string;
  latency_ms: number;
  message: string;
  details?: Record<string, unknown>;
}

export interface SettingsDraft {
  asrMode: ASRMode;
  seedAsrApiKeyInput: string;
  seedAsrResourceId: string;
  seedAsrBaseUrl: string;
  localInferUrl: string;
  localInferApiKeyInput: string;
  llmProvider: CloudLLMProvider;
  llmBaseUrl: string;
  llmApiKeyInput: string;
  llmModel: string;
  llmReasoningEffort: string;
  correctionMode: CorrectionMode;
  correctionAudioMode: CorrectionAudioMode;
  correctionProvider: string;
  correctionBaseUrl: string;
  correctionApiKeyInput: string;
  correctionModel: string;
  correctionReasoningEffort: string;
}

export interface SettingsDiffItem {
  key: string;
  label: string;
  value: string;
}

export interface TestStatusState {
  loading?: boolean;
  ok?: boolean;
  text: string;
}

export const DEFAULT_SEED_ASR_RESOURCE_ID = "volc.seedasr.auc";
export const DEFAULT_LOCAL_INFER_URL = "http://127.0.0.1:8090";

export const REASONING_EFFORT_OPTIONS: ReadonlyArray<{ value: string; label: string }> = [
  { value: "", label: "默认（由模型决定）" },
  { value: "none", label: "none · 关闭推理" },
  { value: "minimal", label: "minimal · 极简" },
  { value: "low", label: "low · 快速低延迟" },
  { value: "medium", label: "medium · 均衡" },
  { value: "high", label: "high · 深度推理" },
  { value: "xhigh", label: "xhigh · 超高强度" },
  { value: "max", label: "max · 最大强度" },
  { value: "omit", label: "omit · 不传该参数" },
];

export function isFieldLocked(source?: FieldSource): boolean {
  return source === "env_locked";
}

export function formatFieldSource(source?: FieldSource, fallback = "默认"): string {
  switch (source) {
    case "env_locked":
      return "环境变量锁定";
    case "db":
      return "Web 已保存";
    case "yaml":
      return "YAML 配置";
    case "default":
      return fallback;
    default:
      return fallback;
  }
}

export function normalizeASRMode(raw?: string): ASRMode {
  const val = (raw ?? "").trim().toLowerCase();
  if (!val) return "disabled";
  return val;
}

export function isLegacyASRMode(mode?: string): boolean {
  const val = (mode ?? "").trim().toLowerCase();
  return val !== "" && val !== "seed_asr" && val !== "local_infer" && val !== "disabled";
}

export function normalizeCloudProvider(raw?: string): CloudLLMProvider {
  return (raw ?? "").trim().toLowerCase() === "gemini" ? "gemini" : "openai_compat";
}

export function deriveCorrectionMode(corr?: CorrectionSettingsView): CorrectionMode {
  if (!corr || !corr.enabled) return "off";
  if (corr.audio_grounded) return "audio_grounded";
  return "text_sparse";
}

export function correctionModeToFlags(mode: CorrectionMode): {
  enabled: boolean;
  audioGrounded: boolean;
} {
  if (mode === "off") return { enabled: false, audioGrounded: false };
  if (mode === "audio_grounded") return { enabled: true, audioGrounded: true };
  return { enabled: true, audioGrounded: false };
}

export function asrModeLabel(mode: ASRMode): string {
  if (mode === "seed_asr") return "云端 Seed-ASR 2.0";
  if (mode === "local_infer") return "本地推理 local-infer";
  if (mode === "disabled") return "暂不启用转写（仅归档）";
  return `旧版引擎（${mode}）`;
}

export function llmProviderLabel(provider: string): string {
  return normalizeCloudProvider(provider) === "gemini" ? "Gemini (AI Studio)" : "OpenAI 兼容";
}

export function correctionModeLabel(mode: CorrectionMode): string {
  if (mode === "off") return "关闭";
  if (mode === "text_sparse") return "纯文本稀疏校对";
  return "多模态音频精校";
}

export function snapshotToDraft(snapshot: PipelineSettingsResponse): SettingsDraft {
  return {
    asrMode: normalizeASRMode(snapshot.asr_mode),
    seedAsrApiKeyInput: "",
    seedAsrResourceId: (snapshot.seed_asr?.resource_id ?? "").trim(),
    seedAsrBaseUrl: (snapshot.seed_asr?.base_url ?? "").trim(),
    localInferUrl: (snapshot.local_infer?.url ?? "").trim(),
    localInferApiKeyInput: "",
    llmProvider: normalizeCloudProvider(snapshot.llm?.provider),
    llmBaseUrl: (snapshot.llm?.base_url ?? "").trim(),
    llmApiKeyInput: "",
    llmModel: (snapshot.llm?.model ?? "").trim(),
    llmReasoningEffort: (snapshot.llm?.reasoning_effort ?? "").trim().toLowerCase(),
    correctionMode: deriveCorrectionMode(snapshot.correction),
    correctionAudioMode:
      (snapshot.correction?.audio_mode ?? "").trim().toLowerCase() === "manual"
        ? "manual"
        : "auto",
    correctionProvider: (snapshot.correction?.provider ?? "").trim().toLowerCase(),
    correctionBaseUrl: (snapshot.correction?.base_url ?? "").trim(),
    correctionApiKeyInput: "",
    correctionModel: (snapshot.correction?.model ?? "").trim(),
    correctionReasoningEffort: (snapshot.correction?.reasoning_effort ?? "").trim().toLowerCase(),
  };
}

/**
 * Normalizes a pipeline settings API payload so partial or empty mock responses
 * always have safe nested objects and default field sources.
 */
export function normalizePipelineSettingsResponse(
  raw?: Partial<PipelineSettingsResponse> | null,
): PipelineSettingsResponse {
  const seed = raw?.seed_asr;
  const li = raw?.local_infer;
  const llm = raw?.llm;
  const corr = raw?.correction;
  const ready = raw?.readiness;
  return {
    asr_mode: raw?.asr_mode ?? "disabled",
    asr_mode_source: raw?.asr_mode_source ?? "default",
    seed_asr: {
      api_key_configured: Boolean(seed?.api_key_configured),
      api_key_masked: seed?.api_key_masked ?? "",
      api_key_source: seed?.api_key_source ?? "default",
      resource_id: seed?.resource_id ?? DEFAULT_SEED_ASR_RESOURCE_ID,
      resource_id_source: seed?.resource_id_source ?? "default",
      base_url: seed?.base_url ?? "",
      base_url_source: seed?.base_url_source ?? "default",
    },
    local_infer: {
      url: li?.url ?? DEFAULT_LOCAL_INFER_URL,
      url_source: li?.url_source ?? "default",
      api_key_configured: Boolean(li?.api_key_configured),
      api_key_masked: li?.api_key_masked ?? "",
      api_key_source: li?.api_key_source ?? "default",
      node: li?.node,
    },
    llm: {
      provider: llm?.provider ?? "openai_compat",
      provider_source: llm?.provider_source ?? "default",
      base_url: llm?.base_url ?? "",
      base_url_source: llm?.base_url_source ?? "default",
      api_key_configured: Boolean(llm?.api_key_configured),
      api_key_masked: llm?.api_key_masked ?? "",
      api_key_source: llm?.api_key_source ?? "default",
      model: llm?.model ?? "",
      model_source: llm?.model_source ?? "default",
      reasoning_effort: llm?.reasoning_effort ?? "",
      reasoning_effort_source: llm?.reasoning_effort_source ?? "default",
    },
    correction: {
      enabled: Boolean(corr?.enabled),
      enabled_source: corr?.enabled_source ?? "default",
      audio_grounded: Boolean(corr?.audio_grounded),
      audio_grounded_source: corr?.audio_grounded_source ?? "default",
      audio_mode: corr?.audio_mode ?? "auto",
      audio_mode_source: corr?.audio_mode_source ?? "default",
      provider: corr?.provider ?? "",
      provider_effective: corr?.provider_effective ?? llm?.provider ?? "openai_compat",
      provider_source: corr?.provider_source ?? "default",
      base_url: corr?.base_url ?? "",
      base_url_effective: corr?.base_url_effective ?? "",
      base_url_source: corr?.base_url_source ?? "default",
      api_key_configured: Boolean(corr?.api_key_configured),
      api_key_effective_configured: Boolean(corr?.api_key_effective_configured),
      api_key_masked: corr?.api_key_masked ?? "",
      api_key_source: corr?.api_key_source ?? "default",
      model: corr?.model ?? "",
      model_effective: corr?.model_effective ?? "",
      model_source: corr?.model_source ?? "default",
      reasoning_effort: corr?.reasoning_effort ?? "",
      reasoning_effort_effective: corr?.reasoning_effort_effective ?? "",
      reasoning_effort_source: corr?.reasoning_effort_source ?? "default",
    },
    readiness: {
      asr_configured: Boolean(ready?.asr_configured),
      asr_backend: ready?.asr_backend ?? "",
      seed_asr_ready: Boolean(ready?.seed_asr_ready),
      local_infer_ready: Boolean(ready?.local_infer_ready),
      llm_ready: Boolean(ready?.llm_ready),
      correction_ready: Boolean(ready?.correction_ready),
      audio_grounded_ready: Boolean(ready?.audio_grounded_ready),
    },
    updated_at: raw?.updated_at,
  };
}

export function hasAnyEnvLockedField(snapshot: PipelineSettingsResponse | null): boolean {
  if (!snapshot) return false;
  const sources: Array<FieldSource | undefined> = [
    snapshot.asr_mode_source,
    snapshot.seed_asr?.api_key_source,
    snapshot.seed_asr?.resource_id_source,
    snapshot.seed_asr?.base_url_source,
    snapshot.local_infer?.url_source,
    snapshot.local_infer?.api_key_source,
    snapshot.llm?.provider_source,
    snapshot.llm?.base_url_source,
    snapshot.llm?.api_key_source,
    snapshot.llm?.model_source,
    snapshot.llm?.reasoning_effort_source,
    snapshot.correction?.enabled_source,
    snapshot.correction?.audio_grounded_source,
    snapshot.correction?.audio_mode_source,
    snapshot.correction?.provider_source,
    snapshot.correction?.base_url_source,
    snapshot.correction?.api_key_source,
    snapshot.correction?.model_source,
    snapshot.correction?.reasoning_effort_source,
  ];
  return sources.some((src) => isFieldLocked(src));
}

export function hasCorrectionOverrideValues(draft: SettingsDraft): boolean {
  return Boolean(
    draft.correctionProvider.trim() ||
      draft.correctionBaseUrl.trim() ||
      draft.correctionModel.trim() ||
      draft.correctionReasoningEffort.trim() ||
      draft.correctionApiKeyInput.trim(),
  );
}

/**
 * Computes human-readable unsaved changes between the persisted server snapshot
 * and current form draft. Never includes plaintext secrets in returned values.
 */
export function computeSettingsDiffs(
  snapshot: PipelineSettingsResponse | null,
  draft: SettingsDraft | null,
): SettingsDiffItem[] {
  if (!snapshot || !draft) return [];
  const base = snapshotToDraft(snapshot);
  const diffs: SettingsDiffItem[] = [];

  if (!isFieldLocked(snapshot.asr_mode_source) && base.asrMode !== draft.asrMode) {
    diffs.push({
      key: "asr_mode",
      label: "转写引擎",
      value: asrModeLabel(draft.asrMode),
    });
  }
  if (!isFieldLocked(snapshot.seed_asr.api_key_source) && draft.seedAsrApiKeyInput.trim() !== "") {
    diffs.push({
      key: "seed_asr.api_key",
      label: "Seed-ASR API Key",
      value: "将更新密钥（保存后脱敏）",
    });
  }
  if (
    !isFieldLocked(snapshot.seed_asr.resource_id_source) &&
    base.seedAsrResourceId !== draft.seedAsrResourceId.trim()
  ) {
    diffs.push({
      key: "seed_asr.resource_id",
      label: "Seed-ASR Resource ID",
      value: draft.seedAsrResourceId.trim() || DEFAULT_SEED_ASR_RESOURCE_ID,
    });
  }
  if (
    !isFieldLocked(snapshot.seed_asr.base_url_source) &&
    base.seedAsrBaseUrl !== draft.seedAsrBaseUrl.trim()
  ) {
    diffs.push({
      key: "seed_asr.base_url",
      label: "Seed-ASR 接口地址",
      value: draft.seedAsrBaseUrl.trim() || "官方默认",
    });
  }
  if (
    !isFieldLocked(snapshot.local_infer.url_source) &&
    base.localInferUrl !== draft.localInferUrl.trim()
  ) {
    diffs.push({
      key: "local_infer.url",
      label: "本地推理地址",
      value: draft.localInferUrl.trim() || DEFAULT_LOCAL_INFER_URL,
    });
  }
  if (
    !isFieldLocked(snapshot.local_infer.api_key_source) &&
    draft.localInferApiKeyInput.trim() !== ""
  ) {
    diffs.push({
      key: "local_infer.api_key",
      label: "本地推理访问令牌",
      value: "将更新密钥（保存后脱敏）",
    });
  }
  if (!isFieldLocked(snapshot.llm.provider_source) && base.llmProvider !== draft.llmProvider) {
    diffs.push({
      key: "llm.provider",
      label: "基础 LLM 提供商",
      value: llmProviderLabel(draft.llmProvider),
    });
  }
  if (!isFieldLocked(snapshot.llm.base_url_source) && base.llmBaseUrl !== draft.llmBaseUrl.trim()) {
    diffs.push({
      key: "llm.base_url",
      label: "基础 LLM Base URL",
      value: draft.llmBaseUrl.trim() || "官方默认",
    });
  }
  if (!isFieldLocked(snapshot.llm.api_key_source) && draft.llmApiKeyInput.trim() !== "") {
    diffs.push({
      key: "llm.api_key",
      label: "基础 LLM API Key",
      value: "将更新密钥（保存后脱敏）",
    });
  }
  if (!isFieldLocked(snapshot.llm.model_source) && base.llmModel !== draft.llmModel.trim()) {
    diffs.push({
      key: "llm.model",
      label: "基础 LLM 模型",
      value: draft.llmModel.trim() || "未填写",
    });
  }
  if (
    !isFieldLocked(snapshot.llm.reasoning_effort_source) &&
    base.llmReasoningEffort !== draft.llmReasoningEffort.trim().toLowerCase()
  ) {
    diffs.push({
      key: "llm.reasoning_effort",
      label: "基础 LLM 推理强度",
      value: draft.llmReasoningEffort.trim() || "默认",
    });
  }

  const nextCorrFlags = correctionModeToFlags(draft.correctionMode);
  const snapCorrEnabled = Boolean(snapshot.correction.enabled);
  const snapCorrAudio = Boolean(snapshot.correction.audio_grounded);
  const corrModeChanged =
    (!isFieldLocked(snapshot.correction.enabled_source) &&
      snapCorrEnabled !== nextCorrFlags.enabled) ||
    (!isFieldLocked(snapshot.correction.audio_grounded_source) &&
      snapCorrAudio !== nextCorrFlags.audioGrounded &&
      // Only treat audio_grounded difference as an active diff when the user is
      // leaving off or changing the effective mode; if snapshot was already
      // disabled (enabled=false, audio_grounded=true) and UI stays "off", do not
      // mark clean form dirty on initial load.
      (nextCorrFlags.enabled || snapCorrEnabled));

  if (corrModeChanged) {
    diffs.push({
      key: "correction.mode",
      label: "逐字稿校对模式",
      value: correctionModeLabel(draft.correctionMode),
    });
  }
  if (
    !isFieldLocked(snapshot.correction.audio_mode_source) &&
    base.correctionAudioMode !== draft.correctionAudioMode
  ) {
    diffs.push({
      key: "correction.audio_mode",
      label: "音频精校触发",
      value: draft.correctionAudioMode === "auto" ? "自动全量" : "仅手动按需",
    });
  }

  const overrideChanged =
    (!isFieldLocked(snapshot.correction.provider_source) &&
      base.correctionProvider !== draft.correctionProvider.trim().toLowerCase()) ||
    (!isFieldLocked(snapshot.correction.base_url_source) &&
      base.correctionBaseUrl !== draft.correctionBaseUrl.trim()) ||
    (!isFieldLocked(snapshot.correction.model_source) &&
      base.correctionModel !== draft.correctionModel.trim()) ||
    (!isFieldLocked(snapshot.correction.reasoning_effort_source) &&
      base.correctionReasoningEffort !== draft.correctionReasoningEffort.trim().toLowerCase()) ||
    (!isFieldLocked(snapshot.correction.api_key_source) &&
      draft.correctionApiKeyInput.trim() !== "");

  if (overrideChanged) {
    diffs.push({
      key: "correction.override",
      label: "独立校对模型覆盖",
      value: draft.correctionModel.trim() || "已修改覆盖项",
    });
  }

  return diffs;
}

/**
 * Builds the minimal PATCH-like PUT payload for `/api/v1/settings/pipeline`,
 * omitting env-locked fields and empty password fields so saved secrets remain intact.
 */
export function buildPipelineUpdatePayload(
  snapshot: PipelineSettingsResponse,
  draft: SettingsDraft,
  opts: { forTest?: boolean } = {},
): PipelineSettingsUpdateRequest {
  const base = snapshotToDraft(snapshot);
  const forTest = Boolean(opts.forTest);
  const shouldSend = (source: FieldSource, nextVal: unknown, prevVal: unknown) => {
    if (isFieldLocked(source)) return false;
    if (forTest) return true;
    return nextVal !== prevVal;
  };

  const payload: PipelineSettingsUpdateRequest = {};

  if (shouldSend(snapshot.asr_mode_source, draft.asrMode, base.asrMode)) {
    payload.asr_mode = draft.asrMode;
  }

  const seedOut: SeedASRSettingsUpdate = {};
  const seedKey = draft.seedAsrApiKeyInput.trim();
  if (seedKey && !isFieldLocked(snapshot.seed_asr.api_key_source)) {
    seedOut.api_key = seedKey;
  }
  const seedRes = draft.seedAsrResourceId.trim();
  if (shouldSend(snapshot.seed_asr.resource_id_source, seedRes, base.seedAsrResourceId)) {
    seedOut.resource_id = seedRes;
  }
  const seedUrl = draft.seedAsrBaseUrl.trim();
  if (shouldSend(snapshot.seed_asr.base_url_source, seedUrl, base.seedAsrBaseUrl)) {
    seedOut.base_url = seedUrl;
  }
  if (Object.keys(seedOut).length > 0) payload.seed_asr = seedOut;

  const liOut: LocalInferSettingsUpdate = {};
  const liUrl = draft.localInferUrl.trim();
  if (shouldSend(snapshot.local_infer.url_source, liUrl, base.localInferUrl)) {
    liOut.url = liUrl;
  }
  const liKey = draft.localInferApiKeyInput.trim();
  if (liKey && !isFieldLocked(snapshot.local_infer.api_key_source)) {
    liOut.api_key = liKey;
  }
  if (Object.keys(liOut).length > 0) payload.local_infer = liOut;

  const llmOut: LLMSettingsUpdate = {};
  if (shouldSend(snapshot.llm.provider_source, draft.llmProvider, base.llmProvider)) {
    llmOut.provider = draft.llmProvider;
  }
  const llmUrl = draft.llmBaseUrl.trim();
  if (shouldSend(snapshot.llm.base_url_source, llmUrl, base.llmBaseUrl)) {
    llmOut.base_url = llmUrl;
  }
  const llmKey = draft.llmApiKeyInput.trim();
  if (llmKey && !isFieldLocked(snapshot.llm.api_key_source)) {
    llmOut.api_key = llmKey;
  }
  const llmModel = draft.llmModel.trim();
  if (shouldSend(snapshot.llm.model_source, llmModel, base.llmModel)) {
    llmOut.model = llmModel;
  }
  const llmEffort = draft.llmReasoningEffort.trim().toLowerCase();
  if (shouldSend(snapshot.llm.reasoning_effort_source, llmEffort, base.llmReasoningEffort)) {
    llmOut.reasoning_effort = llmEffort;
  }
  if (Object.keys(llmOut).length > 0) payload.llm = llmOut;

  const corrOut: CorrectionSettingsUpdate = {};
  const nextFlags = correctionModeToFlags(draft.correctionMode);
  const snapCorrEnabled = Boolean(snapshot.correction.enabled);
  const snapCorrAudio = Boolean(snapshot.correction.audio_grounded);
  if (shouldSend(snapshot.correction.enabled_source, nextFlags.enabled, snapCorrEnabled)) {
    corrOut.enabled = nextFlags.enabled;
  } else if (
    !forTest &&
    !isFieldLocked(snapshot.correction.enabled_source) &&
    !nextFlags.enabled &&
    !snapCorrEnabled &&
    snapshot.correction.enabled_source === "default" &&
    (payload.llm !== undefined ||
      draft.correctionBaseUrl.trim() !== "" ||
      draft.correctionApiKeyInput.trim() !== "" ||
      draft.correctionModel.trim() !== "")
  ) {
    // Backend implicitly activates correction once LLM or correction overrides
    // become configured unless correction.enabled=false is sent explicitly.
    corrOut.enabled = false;
  }
  if (
    shouldSend(
      snapshot.correction.audio_grounded_source,
      nextFlags.audioGrounded,
      snapCorrAudio,
    )
  ) {
    // Always clear stale audio_grounded=true when saving off or text_sparse so
    // backend cross-field validation never rejects or silently keeps audio mode.
    corrOut.audio_grounded = nextFlags.audioGrounded;
  }
  if (
    shouldSend(
      snapshot.correction.audio_mode_source,
      draft.correctionAudioMode,
      base.correctionAudioMode,
    )
  ) {
    corrOut.audio_mode = draft.correctionAudioMode;
  }
  const corrProv = draft.correctionProvider.trim().toLowerCase();
  if (shouldSend(snapshot.correction.provider_source, corrProv, base.correctionProvider)) {
    corrOut.provider = corrProv;
  }
  const corrUrl = draft.correctionBaseUrl.trim();
  if (shouldSend(snapshot.correction.base_url_source, corrUrl, base.correctionBaseUrl)) {
    corrOut.base_url = corrUrl;
  }
  const corrKey = draft.correctionApiKeyInput.trim();
  if (corrKey && !isFieldLocked(snapshot.correction.api_key_source)) {
    corrOut.api_key = corrKey;
  }
  const corrModel = draft.correctionModel.trim();
  if (shouldSend(snapshot.correction.model_source, corrModel, base.correctionModel)) {
    corrOut.model = corrModel;
  }
  const corrEffort = draft.correctionReasoningEffort.trim().toLowerCase();
  if (
    shouldSend(
      snapshot.correction.reasoning_effort_source,
      corrEffort,
      base.correctionReasoningEffort,
    )
  ) {
    corrOut.reasoning_effort = corrEffort;
  }
  if (Object.keys(corrOut).length > 0) payload.correction = corrOut;

  return payload;
}

export function buildPipelineTestPayload(
  target: PipelineTestTarget,
  snapshot: PipelineSettingsResponse,
  draft: SettingsDraft,
): PipelineTestRequest {
  const full = buildPipelineUpdatePayload(snapshot, draft, { forTest: true });
  const req: PipelineTestRequest = { target };
  if (target === "seed_asr" && full.seed_asr) req.seed_asr = full.seed_asr;
  if (target === "local_infer" && full.local_infer) req.local_infer = full.local_infer;
  if (target === "llm" && full.llm) req.llm = full.llm;
  if (target === "correction") {
    if (full.llm) req.llm = full.llm;
    if (full.correction) req.correction = full.correction;
  }
  return req;
}
