import type { UsageBudgetStatus } from "@/lib/types";

export type UsageRange = "today" | "7d" | "30d" | "all";
export type UsageCurrency = "CNY" | "USD";
export type ChartMetric = "cost" | "tokens" | "calls" | "audio";
export type BreakdownTab = "model" | "stage";
export type LedgerTab = "cloud" | "failures" | "slowest";
export type SlowestScope = "cloud" | "local" | "all";

export interface ModelPricingRule {
  provider?: string;
  model: string;
  display_name?: string;
  input_per_1m_usd: number;
  cached_input_per_1m_usd: number;
  audio_input_per_1m_usd: number;
  output_per_1m_usd: number;
  reasoning_per_1m_usd?: number;
  audio_per_hour_usd: number;
  free?: boolean;
}

export interface ModelsDevCatalogStatus {
  source_url: string;
  synced: boolean;
  synced_at?: string;
  last_checked_at?: string;
  model_count: number;
  last_error?: string;
}

export interface UsagePricingView {
  usd_to_cny: number;
  display_currency: string;
  models: ModelPricingRule[];
  updated_at?: string;
  recalculated_count?: number;
  catalog: ModelsDevCatalogStatus;
}

export interface OpsUsageKPI {
  today_cost_usd: number;
  week_cost_usd: number;
  month_cost_usd: number;
  range_cost_usd: number;
  total_calls: number;
  ok_calls: number;
  error_calls: number;
  success_rate: number;
  audio_duration_ms: number;
  cloud_asr_duration_ms: number;
  total_tokens: number;
  input_tokens: number;
  audio_input_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  cached_tokens: number;
  avg_latency_ms: number;
}

export interface CloudUsageKPI {
  today_cost_usd: number;
  week_cost_usd: number;
  month_cost_usd: number;
  range_cost_usd: number;
  calls: number;
  ok_calls: number;
  error_calls: number;
  success_rate: number;
  avg_latency_ms: number;
  total_tokens: number;
  input_tokens: number;
  audio_input_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  cached_tokens: number;
  cloud_asr_duration_ms: number;
  audio_refine_duration_ms: number;
  unpriced_calls: number;
  unpriced_tokens: number;
}

export interface LocalUsageKPI {
  calls: number;
  ok_calls: number;
  error_calls: number;
  success_rate: number;
  avg_latency_ms: number;
  audio_duration_ms: number;
}

export interface UsageBreakdownItem {
  stage?: string;
  provider?: string;
  model?: string;
  is_local?: boolean;
  cloud_calls?: number;
  local_calls?: number;
  pricing_status?: string;
  pricing_source?: string;
  zero_cost_cloud_calls?: number;
  calls: number;
  ok_calls: number;
  error_calls: number;
  error_rate: number;
  audio_duration_ms: number;
  input_tokens: number;
  audio_input_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  cached_tokens: number;
  total_tokens: number;
  avg_latency_ms: number;
  estimated_cost_usd: number;
}

export interface UnpricedModelSummary {
  provider: string;
  model: string;
  calls: number;
  total_tokens: number;
  audio_duration_ms: number;
  suggested_rule?: ModelPricingRule;
}

export interface RecalculableZeroCostInfo {
  count: number;
  estimated_usd: number;
}

export interface UsageDailyPoint {
  date: string;
  calls: number;
  ok_calls: number;
  error_calls: number;
  audio_duration_ms: number;
  total_tokens: number;
  estimated_cost_usd: number;
  cloud_calls: number;
  local_calls: number;
  cloud_tokens: number;
  cloud_cost_usd: number;
  cloud_audio_ms: number;
  local_audio_ms: number;
}

export interface UsageEvent {
  id: string;
  created_at: string;
  session_id?: string;
  job_id?: string;
  stage: string;
  provider: string;
  model: string;
  audio_duration_ms: number;
  input_tokens: number;
  audio_input_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  cached_tokens: number;
  latency_ms: number;
  status: string;
  error_code?: string;
  estimated_cost_usd: number;
}

export interface OpsUsageReport {
  range: string;
  timezone: string;
  from?: string;
  to?: string;
  currency: string;
  usd_to_cny: number;
  kpi: OpsUsageKPI;
  cloud_kpi: CloudUsageKPI;
  local_kpi: LocalUsageKPI;
  by_stage: UsageBreakdownItem[];
  by_model: UsageBreakdownItem[];
  unpriced_models: UnpricedModelSummary[];
  recalculable_zero_cost: RecalculableZeroCostInfo;
  daily: UsageDailyPoint[];
  recent_cloud_calls: UsageEvent[];
  recent_failures: UsageEvent[];
  slowest_calls: UsageEvent[];
  cloud_slowest_calls: UsageEvent[];
  budget: UsageBudgetStatus;
  pricing: UsagePricingView;
}

export interface UpdateUsagePricingRequest {
  usd_to_cny: number;
  display_currency: UsageCurrency;
  models: ModelPricingRule[];
  recalculate_unpriced?: boolean;
}

export interface UpdateUsageBudgetRequest {
  daily_cost_limit_usd: number;
  daily_cloud_asr_minutes: number;
  clear_override?: boolean;
}

export interface RecalculateUsageResult {
  scope: string;
  scanned: number;
  updated: number;
  delta_usd: number;
  total_usd: number;
}

export interface SyncUsagePricingResult {
  catalog: ModelsDevCatalogStatus;
  not_modified?: boolean;
  recalculated_count?: number;
  recalculated_delta_usd?: number;
  recalculated_total_usd?: number;
}

/** Minimal read-only projection from GET /api/v1/settings/pipeline for configured model check */
export interface PipelineModelConfigSnapshot {
  asr_mode?: string;
  seed_asr?: {
    api_key_configured?: boolean;
    resource_id?: string;
  };
  llm?: {
    provider?: string;
    model?: string;
    api_key_configured?: boolean;
  };
  correction?: {
    enabled?: boolean;
    provider_effective?: string;
    model_effective?: string;
    api_key_effective_configured?: boolean;
  };
}

export type ConfiguredModelPriceStatus = "matched" | "unpriced" | "unverified";

export interface ConfiguredModelPriceCheck {
  provider: string;
  model: string;
  status: ConfiguredModelPriceStatus;
  matched: boolean;
  suggestedRule?: ModelPricingRule;
}

export const USAGE_RANGE_OPTIONS: ReadonlyArray<{ id: UsageRange; label: string; title: string }> = [
  { id: "today", label: "今日", title: "今日" },
  { id: "7d", label: "7 天", title: "近 7 天" },
  { id: "30d", label: "30 天", title: "近 30 天" },
  { id: "all", label: "全部", title: "全部历史" },
];

export function usageRangeTitle(range: UsageRange): string {
  return USAGE_RANGE_OPTIONS.find((item) => item.id === range)?.title ?? "近 7 天";
}

export function formatCost(usd: number, currency: UsageCurrency, rate: number): string {
  const safeUsd = Number.isFinite(usd) && usd > 0 ? usd : 0;
  const safeRate = Number.isFinite(rate) && rate > 0 ? rate : 7.2;
  const val = currency === "CNY" ? safeUsd * safeRate : safeUsd;
  const sym = currency === "CNY" ? "¥" : "$";
  if (val === 0) return `${sym}0.00`;
  if (val < 0.01) return `${sym}${val.toFixed(4)}`;
  return `${sym}${val.toFixed(2)}`;
}

export function formatCompactNumber(n: number): string {
  if (!Number.isFinite(n) || n <= 0) return "0";
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(2)}M`;
  if (n >= 1_000) return `${(n / 1_000).toFixed(n >= 100_000 ? 0 : 1)}K`;
  return String(Math.round(n));
}

export function formatLatencyMs(ms: number): string {
  if (!Number.isFinite(ms) || ms <= 0) return "—";
  if (ms >= 1000) return `${(ms / 1000).toFixed(1)}s`;
  return `${Math.round(ms)}ms`;
}

export function formatAudioDurationMinutes(ms: number): string {
  if (!Number.isFinite(ms) || ms <= 0) return "—";
  return `${(ms / 60_000).toFixed(1)}m`;
}

export function formatStageLabel(stage?: string): string {
  switch ((stage ?? "").trim().toLowerCase()) {
    case "asr":
      return "语音转写（ASR）";
    case "audio_refine":
      return "多模态音频精校";
    case "text_correct":
      return "纯文本稀疏校对";
    case "summarize":
      return "纪要与关键结论";
    case "embedding":
      return "语义向量索引";
    case "relisten":
      return "按需复听精校";
    case "digest":
      return "每日/每周简报";
    default:
      return stage || "未知阶段";
  }
}

export function formatStatusLabel(status?: string): string {
  switch ((status ?? "").trim().toLowerCase()) {
    case "ok":
      return "成功";
    case "rate_limited":
      return "限流";
    case "timeout":
      return "超时";
    default:
      return "失败";
  }
}

export function formatEventTime(iso?: string): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso.slice(0, 16);
  const mm = String(d.getMonth() + 1).padStart(2, "0");
  const dd = String(d.getDate()).padStart(2, "0");
  const hh = String(d.getHours()).padStart(2, "0");
  const min = String(d.getMinutes()).padStart(2, "0");
  return `${mm}-${dd} ${hh}:${min}`;
}

export function formatShortTimestamp(iso?: string): string {
  if (!iso) return "尚未同步";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  });
}

function normalizeModelTail(model: string): string {
  const m = model.trim().toLowerCase();
  const idx = m.lastIndexOf("/");
  return idx >= 0 ? m.slice(idx + 1) : m;
}

export function modelProviderKey(provider: string, model: string): string {
  return `${provider.trim().toLowerCase()}\0${normalizeModelTail(model)}`;
}

function matchesCustomPricingRule(
  rules: ModelPricingRule[],
  provider: string,
  model: string,
): boolean {
  const prov = provider.trim().toLowerCase();
  if (prov === "local_infer") return true;
  const mod = model.trim().toLowerCase();
  const modTail = normalizeModelTail(model);
  for (const r of rules) {
    const rp = (r.provider ?? "").trim().toLowerCase();
    const rm = (r.model ?? "").trim().toLowerCase();
    const rmTail = normalizeModelTail(r.model ?? "");
    const hasRate =
      Boolean(r.free) ||
      r.input_per_1m_usd > 0 ||
      r.cached_input_per_1m_usd > 0 ||
      r.audio_input_per_1m_usd > 0 ||
      r.output_per_1m_usd > 0 ||
      (r.reasoning_per_1m_usd ?? 0) > 0 ||
      r.audio_per_hour_usd > 0;
    if (!hasRate) continue;
    if (rp && prov && rp !== prov) continue;
    if (rm === "" || rm === "*") {
      if (rp && rp === prov) return true;
      continue;
    }
    if (mod && (rm === mod || rmTail === modTail)) return true;
    if (
      modTail &&
      rmTail &&
      (modTail.startsWith(`${rmTail}-`) ||
        modTail.startsWith(`${rmTail}.`) ||
        modTail.startsWith(`${rmTail}:`))
    ) {
      return true;
    }
  }
  return false;
}

/**
 * Builds the focused "已配置模型单价" checklist covering ONLY:
 * 1) Cloud models actually invoked in `report.by_model` (excluding local_infer), and
 * 2) Cloud models currently configured in `pipeline` settings.
 * Never surfaces irrelevant global catalog totals.
 */
export function buildConfiguredModelChecks(
  report: OpsUsageReport | null,
  pipeline: PipelineModelConfigSnapshot | null,
): ConfiguredModelPriceCheck[] {
  if (!report) return [];

  const unpricedMap = new Map<string, UnpricedModelSummary>();
  for (const u of report.unpriced_models ?? []) {
    const prov = (u.provider ?? "").trim().toLowerCase();
    const key = modelProviderKey(prov, u.model);
    if (normalizeModelTail(u.model)) unpricedMap.set(key, u);
  }

  const map = new Map<string, ConfiguredModelPriceCheck>();

  // 1) All called cloud models from report.by_model (authoritative pricing_status from server).
  for (const item of report.by_model ?? []) {
    if (item.is_local || (item.provider ?? "").toLowerCase() === "local_infer") continue;
    const model = (item.model ?? "").trim();
    if (!model) continue;
    const provider = (item.provider ?? "").trim().toLowerCase() || "openai_compat";
    const key = modelProviderKey(provider, model);
    const status: ConfiguredModelPriceStatus =
      item.pricing_status === "unpriced" ? "unpriced" : "matched";
    const unpricedInfo = unpricedMap.get(key);
    map.set(key, {
      provider,
      model,
      status,
      matched: status === "matched",
      suggestedRule: unpricedInfo?.suggested_rule,
    });
  }

  // 2) Currently configured cloud models from pipeline settings (even if 0 calls in range).
  const configuredCandidates: Array<{ provider: string; model: string }> = [];
  if (pipeline) {
    if (pipeline.asr_mode === "seed_asr" || pipeline.seed_asr?.api_key_configured) {
      const rid = (pipeline.seed_asr?.resource_id ?? "").trim() || "volc.seedasr.auc";
      configuredCandidates.push({ provider: "seed_asr", model: rid });
    }
    const llmModel = (pipeline.llm?.model ?? "").trim();
    if (llmModel) {
      configuredCandidates.push({
        provider: (pipeline.llm?.provider ?? "").trim().toLowerCase() || "openai_compat",
        model: llmModel,
      });
    }
    if (pipeline.correction?.enabled) {
      const corrModel = (pipeline.correction?.model_effective ?? "").trim();
      if (corrModel) {
        configuredCandidates.push({
          provider:
            (pipeline.correction?.provider_effective ?? "").trim().toLowerCase() ||
            "openai_compat",
          model: corrModel,
        });
      }
    }
  }

  const rules = report.pricing?.models ?? [];

  for (const cand of configuredCandidates) {
    if (!normalizeModelTail(cand.model)) continue;
    const key = modelProviderKey(cand.provider, cand.model);
    if (map.has(key)) continue;
    const unpricedInfo = unpricedMap.get(key);
    // Do not treat global catalog.synced as proof that an uncalled custom/private
    // model has a price; only custom pricing rules can verify uncalled models offline.
    const status: ConfiguredModelPriceStatus = unpricedInfo
      ? "unpriced"
      : matchesCustomPricingRule(rules, cand.provider, cand.model)
        ? "matched"
        : "unverified";
    map.set(key, {
      provider: cand.provider,
      model: cand.model,
      status,
      matched: status === "matched",
      suggestedRule: unpricedInfo?.suggested_rule,
    });
  }

  return Array.from(map.values());
}

/**
 * Normalizes an ops usage API payload so partial/empty responses (e.g., Phase 0
 * shell smoke mocks) render safely without runtime errors.
 */
export function normalizeOpsUsageReport(
  raw?: Partial<OpsUsageReport> | null,
): OpsUsageReport {
  const kpi = raw?.kpi;
  const cloud = raw?.cloud_kpi;
  const local = raw?.local_kpi;
  const budget = raw?.budget;
  const pricing = raw?.pricing;
  const catalog = pricing?.catalog;
  return {
    range: raw?.range ?? "7d",
    timezone: raw?.timezone ?? "UTC",
    from: raw?.from,
    to: raw?.to,
    currency: raw?.currency ?? "CNY",
    usd_to_cny: Number(raw?.usd_to_cny) > 0 ? Number(raw?.usd_to_cny) : 7.2,
    kpi: {
      today_cost_usd: kpi?.today_cost_usd ?? 0,
      week_cost_usd: kpi?.week_cost_usd ?? 0,
      month_cost_usd: kpi?.month_cost_usd ?? 0,
      range_cost_usd: kpi?.range_cost_usd ?? 0,
      total_calls: kpi?.total_calls ?? 0,
      ok_calls: kpi?.ok_calls ?? 0,
      error_calls: kpi?.error_calls ?? 0,
      success_rate: kpi?.success_rate ?? 0,
      audio_duration_ms: kpi?.audio_duration_ms ?? 0,
      cloud_asr_duration_ms: kpi?.cloud_asr_duration_ms ?? 0,
      total_tokens: kpi?.total_tokens ?? 0,
      input_tokens: kpi?.input_tokens ?? 0,
      audio_input_tokens: kpi?.audio_input_tokens ?? 0,
      output_tokens: kpi?.output_tokens ?? 0,
      reasoning_tokens: kpi?.reasoning_tokens ?? 0,
      cached_tokens: kpi?.cached_tokens ?? 0,
      avg_latency_ms: kpi?.avg_latency_ms ?? 0,
    },
    cloud_kpi: {
      today_cost_usd: cloud?.today_cost_usd ?? 0,
      week_cost_usd: cloud?.week_cost_usd ?? 0,
      month_cost_usd: cloud?.month_cost_usd ?? 0,
      range_cost_usd: cloud?.range_cost_usd ?? 0,
      calls: cloud?.calls ?? 0,
      ok_calls: cloud?.ok_calls ?? 0,
      error_calls: cloud?.error_calls ?? 0,
      success_rate: cloud?.success_rate ?? 0,
      avg_latency_ms: cloud?.avg_latency_ms ?? 0,
      total_tokens: cloud?.total_tokens ?? 0,
      input_tokens: cloud?.input_tokens ?? 0,
      audio_input_tokens: cloud?.audio_input_tokens ?? 0,
      output_tokens: cloud?.output_tokens ?? 0,
      reasoning_tokens: cloud?.reasoning_tokens ?? 0,
      cached_tokens: cloud?.cached_tokens ?? 0,
      cloud_asr_duration_ms: cloud?.cloud_asr_duration_ms ?? 0,
      audio_refine_duration_ms: cloud?.audio_refine_duration_ms ?? 0,
      unpriced_calls: cloud?.unpriced_calls ?? 0,
      unpriced_tokens: cloud?.unpriced_tokens ?? 0,
    },
    local_kpi: {
      calls: local?.calls ?? 0,
      ok_calls: local?.ok_calls ?? 0,
      error_calls: local?.error_calls ?? 0,
      success_rate: local?.success_rate ?? 0,
      avg_latency_ms: local?.avg_latency_ms ?? 0,
      audio_duration_ms: local?.audio_duration_ms ?? 0,
    },
    by_stage: Array.isArray(raw?.by_stage) ? raw.by_stage : [],
    by_model: Array.isArray(raw?.by_model) ? raw.by_model : [],
    unpriced_models: Array.isArray(raw?.unpriced_models) ? raw.unpriced_models : [],
    recalculable_zero_cost: {
      count: raw?.recalculable_zero_cost?.count ?? 0,
      estimated_usd: raw?.recalculable_zero_cost?.estimated_usd ?? 0,
    },
    daily: Array.isArray(raw?.daily) ? raw.daily : [],
    recent_cloud_calls: Array.isArray(raw?.recent_cloud_calls) ? raw.recent_cloud_calls : [],
    recent_failures: Array.isArray(raw?.recent_failures) ? raw.recent_failures : [],
    slowest_calls: Array.isArray(raw?.slowest_calls) ? raw.slowest_calls : [],
    cloud_slowest_calls: Array.isArray(raw?.cloud_slowest_calls) ? raw.cloud_slowest_calls : [],
    budget: {
      daily_cost_limit_usd: budget?.daily_cost_limit_usd ?? 0,
      daily_cloud_asr_minutes: budget?.daily_cloud_asr_minutes ?? 0,
      today_paid_cost_usd: budget?.today_paid_cost_usd ?? 0,
      today_cloud_asr_ms: budget?.today_cloud_asr_ms ?? 0,
      today_cloud_asr_minutes: budget?.today_cloud_asr_minutes ?? 0,
      cost_ratio: budget?.cost_ratio ?? 0,
      asr_ratio: budget?.asr_ratio ?? 0,
      tripped: Boolean(budget?.tripped),
      trip_reason: budget?.trip_reason,
      message: budget?.message,
      override_active: Boolean(budget?.override_active),
      override_date: budget?.override_date,
      local_date: budget?.local_date ?? "",
      resumes_at: budget?.resumes_at ?? "",
      updated_at: budget?.updated_at,
      woken_jobs: budget?.woken_jobs,
    },
    pricing: {
      usd_to_cny: Number(pricing?.usd_to_cny) > 0 ? Number(pricing?.usd_to_cny) : 7.2,
      display_currency: pricing?.display_currency ?? "CNY",
      models: Array.isArray(pricing?.models) ? pricing.models : [],
      updated_at: pricing?.updated_at,
      recalculated_count: pricing?.recalculated_count,
      catalog: {
        source_url: catalog?.source_url ?? "",
        synced: Boolean(catalog?.synced),
        synced_at: catalog?.synced_at,
        last_checked_at: catalog?.last_checked_at,
        model_count: catalog?.model_count ?? 0,
        last_error: catalog?.last_error,
      },
    },
  };
}
