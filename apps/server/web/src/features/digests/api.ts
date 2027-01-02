import { ApiClientError, apiRequest } from "@/lib/api";
import type { DigestResponse } from "@/lib/types";
import type { DigestPeriod } from "./format";

export async function fetchDigestByPeriodDate(
  period: DigestPeriod,
  date?: string,
  signal?: AbortSignal,
): Promise<DigestResponse> {
  const qs = new URLSearchParams({ period });
  if (date) qs.set("date", date);
  return apiRequest<DigestResponse>(`/api/v1/digests?${qs.toString()}`, { signal });
}

export async function requestGenerateDigest(
  input: {
    period: DigestPeriod;
    date: string;
    force?: boolean;
  },
  signal?: AbortSignal,
): Promise<DigestResponse> {
  return apiRequest<DigestResponse>("/api/v1/digests/generate", {
    method: "POST",
    body: {
      period: input.period,
      date: input.date,
      force: Boolean(input.force),
    },
    signal,
  });
}

export type DigestBlockKind = "llm_unconfigured" | "budget_exceeded" | null;

export function classifyDigestError(err: unknown): DigestBlockKind {
  if (!(err instanceof ApiClientError)) return null;
  const raw = `${err.rawMessage} ${err.message}`.toLowerCase();
  if (err.status === 429 || raw.includes("budget_exceeded") || raw.includes("预算") || raw.includes("熔断")) {
    return "budget_exceeded";
  }
  if (
    err.status === 503 ||
    raw.includes("llm_unconfigured") ||
    raw.includes("未配置大语言模型") ||
    raw.includes("llm")
  ) {
    return "llm_unconfigured";
  }
  return null;
}
