import { apiRequest } from "@/lib/api";
import type { HotwordItem } from "@/lib/types";

export interface HotwordSuggestionItem {
  term: string;
  normalized_key?: string;
  from_terms?: string[];
  source_variants?: string[];
  session_count?: number;
  occurrences?: number;
  occurrence_count?: number;
  status?: string;
  last_seen_at?: string;
}

export interface MutateHotwordsResponse {
  added?: number;
  deleted?: number;
  total: number;
  hotwords: HotwordItem[];
}

export interface AcceptHotwordSuggestionResponse {
  term: string;
  added?: number;
  hotwords?: HotwordItem[];
}

export async function fetchHotwords(): Promise<HotwordItem[]> {
  const res = await apiRequest<{ hotwords?: HotwordItem[] }>("/api/v1/hotwords");
  return Array.isArray(res.hotwords) ? res.hotwords : [];
}

export async function addHotwords(terms: string[]): Promise<MutateHotwordsResponse> {
  return apiRequest<MutateHotwordsResponse>("/api/v1/hotwords", {
    method: "POST",
    body: { terms },
  });
}

export async function deleteHotwords(terms: string[]): Promise<MutateHotwordsResponse> {
  return apiRequest<MutateHotwordsResponse>("/api/v1/hotwords", {
    method: "DELETE",
    body: { terms },
  });
}

export async function fetchHotwordSuggestions(): Promise<HotwordSuggestionItem[]> {
  const res = await apiRequest<{ suggestions?: HotwordSuggestionItem[] }>(
    "/api/v1/hotwords/suggestions",
  );
  return Array.isArray(res.suggestions) ? res.suggestions : [];
}

export async function acceptHotwordSuggestion(
  term: string,
): Promise<AcceptHotwordSuggestionResponse> {
  return apiRequest<AcceptHotwordSuggestionResponse>(
    "/api/v1/hotwords/suggestions/accept",
    {
      method: "POST",
      body: { term },
    },
  );
}

export async function ignoreHotwordSuggestion(term: string): Promise<void> {
  await apiRequest<{ ignored?: boolean; term?: string }>(
    "/api/v1/hotwords/suggestions/ignore",
    {
      method: "POST",
      body: { term },
    },
  );
}
