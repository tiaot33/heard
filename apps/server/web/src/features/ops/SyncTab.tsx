import { Key, Radio, RefreshCw } from "lucide-react";
import { useState } from "react";
import { Dialog } from "@/components/ui";
import { notify } from "@/lib/toast";
import {
  clearPullSyncTombstones,
  fetchPullSyncItems,
  importPlaudToken,
  triggerPullSync,
  type PullSyncItem,
  type PullSyncSourceStatus,
} from "./ops-api";
import { formatDateTimeShort } from "./ops-format";
import type { ConfirmRequest } from "./QueueTab";

export interface SyncTabProps {
  sources: PullSyncSourceStatus[];
  loading: boolean;
  onRefresh: () => Promise<void>;
  onAskConfirm: (req: ConfirmRequest) => void;
}

function formatPullItemStatus(status?: string): { label: string; tone: "ok" | "warn" | "danger" | "muted" } {
  switch (status) {
    case "ingested":
    case "done":
      return { label: "已入库", tone: "ok" };
    case "deleted":
      return { label: "已删墓碑", tone: "muted" };
    case "failed":
      return { label: "隔离失败", tone: "danger" };
    default:
      return { label: status || "已记录", tone: "muted" };
  }
}

export function SyncTab({ sources, loading, onRefresh, onAskConfirm }: SyncTabProps) {
  const [busyKey, setBusyKey] = useState("");
  const [expandedItems, setExpandedItems] = useState<Record<string, boolean>>({});
  const [itemsBySource, setItemsBySource] = useState<Record<string, PullSyncItem[]>>({});
  const [tokenModalOpen, setTokenModalOpen] = useState(false);
  const [tokenInput, setTokenInput] = useState("");
  const [tokenError, setTokenError] = useState("");

  async function runAction(key: string, fn: () => Promise<void>) {
    if (busyKey) return;
    setBusyKey(key);
    try {
      await fn();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "操作失败，请稍后重试");
    } finally {
      setBusyKey("");
    }
  }

  const plaud = sources.find((s) => s.source === "plaud") ?? {
    source: "plaud",
    enabled: false,
    cursor: "",
    running: false,
    consecutive_failures: 0,
  };
  const anker = sources.find((s) => s.source === "anker_lark") ?? {
    source: "anker_lark",
    enabled: false,
    cursor: "",
    running: false,
    consecutive_failures: 0,
  };

  function handleTriggerSync(source: string, label: string) {
    void runAction(`sync-${source}`, async () => {
      const stats = await triggerPullSync(source);
      notify.success(
        `${label} 同步完成：拉取 ${stats.fetched ?? 0} 条，新入库 ${stats.ingested ?? 0} 条`,
      );
      await onRefresh();
    });
  }

  function handleToggleItems(source: string) {
    const nextOpen = !expandedItems[source];
    setExpandedItems((prev) => ({ ...prev, [source]: nextOpen }));
    if (nextOpen) {
      void runAction(`items-${source}`, async () => {
        const res = await fetchPullSyncItems(source, 20);
        setItemsBySource((prev) => ({ ...prev, [source]: res.items ?? [] }));
      });
    }
  }

  function handleAskClearTombstones(
    source: string,
    label: string,
    kind: "deleted" | "failed",
    count: number,
  ) {
    const kindText = kind === "deleted" ? "已删墓碑" : "失败隔离记录";
    onAskConfirm({
      title: `清除 ${label} 的 ${count} 条${kindText}？`,
      description: `清除后将重置该来源的增量游标，下次同步时重新扫描这些远端条目。`,
      confirmLabel: "确认清除",
      tone: "danger",
      onConfirm: async () => {
        const res = await clearPullSyncTombstones(source, kind, true);
        notify.success(`已清除 ${res.cleared} 条${kindText}`);
        await onRefresh();
        if (expandedItems[source]) {
          const refreshed = await fetchPullSyncItems(source, 20);
          setItemsBySource((prev) => ({ ...prev, [source]: refreshed.items ?? [] }));
        }
      },
    });
  }

  async function handleSubmitPlaudToken() {
    const payload = tokenInput.trim();
    if (!payload) {
      setTokenError("请粘贴 Plaud OAuth Token JSON 或访问令牌内容");
      return;
    }
    // Scrub sensitive token from React state/DOM immediately before awaiting network I/O
    // so pending requests and error responses never leave plaintext credentials in the DOM.
    setTokenInput("");
    setBusyKey("plaud-token");
    setTokenError("");
    try {
      await importPlaudToken(payload);
      setTokenModalOpen(false);
      notify.success("Plaud OAuth Token 已安全写入（明文已清空）");
      await onRefresh();
    } catch (err) {
      setTokenError(err instanceof Error ? err.message : "Token 校验或导入失败");
    } finally {
      setBusyKey("");
    }
  }

  function renderItemsList(source: string) {
    if (!expandedItems[source]) return null;
    const list = itemsBySource[source];
    if (busyKey === `items-${source}` && !list) {
      return (
        <div className="ops-sync-items text-xs text-[#8a8f98]">正在拉取最近同步条目…</div>
      );
    }
    if (!list || list.length === 0) {
      return (
        <div className="ops-sync-items text-xs text-[#8a8f98]">暂无最近拉取记录。</div>
      );
    }
    return (
      <div className="ops-sync-items">
        <div className="mb-1.5 text-[11.5px] font-medium text-[#8a8f98]">
          最近拉取条目（{list.length}）
        </div>
        {list.map((it) => {
          const st = formatPullItemStatus(it.status);
          return (
            <div key={`${it.source_name}-${it.external_id}`} className="ops-sync-item-row">
              <div className="min-w-0 flex-1">
                <div className="font-mono-code truncate text-xs text-[#18181b]">
                  {it.external_id}
                </div>
                {it.last_error ? (
                  <div className="ops-err-inline">{it.last_error}</div>
                ) : null}
              </div>
              <div className="flex shrink-0 items-center gap-2.5">
                <span className="tabular-nums ops-cell-subtle text-xs">
                  {formatDateTimeShort(it.updated_at || it.created_at)}
                </span>
                <span className={`ops-status-inline is-sm is-${st.tone}`}>
                  <span
                    className={`ops-dot ${
                      st.tone === "ok"
                        ? "ops-dot-ok"
                        : st.tone === "danger"
                          ? "ops-dot-danger"
                          : "ops-dot-muted"
                    }`}
                  />
                  <span>{st.label}</span>
                </span>
              </div>
            </div>
          );
        })}
      </div>
    );
  }

  if (loading && sources.length === 0) {
    return <div className="ops-surface ops-empty-box">正在加载硬件同步状态…</div>;
  }

  const plaudTokenValid = Boolean(plaud.token?.configured && plaud.token?.valid && !plaud.token?.expired);
  const plaudDeleted = plaud.deleted_count ?? 0;
  const plaudFailed = plaud.failed_count ?? 0;
  const ankerDeleted = anker.deleted_count ?? 0;
  const ankerFailed = anker.failed_count ?? 0;

  return (
    <>
      <div className="ops-grid-2">
        {/* Plaud Card */}
        <section className="ops-surface ops-surface-pad" aria-label="Plaud 录音豆同步">
          <div className="ops-card-head">
            <div className="min-w-0">
              <h2 className="ops-section-title">
                <Radio size={15} aria-hidden="true" />
                <span>Plaud 录音豆</span>
              </h2>
              <p className="ops-section-desc">纯 Go 云端 V2 增量拉取适配器</p>
            </div>
            <button
              type="button"
              className="ops-btn ops-btn-secondary ops-btn-sm"
              disabled={!plaud.enabled || plaud.running || busyKey === "sync-plaud"}
              onClick={() => handleTriggerSync("plaud", "Plaud 录音豆")}
            >
              <RefreshCw
                size={11}
                className={busyKey === "sync-plaud" ? "ops-spin" : undefined}
                aria-hidden="true"
              />
              <span>{plaud.running ? "同步中…" : "立即同步"}</span>
            </button>
          </div>

          <div className="ops-meta-strip">
            <span className={`ops-status-inline is-sm ${plaud.enabled ? "is-ok" : "is-muted"}`}>
              <span className={`ops-dot ${plaud.enabled ? "ops-dot-ok" : "ops-dot-ring"}`} />
              <span>{plaud.enabled ? "已启用" : "未启用"}</span>
            </span>
            <span className="ops-sep-dot">·</span>
            <span
              className={`ops-status-inline is-sm ${
                plaudTokenValid
                  ? "is-ok"
                  : plaud.token?.configured
                    ? "is-danger"
                    : "is-muted"
              }`}
            >
              <span
                className={`ops-dot ${
                  plaudTokenValid
                    ? "ops-dot-ok"
                    : plaud.token?.configured
                      ? "ops-dot-danger"
                      : "ops-dot-ring"
                }`}
              />
              <span>
                {plaudTokenValid
                  ? "OAuth Token 有效"
                  : plaud.token?.expired
                    ? "Token 已过期"
                    : plaud.token?.configured
                      ? "Token 校验失败"
                      : "Token 未配置"}
              </span>
            </span>
          </div>

          {plaud.last_error ? <div className="ops-err-inline mt-2">{plaud.last_error}</div> : null}

          <div className="ops-kv-grid tabular-nums">
            <div className="ops-kv-k">轮询间隔</div>
            <div className="ops-kv-v">{plaud.poll_interval || "未配置"}</div>
            <div className="ops-kv-k">上次同步</div>
            <div className="ops-kv-v">{formatDateTimeShort(plaud.last_sync_at)}</div>
            <div className="ops-kv-k">Token 到期</div>
            <div className="ops-kv-v">
              {plaud.token?.expires_at ? formatDateTimeShort(plaud.token.expires_at) : "—"}
            </div>
            <div className="ops-kv-k">增量游标</div>
            <div className="ops-kv-v font-mono-code text-[11.5px] text-[#52525b]">
              {plaud.cursor || "—"}
            </div>
            <div className="ops-kv-k">墓碑与隔离</div>
            <div className="ops-kv-v">
              {plaudDeleted > 0 || plaudFailed > 0
                ? `已删墓碑 ${plaudDeleted} 条 · 隔离坏文件 ${plaudFailed} 条`
                : "无抑制墓碑 · 无隔离坏文件"}
            </div>
          </div>

          <div className="ops-card-foot">
            <button
              type="button"
              className="ops-btn ops-btn-secondary ops-btn-sm"
              onClick={() => {
                setTokenInput("");
                setTokenError("");
                setTokenModalOpen(true);
              }}
            >
              <Key size={11} aria-hidden="true" />
              <span>配置 Token</span>
            </button>
            <button
              type="button"
              className="ops-btn ops-btn-ghost ops-btn-sm"
              onClick={() => handleToggleItems("plaud")}
            >
              {expandedItems.plaud ? "收起条目" : "查看条目"}
            </button>
            {plaudDeleted > 0 ? (
              <button
                type="button"
                className="ops-btn ops-btn-ghost ops-btn-sm"
                onClick={() =>
                  handleAskClearTombstones("plaud", "Plaud 录音豆", "deleted", plaudDeleted)
                }
              >
                清除墓碑 ({plaudDeleted})
              </button>
            ) : null}
            {plaudFailed > 0 ? (
              <button
                type="button"
                className="ops-btn ops-btn-danger-ghost ops-btn-sm"
                onClick={() =>
                  handleAskClearTombstones("plaud", "Plaud 录音豆", "failed", plaudFailed)
                }
              >
                清除隔离 ({plaudFailed})
              </button>
            ) : null}
          </div>

          {renderItemsList("plaud")}
        </section>

        {/* Anker Work Card */}
        <section className="ops-surface ops-surface-pad" aria-label="Anker Work 录音豆同步">
          <div className="ops-card-head">
            <div className="min-w-0">
              <h2 className="ops-section-title">
                <Radio size={15} aria-hidden="true" />
                <span>Anker Work 录音豆</span>
              </h2>
              <p className="ops-section-desc">经 lark-cli 自动拉取飞书妙记原始音频</p>
            </div>
            <button
              type="button"
              className="ops-btn ops-btn-secondary ops-btn-sm"
              disabled={!anker.enabled || anker.running || busyKey === "sync-anker_lark"}
              onClick={() => handleTriggerSync("anker_lark", "Anker Work 录音豆")}
            >
              <RefreshCw
                size={11}
                className={busyKey === "sync-anker_lark" ? "ops-spin" : undefined}
                aria-hidden="true"
              />
              <span>{anker.running ? "同步中…" : "立即同步"}</span>
            </button>
          </div>

          <div className="ops-meta-strip">
            <span className={`ops-status-inline is-sm ${anker.enabled ? "is-ok" : "is-muted"}`}>
              <span className={`ops-dot ${anker.enabled ? "ops-dot-ok" : "ops-dot-ring"}`} />
              <span>{anker.enabled ? "已启用" : "未启用"}</span>
            </span>
            <span className="ops-sep-dot">·</span>
            <span
              className={`ops-status-inline is-sm ${
                anker.binary?.available ? "is-ok" : "is-muted"
              }`}
            >
              <span
                className={`ops-dot ${
                  anker.binary?.available ? "ops-dot-ok" : "ops-dot-ring"
                }`}
              />
              <span>{anker.binary?.available ? "lark-cli 可用" : "lark-cli 未检测到"}</span>
            </span>
          </div>

          {anker.last_error ? <div className="ops-err-inline mt-2">{anker.last_error}</div> : null}

          <div className="ops-kv-grid tabular-nums">
            <div className="ops-kv-k">轮询间隔</div>
            <div className="ops-kv-v">{anker.poll_interval || "未配置"}</div>
            <div className="ops-kv-k">上次同步</div>
            <div className="ops-kv-v">{formatDateTimeShort(anker.last_sync_at)}</div>
            <div className="ops-kv-k">运行路径</div>
            <div className="ops-kv-v font-mono-code text-[11.5px] text-[#52525b]">
              {anker.binary?.resolved_path || anker.binary?.configured_bin || "—"}
            </div>
            <div className="ops-kv-k">增量游标</div>
            <div className="ops-kv-v font-mono-code text-[11.5px] text-[#52525b]">
              {anker.cursor || "—"}
            </div>
            <div className="ops-kv-k">墓碑与隔离</div>
            <div className="ops-kv-v">
              {ankerDeleted > 0 || ankerFailed > 0
                ? `已删墓碑 ${ankerDeleted} 条 · 隔离坏文件 ${ankerFailed} 条`
                : "无抑制墓碑 · 无隔离坏文件"}
            </div>
          </div>

          <div className="ops-card-foot">
            <button
              type="button"
              className="ops-btn ops-btn-ghost ops-btn-sm"
              onClick={() => handleToggleItems("anker_lark")}
            >
              {expandedItems.anker_lark ? "收起条目" : "查看条目"}
            </button>
            {ankerDeleted > 0 ? (
              <button
                type="button"
                className="ops-btn ops-btn-ghost ops-btn-sm"
                onClick={() =>
                  handleAskClearTombstones("anker_lark", "Anker Work 录音豆", "deleted", ankerDeleted)
                }
              >
                清除墓碑 ({ankerDeleted})
              </button>
            ) : null}
            {ankerFailed > 0 ? (
              <button
                type="button"
                className="ops-btn ops-btn-danger-ghost ops-btn-sm"
                onClick={() =>
                  handleAskClearTombstones("anker_lark", "Anker Work 录音豆", "failed", ankerFailed)
                }
              >
                清除隔离 ({ankerFailed})
              </button>
            ) : null}
          </div>

          {renderItemsList("anker_lark")}
        </section>
      </div>

      {/* Plaud OAuth Token Import Modal — cleared immediately after submit, zero plaintext echo */}
      {tokenModalOpen ? (
        <Dialog
          open={tokenModalOpen}
          onOpenChange={(open) => {
            setTokenModalOpen(open);
            if (!open) {
              setTokenInput("");
              setTokenError("");
            }
          }}
          title="配置 Plaud OAuth Token"
          description="粘贴 Plaud 授权 Token JSON 后提交。提交后输入框立即清空，服务端以 0600 权限加密保存且永不回显明文。"
          footer={
            <>
              <button
                type="button"
                className="ops-btn ops-btn-secondary"
                onClick={() => {
                  setTokenInput("");
                  setTokenModalOpen(false);
                }}
              >
                取消
              </button>
              <button
                type="button"
                className="ops-btn ops-btn-primary"
                disabled={busyKey === "plaud-token"}
                onClick={() => void handleSubmitPlaudToken()}
              >
                {busyKey === "plaud-token" ? "导入中…" : "导入并清空"}
              </button>
            </>
          }
        >
          <div className="ops-form-stack">
            <div>
              <label className="ops-field-label" htmlFor="ops-plaud-token-input">
                Plaud OAuth Token JSON
              </label>
              <textarea
                id="ops-plaud-token-input"
                rows={4}
                autoComplete="off"
                spellCheck={false}
                className="ops-textarea font-mono-code text-xs"
                value={tokenInput}
                onChange={(e) => {
                  setTokenInput(e.target.value);
                  setTokenError("");
                }}
                placeholder='{"access_token": "...", "refresh_token": "...", "expires_at": "..."}'
              />
            </div>
            {tokenError ? <div className="ops-err-inline">{tokenError}</div> : null}
            <div className="ops-sub-note">
              不会在界面或本地存储中回显明文 Token；页面仅展示到期时间与有效状态。
            </div>
          </div>
        </Dialog>
      ) : null}
    </>
  );
}
