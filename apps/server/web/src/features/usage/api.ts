import { apiRequest } from "@/lib/api";
import type { UsageBudgetStatus } from "@/lib/types";
import {
  normalizeOpsUsageReport,
  type OpsUsageReport,
  type PipelineModelConfigSnapshot,
  type RecalculateUsageResult,
  type SyncUsagePricingResult,
  type UpdateUsageBudgetRequest,
  type UpdateUsagePricingRequest,
  type UsagePricingView,
  type UsageRange,
} from "./types";

export async function getOpsUsage(
  range: UsageRange,
  signal?: AbortSignal,
): Promise<OpsUsageReport> {
  const qs = new URLSearchParams({ range });
  const raw = await apiRequest<Partial<OpsUsageReport>>(`/api/v1/ops/usage?${qs.toString()}`, {
    signal,
  });
  return normalizeOpsUsageReport(raw);
}

export async function getPipelineModelSnapshot(
  signal?: AbortSignal,
): Promise<PipelineModelConfigSnapshot | null> {
  try {
    return await apiRequest<PipelineModelConfigSnapshot>("/api/v1/settings/pipeline", {
      signal,
    });
  } catch {
    // Best-effort read for configured model checklist; usage page remains functional without it.
    return null;
  }
}

export async function updateUsagePricing(
  payload: UpdateUsagePricingRequest,
): Promise<UsagePricingView> {
  return apiRequest<UsagePricingView>("/api/v1/ops/usage/pricing", {
    method: "PUT",
    body: payload,
  });
}

export async function syncUsagePricing(
  recalculateUnpriced = true,
): Promise<SyncUsagePricingResult> {
  return apiRequest<SyncUsagePricingResult>("/api/v1/ops/usage/pricing/sync", {
    method: "POST",
    body: { recalculate_unpriced: recalculateUnpriced },
  });
}

export async function recalculateUsageCosts(
  scope: "unpriced" | "all",
): Promise<RecalculateUsageResult> {
  return apiRequest<RecalculateUsageResult>("/api/v1/ops/usage/recalculate", {
    method: "POST",
    body: { scope },
  });
}

export async function updateUsageBudget(
  payload: UpdateUsageBudgetRequest,
): Promise<UsageBudgetStatus> {
  return apiRequest<UsageBudgetStatus>("/api/v1/ops/usage/budget", {
    method: "PUT",
    body: payload,
  });
}

export async function resumeUsageBudgetToday(): Promise<UsageBudgetStatus> {
  return apiRequest<UsageBudgetStatus>("/api/v1/ops/usage/budget/resume", {
    method: "POST",
    body: {},
  });
}
