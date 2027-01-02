import { Layers, Users } from "lucide-react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { notify } from "@/lib/toast";
import {
  triggerEmbeddingBackfill,
  triggerVoiceprintBackfill,
  type EmbeddingStatusOutput,
  type VoiceprintStatusOutput,
} from "./ops-api";
import type { ConfirmRequest } from "./QueueTab";

export interface EnginesTabProps {
  embedding: EmbeddingStatusOutput | null;
  voiceprint: VoiceprintStatusOutput | null;
  loading: boolean;
  onRefresh: () => Promise<void>;
  onAskConfirm: (req: ConfirmRequest) => void;
}

function formatVoiceprintMode(mode?: string): string {
  switch (mode) {
    case "sidecar":
      return "轻量 ONNX Sidecar";
    case "helper":
    case "subprocess":
      return "短命 ONNX 子进程";
    case "disabled":
    case "":
      return "未启用";
    default:
      return mode ?? "未启用";
  }
}

export function EnginesTab({
  embedding,
  voiceprint,
  loading,
  onRefresh,
  onAskConfirm,
}: EnginesTabProps) {
  const [busyKey, setBusyKey] = useState("");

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

  const pendingEmb = embedding
    ? embedding.pending_backfill_sessions ??
      (embedding.missing_vector_sessions ?? 0) + (embedding.stale_model_sessions ?? 0)
    : 0;

  function handleEmbBackfill() {
    void runAction("emb-backfill", async () => {
      const res = await triggerEmbeddingBackfill(false);
      notify.success(`已为 ${res.enqueued_count} 场会话入队补齐语义向量`);
      await onRefresh();
    });
  }

  function handleAskEmbRebuild() {
    onAskConfirm({
      title: "全量重建语义向量索引？",
      description:
        "将使用当前配置的向量模型重新计算所有已完成会话的语义切块向量，可能产生一定云端 Embedding 调用费用。",
      confirmLabel: "确认全量重建",
      tone: "danger",
      onConfirm: async () => {
        const res = await triggerEmbeddingBackfill(true);
        notify.success(`已提交全量向量重建，共入队 ${res.enqueued_count} 场会话`);
        await onRefresh();
      },
    });
  }

  function handleVpBackfill() {
    void runAction("vp-backfill", async () => {
      const res = await triggerVoiceprintBackfill(false);
      notify.success(`已为 ${res.enqueued_count} 场历史会话入队回填声纹`);
      await onRefresh();
    });
  }

  function handleAskVpRecompute() {
    onAskConfirm({
      title: "全量重算跨场声纹？",
      description:
        "将重新对所有保留原音频的已完成会话提取说话人声纹特征并刷新跨场匹配草稿，已有手动确认记录会保留。",
      confirmLabel: "确认全量重算",
      tone: "danger",
      onConfirm: async () => {
        const res = await triggerVoiceprintBackfill(true);
        notify.success(`已提交全量声纹重算，共入队 ${res.enqueued_count} 场会话`);
        await onRefresh();
      },
    });
  }

  if (loading && !embedding && !voiceprint) {
    return <div className="ops-surface ops-empty-box">正在加载索引与声纹引擎状态…</div>;
  }

  const embEnabled = Boolean(embedding?.enabled);
  const vpEnabled = Boolean(voiceprint?.enabled);
  const vpHealthy = Boolean(vpEnabled && voiceprint?.health?.ok);

  return (
    <div className="ops-grid-2">
      {/* Semantic Vector Index Card */}
      <section className="ops-surface ops-surface-pad ops-card-flex" aria-label="语义向量索引">
        <div>
          <div className="ops-card-head">
            <div className="min-w-0">
              <h2 className="ops-section-title">
                <Layers size={15} aria-hidden="true" />
                <span>语义向量索引</span>
              </h2>
              <p className="ops-section-desc">SQLite 混合检索与跨会话主题召回</p>
            </div>
            {!embEnabled ? (
              <span className="ops-status-inline is-muted is-sm">
                <span className="ops-dot ops-dot-ring" />
                <span>未配置</span>
              </span>
            ) : pendingEmb > 0 ? (
              <span className="ops-status-inline is-warn is-sm">
                <span className="ops-dot ops-dot-warn" />
                <span>待补齐 {pendingEmb} 场</span>
              </span>
            ) : (
              <span className="ops-status-inline is-ok is-sm">
                <span className="ops-dot ops-dot-ok" />
                <span>全库已同步</span>
              </span>
            )}
          </div>

          <div className="ops-meta-strip">
            <span className="ops-mono-tag">{embedding?.model || "未启用向量模型"}</span>
            <span className="ops-cell-subtle text-xs">
              {embEnabled ? "已启用" : "仅全文 FTS5 检索"}
            </span>
          </div>

          <div className="ops-metric-grid-3 tabular-nums">
            <div className="ops-metric-cell">
              <div className="ops-metric-label">已同步会话</div>
              <div className="ops-metric-val">
                {embedding?.indexed_sessions ?? 0} / {embedding?.total_done_sessions ?? 0}
              </div>
            </div>
            <div className="ops-metric-cell">
              <div className="ops-metric-label">缺失向量</div>
              <div className="ops-metric-val">{embedding?.missing_vector_sessions ?? 0}</div>
            </div>
            <div className="ops-metric-cell">
              <div className="ops-metric-label">旧模型待重建</div>
              <div className="ops-metric-val">{embedding?.stale_model_sessions ?? 0}</div>
            </div>
            <div className="ops-metric-cell">
              <div className="ops-metric-label">向量化切块</div>
              <div className="ops-metric-val is-compact">
                {embedding?.indexed_chunks ?? 0} / {embedding?.total_chunks ?? 0}
              </div>
            </div>
            <div className="ops-metric-cell">
              <div className="ops-metric-label">活跃任务</div>
              <div className="ops-metric-val">{embedding?.active_jobs ?? 0}</div>
            </div>
            <div className="ops-metric-cell">
              <div className="ops-metric-label">失败任务</div>
              <div
                className={cn(
                  "ops-metric-val",
                  (embedding?.failed_jobs ?? 0) > 0 && "is-danger",
                )}
              >
                {embedding?.failed_jobs ?? 0}
              </div>
            </div>
          </div>
        </div>

        <div className="ops-card-foot">
          <button
            type="button"
            className="ops-btn ops-btn-primary ops-btn-sm"
            disabled={!embEnabled || pendingEmb === 0 || busyKey === "emb-backfill"}
            onClick={handleEmbBackfill}
          >
            补齐缺失 ({pendingEmb})
          </button>
          <button
            type="button"
            className="ops-btn ops-btn-secondary ops-btn-sm"
            disabled={!embEnabled || Boolean(busyKey)}
            onClick={handleAskEmbRebuild}
          >
            全量重建索引
          </button>
        </div>
      </section>

      {/* Cross-Session Voiceprint Engine Card */}
      <section className="ops-surface ops-surface-pad ops-card-flex" aria-label="跨场声纹引擎">
        <div>
          <div className="ops-card-head">
            <div className="min-w-0">
              <h2 className="ops-section-title">
                <Users size={15} aria-hidden="true" />
                <span>跨场声纹引擎</span>
              </h2>
              <p className="ops-section-desc">服务端自闭环轻量 ONNX 提取与说话人跨场归类</p>
            </div>
            {!vpEnabled ? (
              <span className="ops-status-inline is-muted is-sm">
                <span className="ops-dot ops-dot-ring" />
                <span>未启用</span>
              </span>
            ) : vpHealthy ? (
              <span className="ops-status-inline is-ok is-sm">
                <span className="ops-dot ops-dot-ok" />
                <span>Helper 健康</span>
              </span>
            ) : (
              <span className="ops-status-inline is-danger is-sm">
                <span className="ops-dot ops-dot-danger" />
                <span>Helper 异常</span>
              </span>
            )}
          </div>

          <div className="ops-meta-strip">
            <span className="ops-mono-tag">{voiceprint?.model_id || "未启用声纹模型"}</span>
            <span className="ops-cell-subtle text-xs">
              {formatVoiceprintMode(voiceprint?.mode)}
            </span>
          </div>

          {vpEnabled && !vpHealthy && voiceprint?.health?.message ? (
            <div className="ops-err-inline mt-2">{voiceprint.health.message}</div>
          ) : null}

          <div className="ops-metric-grid-3 tabular-nums">
            <div className="ops-metric-cell">
              <div className="ops-metric-label">已确认样本</div>
              <div className="ops-metric-val">{voiceprint?.verified_embeddings ?? 0}</div>
            </div>
            <div className="ops-metric-cell">
              <div className="ops-metric-label">待追认未命名</div>
              <div className="ops-metric-val">{voiceprint?.unmatched_embeddings ?? 0}</div>
            </div>
            <div className="ops-metric-cell">
              <div className="ops-metric-label">待回填会话</div>
              <div className="ops-metric-val">{voiceprint?.pending_backfill_sessions ?? 0}</div>
            </div>
            <div className="ops-metric-cell">
              <div className="ops-metric-label">活跃声纹任务</div>
              <div className="ops-metric-val">{voiceprint?.active_jobs ?? 0}</div>
            </div>
            <div className="ops-metric-cell">
              <div className="ops-metric-label">失败声纹任务</div>
              <div
                className={cn(
                  "ops-metric-val",
                  (voiceprint?.failed_jobs ?? 0) > 0 && "is-danger",
                )}
              >
                {voiceprint?.failed_jobs ?? 0}
              </div>
            </div>
            <div className="ops-metric-cell">
              <div className="ops-metric-label">运行状态</div>
              <div className="ops-metric-val is-compact">
                {vpHealthy ? "就绪" : vpEnabled ? "受限" : "关闭"}
              </div>
            </div>
          </div>
        </div>

        <div className="ops-card-foot">
          <button
            type="button"
            className="ops-btn ops-btn-primary ops-btn-sm"
            disabled={
              !vpEnabled ||
              (voiceprint?.pending_backfill_sessions ?? 0) === 0 ||
              busyKey === "vp-backfill"
            }
            onClick={handleVpBackfill}
          >
            回填历史 ({voiceprint?.pending_backfill_sessions ?? 0})
          </button>
          <button
            type="button"
            className="ops-btn ops-btn-secondary ops-btn-sm"
            disabled={!vpEnabled || Boolean(busyKey)}
            onClick={handleAskVpRecompute}
          >
            全量重算声纹
          </button>
        </div>
      </section>
    </div>
  );
}
