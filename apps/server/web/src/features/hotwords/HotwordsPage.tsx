import { ArrowRight, Plus, Search, X } from "lucide-react";
import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ClipboardEvent,
  type FormEvent,
} from "react";
import { Badge, Button } from "@/components/ui";
import { notify } from "@/lib/toast";
import type { HotwordItem } from "@/lib/types";
import {
  filterAndSortHotwords,
  formatHotwordCreatedAt,
  getSuggestionStats,
  getSuggestionVariants,
  parseHotwordInputTerms,
  type HotwordSortMode,
} from "./hotwordModel";
import {
  acceptHotwordSuggestion,
  addHotwords,
  deleteHotwords,
  fetchHotwords,
  fetchHotwordSuggestions,
  ignoreHotwordSuggestion,
  type HotwordSuggestionItem,
} from "./hotwordsApi";
import "./hotwords.css";

/**
 * Issue #132 — Hotwords Management (Option A: Centered Two-Tier Editorial Layout
 * with Pending Suggestions Mapping + Search/Sort Vocabulary + Undo Delete Toast).
 */
export function HotwordsPage() {
  const [hotwords, setHotwords] = useState<HotwordItem[]>([]);
  const [suggestions, setSuggestions] = useState<HotwordSuggestionItem[]>([]);
  const [loading, setLoading] = useState(true);

  const [addInput, setAddInput] = useState("");
  const [adding, setAdding] = useState(false);
  const [searchQuery, setSearchQuery] = useState("");
  const [sortMode, setSortMode] = useState<HotwordSortMode>("recent");

  const [busyTerms, setBusyTerms] = useState<Set<string>>(() => new Set());
  const [busySuggestions, setBusySuggestions] = useState<Set<string>>(() => new Set());

  // Serialize all hotword mutations (add / delete / undo / accept) so rapid consecutive clicks
  // never overwrite newer server state with an earlier response snapshot.
  const writeQueueRef = useRef<Promise<void>>(Promise.resolve());
  const enqueueHotwordWrite = useCallback((task: () => Promise<void>): Promise<void> => {
    const next = writeQueueRef.current.then(task, task);
    writeQueueRef.current = next.catch(() => {});
    return next;
  }, []);

  const loadData = useCallback(async () => {
    try {
      const [hwList, sugList] = await Promise.all([
        fetchHotwords(),
        fetchHotwordSuggestions().catch(() => [] as HotwordSuggestionItem[]),
      ]);
      setHotwords(hwList);
      setSuggestions(sugList);
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "加载热词表失败");
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void loadData();
  }, [loadData]);

  const visibleHotwords = useMemo(
    () => filterAndSortHotwords(hotwords, searchQuery, sortMode),
    [hotwords, searchQuery, sortMode],
  );

  const handleAddPaste = useCallback(
    (e: ClipboardEvent<HTMLInputElement>) => {
      const raw = e.clipboardData?.getData("text") ?? "";
      if (!/[\r\n]/.test(raw)) return;
      e.preventDefault();
      const normalized = raw
        .split(/[\r\n]+/)
        .map((line) => line.trim())
        .filter(Boolean)
        .join(", ");
      const input = e.currentTarget;
      const start = input.selectionStart ?? addInput.length;
      const end = input.selectionEnd ?? addInput.length;
      const prefix = addInput.slice(0, start);
      const suffix = addInput.slice(end);
      const sepBefore = prefix && !/[,，;；\s]$/.test(prefix) ? ", " : "";
      const sepAfter = suffix && !/^[,，;；\s]/.test(suffix) ? ", " : "";
      setAddInput(`${prefix}${sepBefore}${normalized}${sepAfter}${suffix}`);
    },
    [addInput],
  );

  const handleAddSubmit = useCallback(
    async (e: FormEvent) => {
      e.preventDefault();
      const terms = parseHotwordInputTerms(addInput);
      if (terms.length === 0 || adding) return;

      setAdding(true);
      await enqueueHotwordWrite(async () => {
        try {
          const res = await addHotwords(terms);
          if (Array.isArray(res.hotwords)) {
            setHotwords(res.hotwords);
          } else {
            await loadData();
          }
          setAddInput("");
          notify.success(
            terms.length === 1
              ? `已添加热词「${terms[0]}」`
              : `已添加 ${terms.length} 条热词`,
          );
        } catch (err) {
          notify.error(err instanceof Error ? err.message : "添加热词失败");
        } finally {
          setAdding(false);
        }
      });
    },
    [addInput, adding, enqueueHotwordWrite, loadData],
  );

  const handleDeleteHotword = useCallback(
    async (term: string) => {
      if (busyTerms.has(term)) return;
      setBusyTerms((prev) => new Set(prev).add(term));

      await enqueueHotwordWrite(async () => {
        try {
          const res = await deleteHotwords([term]);
          if (Array.isArray(res.hotwords)) {
            setHotwords(res.hotwords);
          } else {
            setHotwords((prev) => prev.filter((item) => item.term !== term));
          }

          notify.show({
            title: `已删除热词「${term}」`,
            duration: 8000,
            undoLabel: "撤销",
            onUndo: async () => {
              await enqueueHotwordWrite(async () => {
                try {
                  const restored = await addHotwords([term]);
                  if (Array.isArray(restored.hotwords)) {
                    setHotwords(restored.hotwords);
                  } else {
                    await loadData();
                  }
                  notify.success(`已恢复热词「${term}」`);
                } catch (err) {
                  notify.error(err instanceof Error ? err.message : `恢复热词「${term}」失败`);
                }
              });
            },
          });
        } catch (err) {
          notify.error(err instanceof Error ? err.message : "删除热词失败");
        } finally {
          setBusyTerms((prev) => {
            const copy = new Set(prev);
            copy.delete(term);
            return copy;
          });
        }
      });
    },
    [busyTerms, enqueueHotwordWrite, loadData],
  );

  const handleAcceptSuggestion = useCallback(
    async (term: string) => {
      if (busySuggestions.has(term)) return;
      setBusySuggestions((prev) => new Set(prev).add(term));
      await enqueueHotwordWrite(async () => {
        try {
          const res = await acceptHotwordSuggestion(term);
          if (Array.isArray(res.hotwords)) {
            setHotwords(res.hotwords);
          } else {
            const refreshed = await fetchHotwords();
            setHotwords(refreshed);
          }
          setSuggestions((prev) => prev.filter((s) => s.term !== term));
          notify.success(`已采纳建议热词「${term}」`);
        } catch (err) {
          notify.error(err instanceof Error ? err.message : "采纳建议热词失败");
        } finally {
          setBusySuggestions((prev) => {
            const copy = new Set(prev);
            copy.delete(term);
            return copy;
          });
        }
      });
    },
    [busySuggestions, enqueueHotwordWrite],
  );

  const handleIgnoreSuggestion = useCallback(
    async (term: string) => {
      if (busySuggestions.has(term)) return;
      setBusySuggestions((prev) => new Set(prev).add(term));
      try {
        await ignoreHotwordSuggestion(term);
        setSuggestions((prev) => prev.filter((s) => s.term !== term));
        notify.info(`已忽略建议热词「${term}」`);
      } catch (err) {
        notify.error(err instanceof Error ? err.message : "忽略建议热词失败");
      } finally {
        setBusySuggestions((prev) => {
          const copy = new Set(prev);
          copy.delete(term);
          return copy;
        });
      }
    },
    [busySuggestions],
  );

  return (
    <div className="hw-page-root" data-testid="hotwords-page">
      <div className="hw-page-head">
        <h1 className="hw-page-title">热词表</h1>
        <p className="hw-page-sub">
          维护专有名词、人名与产品术语，并采纳系统从历史人工纠错中提炼的建议热词。
        </p>
      </div>

      {/* Section 1: Pending Hotword Suggestions */}
      {suggestions.length > 0 ? (
        <section className="hw-card" aria-label="待采纳建议热词">
          <div className="hw-card-head">
            <div className="hw-section-title-group">
              <h2 className="hw-section-title">待采纳建议热词</h2>
              <Badge tone="warn">{suggestions.length} 条待确认</Badge>
            </div>
            <span className="text-xs text-[var(--color-text-muted)]">
              基于近期多场逐字稿纠错自动聚合
            </span>
          </div>

          <div className="hw-sug-list">
            {suggestions.map((sug) => {
              const variants = getSuggestionVariants(sug);
              const stats = getSuggestionStats(sug);
              const isBusy = busySuggestions.has(sug.term);

              return (
                <div key={sug.term} className="hw-sug-row">
                  <div className="min-w-0 flex-1">
                    <div className="hw-sug-mapping">
                      {variants.length > 0 ? (
                        <>
                          <span className="hw-sug-variants">{variants.join(" / ")}</span>
                          <ArrowRight
                            size={14}
                            className="shrink-0 text-[var(--color-text-muted)]"
                            aria-hidden="true"
                          />
                        </>
                      ) : null}
                      <span className="hw-sug-target">{sug.term}</span>
                    </div>
                    <div className="hw-sug-meta tabular-nums">
                      跨 {stats.sessions} 场会话 · 累计纠正 {stats.occurrences} 次
                    </div>
                  </div>

                  <div className="hw-sug-actions">
                    <Button
                      variant="ghost"
                      size="sm"
                      disabled={isBusy}
                      onClick={() => void handleIgnoreSuggestion(sug.term)}
                    >
                      忽略
                    </Button>
                    <Button
                      variant="primary"
                      size="sm"
                      disabled={isBusy}
                      onClick={() => void handleAcceptSuggestion(sug.term)}
                    >
                      <Plus size={13} aria-hidden="true" />
                      <span>采纳</span>
                    </Button>
                  </div>
                </div>
              );
            })}
          </div>
        </section>
      ) : null}

      {/* Section 2: Configured Vocabulary */}
      <section className="hw-card" aria-label="已配置热词">
        <div className="hw-card-head">
          <div className="hw-section-title-group">
            <h2 className="hw-section-title">已配置热词</h2>
            <Badge tone="neutral">{hotwords.length} 条</Badge>
          </div>
          <span className="text-xs text-[var(--color-text-muted)]">
            删除后可通过右下角提示一键撤销
          </span>
        </div>

        <form onSubmit={(e) => void handleAddSubmit(e)} className="hw-add-bar">
          <div className="hw-input-box hw-input-box-add">
            <Plus size={15} className="shrink-0 text-[var(--color-text-muted)]" aria-hidden="true" />
            <input
              type="text"
              value={addInput}
              onChange={(e) => setAddInput(e.target.value)}
              onPaste={handleAddPaste}
              placeholder="输入专有名词，支持逗号或换行批量添加（如：CrispASR, CoreAudio）"
              aria-label="新增热词"
              className="hw-input-native"
            />
          </div>
          <Button
            variant="primary"
            size="md"
            type="submit"
            disabled={adding || !addInput.trim()}
          >
            添加热词
          </Button>
        </form>

        <div className="hw-controls">
          <div className="hw-input-box hw-input-box-search">
            <Search size={14} className="shrink-0 text-[var(--color-text-muted)]" aria-hidden="true" />
            <input
              type="text"
              value={searchQuery}
              onChange={(e) => setSearchQuery(e.target.value)}
              placeholder="搜索已配置热词…"
              aria-label="搜索已配置热词"
              className="hw-input-native"
            />
          </div>

          <div className="hw-sort-seg" role="tablist" aria-label="热词排序方式">
            <button
              type="button"
              role="tab"
              aria-selected={sortMode === "recent"}
              data-active={sortMode === "recent" ? "true" : "false"}
              onClick={() => setSortMode("recent")}
              className="hw-sort-btn"
            >
              按添加时间
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={sortMode === "alpha"}
              data-active={sortMode === "alpha" ? "true" : "false"}
              onClick={() => setSortMode("alpha")}
              className="hw-sort-btn"
            >
              按字母顺序
            </button>
          </div>
        </div>

        {loading ? (
          <div className="hw-empty-box">正在加载热词表…</div>
        ) : visibleHotwords.length === 0 ? (
          <div className="hw-empty-box">
            {searchQuery.trim()
              ? "未找到匹配的已配置热词。"
              : "暂无个人热词。添加人名、产品名或专有术语可显著提升转写与错字校对准确率。"}
          </div>
        ) : (
          <div className="hw-chip-grid" data-testid="hotwords-chip-grid">
            {visibleHotwords.map((item) => {
              const isBusy = busyTerms.has(item.term);
              const createdLabel = formatHotwordCreatedAt(item.created_at);
              return (
                <span
                  key={item.term}
                  title={createdLabel ? `添加于 ${createdLabel}` : item.term}
                  className="hw-chip"
                >
                  <span className="truncate">{item.term}</span>
                  <button
                    type="button"
                    disabled={isBusy}
                    aria-label={`删除热词 ${item.term}`}
                    onClick={() => void handleDeleteHotword(item.term)}
                    className="hw-chip-del"
                  >
                    <X size={12} aria-hidden="true" />
                  </button>
                </span>
              );
            })}
          </div>
        )}
      </section>
    </div>
  );
}
