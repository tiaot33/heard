import type { HotwordItem } from "@/lib/types";
import type { HotwordSuggestionItem } from "./hotwordsApi";

export type HotwordSortMode = "recent" | "alpha";

/**
 * Splits bulk hotword input by commas (EN/CN), semicolons, or newlines while
 * preserving internal spaces inside multi-word terms like "Silero VAD" or "Process Tap".
 */
export function parseHotwordInputTerms(raw: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const part of String(raw || "").split(/[\r\n,，;；]+/)) {
    const term = part.trim();
    if (!term) continue;
    const key = term.toLowerCase();
    if (seen.has(key)) continue;
    seen.add(key);
    out.push(term);
  }
  return out;
}

function parseTimestamp(iso?: string): number {
  if (!iso) return 0;
  const t = Date.parse(iso);
  return Number.isNaN(t) ? 0 : t;
}

export function filterAndSortHotwords(
  items: HotwordItem[],
  search: string,
  sortMode: HotwordSortMode,
): HotwordItem[] {
  const q = search.trim().toLowerCase();
  const filtered = q
    ? items.filter((item) => item.term.toLowerCase().includes(q))
    : items.slice();

  if (sortMode === "alpha") {
    filtered.sort((a, b) => a.term.localeCompare(b.term, "zh-CN"));
  } else {
    filtered.sort((a, b) => {
      const diff = parseTimestamp(b.created_at) - parseTimestamp(a.created_at);
      if (diff !== 0) return diff;
      return a.term.localeCompare(b.term, "zh-CN");
    });
  }
  return filtered;
}

export function getSuggestionVariants(sug: HotwordSuggestionItem): string[] {
  if (Array.isArray(sug.source_variants) && sug.source_variants.length > 0) {
    return sug.source_variants;
  }
  if (Array.isArray(sug.from_terms) && sug.from_terms.length > 0) {
    return sug.from_terms;
  }
  return [];
}

export function getSuggestionStats(sug: HotwordSuggestionItem): {
  sessions: number;
  occurrences: number;
} {
  const sessions = Number(sug.session_count ?? sug.occurrence_count ?? 0);
  const occurrences = Number(sug.occurrences ?? sug.occurrence_count ?? sessions);
  return { sessions, occurrences };
}

export function formatHotwordCreatedAt(iso?: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  const y = d.getFullYear();
  const m = String(d.getMonth() + 1).padStart(2, "0");
  const day = String(d.getDate()).padStart(2, "0");
  const hh = String(d.getHours()).padStart(2, "0");
  const mm = String(d.getMinutes()).padStart(2, "0");
  return `${y}-${m}-${day} ${hh}:${mm}`;
}
