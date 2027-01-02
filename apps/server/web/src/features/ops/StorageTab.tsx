import { Clock, Database, Plus } from "lucide-react";
import { useEffect, useState } from "react";
import { Dialog } from "@/components/ui";
import { cn } from "@/lib/cn";
import { notify } from "@/lib/toast";
import {
  createBackup,
  deleteRetentionRule,
  dryRunRetention,
  pruneStorage,
  runRetentionNow,
  updateRetentionRuleById,
  updateRetentionSchedule,
  type BackupInfo,
  type RetentionDryRunOutput,
  type RetentionRule,
  type RetentionRuleInput,
  type RetentionStateOutput,
  type StorageBreakdown,
} from "./ops-api";
import {
  formatBytes,
  formatDateTimeShort,
  formatRetentionRuleScope,
  formatSessionKindLabel,
  formatSourceTypeLabel,
} from "./ops-format";
import type { ConfirmRequest } from "./QueueTab";

export interface StorageTabProps {
  storage: StorageBreakdown | null;
  backups: BackupInfo[];
  retention: RetentionStateOutput | null;
  loading: boolean;
  onRefresh: () => Promise<void>;
  onAskConfirm: (req: ConfirmRequest) => void;
}

const KIND_CHOICES = ["meeting", "conversation", "voice_note", "media_or_noise"] as const;
const SOURCE_CHOICES = [
  "desktop_macos",
  "desktop_windows",
  "offline_bean",
  "phone_memo",
  "phone_call",
  "manual_import",
] as const;

interface RuleFormState {
  id?: string;
  name: string;
  enabled: boolean;
  priority: number;
  olderThanDays: number;
  kinds: string[];
  sourceTypes: string[];
  onlySelfNotParticipated: boolean;
  excludeTagsText: string;
  expr: string;
}

function defaultRuleForm(): RuleFormState {
  return {
    name: "",
    enabled: true,
    priority: 100,
    olderThanDays: 30,
    kinds: [],
    sourceTypes: [],
    onlySelfNotParticipated: false,
    excludeTagsText: "",
    expr: "",
  };
}

function ruleToForm(rule: RetentionRule): RuleFormState {
  return {
    id: rule.id,
    name: rule.name,
    enabled: rule.enabled,
    priority: rule.priority || 100,
    olderThanDays: rule.older_than_days || 30,
    kinds: [...(rule.kinds ?? [])],
    sourceTypes: [...(rule.source_types ?? [])],
    onlySelfNotParticipated: Boolean(rule.only_self_not_participated),
    excludeTagsText: (rule.exclude_tags ?? []).join(", "),
    expr: rule.expr ?? "",
  };
}

function formToRuleInput(form: RuleFormState): RetentionRuleInput {
  return {
    ...(form.id ? { id: form.id } : {}),
    name: form.name.trim(),
    enabled: form.enabled,
    priority: Number(form.priority) || 100,
    older_than_days: Math.max(1, Math.round(Number(form.olderThanDays) || 1)),
    kinds: form.kinds,
    source_types: form.sourceTypes,
    only_self_not_participated: form.onlySelfNotParticipated,
    exclude_tags: form.excludeTagsText
      .split(/[,，]/)
      .map((t) => t.trim())
      .filter(Boolean),
    expr: form.expr.trim(),
  };
}

export function StorageTab({
  storage,
  backups,
  retention,
  loading,
  onRefresh,
  onAskConfirm,
}: StorageTabProps) {
  const [busyKey, setBusyKey] = useState("");
  const [cronDraft, setCronDraft] = useState(retention?.config.cron_expr ?? "0 3 * * *");
  const [dryRun, setDryRun] = useState<RetentionDryRunOutput | null>(null);
  const [ruleModalOpen, setRuleModalOpen] = useState(false);
  const [ruleForm, setRuleForm] = useState<RuleFormState>(defaultRuleForm);
  const [exprCheck, setExprCheck] = useState<{
    status: "idle" | "ok" | "err";
    message: string;
  }>({ status: "idle", message: "" });

  useEffect(() => {
    if (retention?.config.cron_expr) {
      setCronDraft(retention.config.cron_expr);
    }
  }, [retention?.config.cron_expr]);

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

  const normalCat = storage?.categories?.normal ?? { sessions: 0, files: 0, bytes: 0 };
  const noiseCat = storage?.categories?.media_or_noise ?? { sessions: 0, files: 0, bytes: 0 };
  const dupCat = storage?.categories?.folded_duplicate ?? { sessions: 0, files: 0, bytes: 0 };
  const totalBytes = Math.max(0, storage?.total_bytes ?? 0);

  const pctOf = (b: number) => (totalBytes > 0 ? Math.round((b / totalBytes) * 100) : 0);
  const normalPct = totalBytes > 0 ? (normalCat.bytes / totalBytes) * 100 : 0;
  const noisePct = totalBytes > 0 ? (noiseCat.bytes / totalBytes) * 100 : 0;
  const dupPct = totalBytes > 0 ? (dupCat.bytes / totalBytes) * 100 : 0;

  function handleAskPrune(catKey: "media_or_noise" | "folded_duplicate", label: string, bytes: number) {
    onAskConfirm({
      title: `清理「${label}」原声音频？`,
      description: `将删除此类会话的磁盘原声文件（预计释放 ${formatBytes(bytes)}）。逐字稿、AI 纪要与全文/语义检索将完整保留，此操作不可撤销。`,
      confirmLabel: "确认清理原声",
      tone: "danger",
      onConfirm: async () => {
        const res = await pruneStorage([catKey], 0);
        notify.success(
          `已清理 ${res.files_deleted} 个文件，释放 ${formatBytes(res.bytes_freed)}`,
        );
        await onRefresh();
      },
    });
  }

  function handleCreateBackup() {
    void runAction("backup", async () => {
      const res = await createBackup();
      notify.success(
        `热备份完成：${res.backup.filename}（${formatBytes(res.backup.byte_size)}）`,
      );
      await onRefresh();
    });
  }

  function handleToggleRetentionEnabled() {
    if (!retention) return;
    const nextEnabled = !retention.config.enabled;
    void runAction("ret-toggle", async () => {
      await updateRetentionSchedule({ enabled: nextEnabled });
      notify.success(nextEnabled ? "已开启历史录音定时自动清理" : "已暂停定时自动清理");
      await onRefresh();
    });
  }

  function handleSaveCron() {
    const trimmed = cronDraft.trim();
    if (!trimmed) {
      notify.error("请输入标准 5 字段 Cron 表达式（例如 0 3 * * *）");
      return;
    }
    void runAction("ret-cron", async () => {
      await updateRetentionSchedule({ cron_expr: trimmed });
      notify.success("定时清理 Cron 计划已保存并热生效");
      await onRefresh();
    });
  }

  function handleDryRun(ruleId?: string) {
    void runAction(`dryrun-${ruleId ?? "all"}`, async () => {
      const res = await dryRunRetention(ruleId ? { rule_id: ruleId, sample_limit: 10 } : { sample_limit: 10 });
      setDryRun(res);
      notify.info(
        `模拟预览完成：预计瘦身 ${res.matched_sessions} 场，释放 ${formatBytes(res.estimated_bytes_freed)}`,
      );
    });
  }

  function handleAskRunRetentionNow() {
    onAskConfirm({
      title: "立即执行历史录音清理？",
      description:
        "将按当前已启用的全部保留策略清理命中会话的磁盘音频文件（受保护标签与未完成会话将自动跳过），逐字稿与纪要始终保留。",
      confirmLabel: "立即执行清理",
      tone: "danger",
      onConfirm: async () => {
        const res = await runRetentionNow();
        notify.success(
          `清理完成：瘦身 ${res.sessions_pruned} 场会话，释放 ${formatBytes(res.bytes_freed)}`,
        );
        setDryRun(null);
        await onRefresh();
      },
    });
  }

  function handleToggleRuleEnabled(rule: RetentionRule) {
    void runAction(`rule-toggle-${rule.id}`, async () => {
      await updateRetentionRuleById(rule.id, {
        id: rule.id,
        name: rule.name,
        enabled: !rule.enabled,
        priority: rule.priority,
        older_than_days: rule.older_than_days,
        kinds: rule.kinds ?? [],
        source_types: rule.source_types ?? [],
        only_self_not_participated: rule.only_self_not_participated,
        exclude_tags: rule.exclude_tags ?? [],
        expr: rule.expr ?? "",
      });
      notify.success(!rule.enabled ? `已启用规则「${rule.name}」` : `已停用规则「${rule.name}」`);
      await onRefresh();
    });
  }

  function openNewRuleModal() {
    setRuleForm(defaultRuleForm());
    setExprCheck({ status: "idle", message: "" });
    setRuleModalOpen(true);
  }

  function openEditRuleModal(rule: RetentionRule) {
    setRuleForm(ruleToForm(rule));
    setExprCheck({ status: "idle", message: "" });
    setRuleModalOpen(true);
  }

  async function handleValidateRuleExpr() {
    if (!ruleForm.name.trim()) {
      setExprCheck({ status: "err", message: "请先填写规则名称后再校验" });
      return;
    }
    setBusyKey("expr-validate");
    try {
      const res = await dryRunRetention({ rule: formToRuleInput(ruleForm), sample_limit: 5 });
      setExprCheck({
        status: "ok",
        message: `校验通过 · 当前可命中 ${res.matched_sessions} 场会话（预计释放 ${formatBytes(res.estimated_bytes_freed)}）`,
      });
    } catch (err) {
      setExprCheck({
        status: "err",
        message: err instanceof Error ? err.message : "规则表达式校验未通过",
      });
    } finally {
      setBusyKey("");
    }
  }

  async function handleSaveRule() {
    if (!ruleForm.name.trim()) {
      setExprCheck({ status: "err", message: "请输入规则名称" });
      return;
    }
    const payload = formToRuleInput(ruleForm);
    setBusyKey("save-rule");
    try {
      if (ruleForm.id) {
        await updateRetentionRuleById(ruleForm.id, payload);
        notify.success(`已更新清理规则「${payload.name}」`);
      } else {
        await updateRetentionSchedule({ rule: payload });
        notify.success(`已新增清理规则「${payload.name}」`);
      }
      setRuleModalOpen(false);
      await onRefresh();
    } catch (err) {
      setExprCheck({
        status: "err",
        message: err instanceof Error ? err.message : "保存规则失败",
      });
    } finally {
      setBusyKey("");
    }
  }

  function handleAskDeleteRule(rule: RetentionRule) {
    onAskConfirm({
      title: `删除清理规则「${rule.name}」？`,
      description: "删除后该规则将不再参与定时或手动清理，已清理的音频不受影响。",
      confirmLabel: "确认删除",
      tone: "danger",
      onConfirm: async () => {
        await deleteRetentionRule(rule.id);
        notify.success(`已删除规则「${rule.name}」`);
        await onRefresh();
      },
    });
  }

  const toggleChip = (list: string[], value: string) =>
    list.includes(value) ? list.filter((x) => x !== value) : [...list, value];

  const guardedSkipTotal = dryRun
    ? (dryRun.skipped_guardrails.not_done ?? 0) +
      (dryRun.skipped_guardrails.pending_drafts ?? 0) +
      (dryRun.skipped_guardrails.protected_tag ?? 0) +
      (dryRun.skipped_guardrails.younger_than_min_age ?? 0)
    : 0;

  return (
    <>
      {/* Archive Disk Breakdown */}
      <section className="ops-surface ops-surface-pad" aria-label="归档音频磁盘占用分布">
        <div className="ops-storage-top">
          <div>
            <h2 className="ops-section-title">归档音频磁盘占用分布</h2>
            <p className="ops-section-desc">
              清理原声仅删除磁盘音频文件，逐字稿、AI 纪要与全文/语义检索始终完整保留。
            </p>
          </div>
          <span className="ops-storage-total tabular-nums">
            {formatBytes(totalBytes)} · {storage?.total_files ?? 0} 文件 · 已瘦身{" "}
            {storage?.pruned_sessions ?? 0} 场
          </span>
        </div>

        {/* Strict-CSP SVG stacked distribution bar (zero inline style attributes) */}
        <svg
          className="ops-dist-svg"
          viewBox="0 0 100 6"
          preserveAspectRatio="none"
          aria-hidden="true"
        >
          <rect className="ops-dist-bg" x="0" y="0" width="100" height="6" />
          {normalPct > 0 ? (
            <rect className="ops-dist-normal" x="0" y="0" width={normalPct} height="6" />
          ) : null}
          {noisePct > 0 ? (
            <rect className="ops-dist-noise" x={normalPct} y="0" width={noisePct} height="6" />
          ) : null}
          {dupPct > 0 ? (
            <rect
              className="ops-dist-dup"
              x={normalPct + noisePct}
              y="0"
              width={dupPct}
              height="6"
            />
          ) : null}
        </svg>

        <div className="ops-storage-row">
          <div className="ops-storage-row-left">
            <span className="ops-swatch ops-swatch-normal" aria-hidden="true" />
            <div className="min-w-0">
              <div className="text-[13px] font-medium text-[#09090b]">正常会话原声</div>
              <div className="ops-sub-note tabular-nums">
                {normalCat.sessions} 场会话 · {normalCat.files} 个文件 ·{" "}
                {formatBytes(normalCat.bytes)}（{pctOf(normalCat.bytes)}%）
              </div>
            </div>
          </div>
          <span className="ops-status-inline is-ok is-sm">
            <span className="ops-dot ops-dot-ok" />
            <span>受保护</span>
          </span>
        </div>

        <div className="ops-storage-row">
          <div className="ops-storage-row-left">
            <span className="ops-swatch ops-swatch-noise" aria-hidden="true" />
            <div className="min-w-0">
              <div className="text-[13px] font-medium text-[#09090b]">媒体 / 噪音录音</div>
              <div className="ops-sub-note tabular-nums">
                {noiseCat.sessions} 场会话 · {noiseCat.files} 个文件 ·{" "}
                {formatBytes(noiseCat.bytes)}（{pctOf(noiseCat.bytes)}%）
              </div>
            </div>
          </div>
          <button
            type="button"
            className="ops-btn ops-btn-danger-quiet ops-btn-sm"
            disabled={noiseCat.bytes <= 0 || Boolean(busyKey)}
            onClick={() => handleAskPrune("media_or_noise", "媒体 / 噪音录音", noiseCat.bytes)}
          >
            {noiseCat.bytes <= 0 ? "无占用" : "清理原声"}
          </button>
        </div>

        <div className="ops-storage-row">
          <div className="ops-storage-row-left">
            <span className="ops-swatch ops-swatch-dup" aria-hidden="true" />
            <div className="min-w-0">
              <div className="text-[13px] font-medium text-[#09090b]">折叠重复录音</div>
              <div className="ops-sub-note tabular-nums">
                {dupCat.sessions} 场会话 · {dupCat.files} 个文件 · {formatBytes(dupCat.bytes)}（
                {pctOf(dupCat.bytes)}%）
              </div>
            </div>
          </div>
          <button
            type="button"
            className="ops-btn ops-btn-danger-quiet ops-btn-sm"
            disabled={dupCat.bytes <= 0 || Boolean(busyKey)}
            onClick={() => handleAskPrune("folded_duplicate", "折叠重复录音", dupCat.bytes)}
          >
            {dupCat.bytes <= 0 ? "无占用" : "清理原声"}
          </button>
        </div>
      </section>

      {/* SQLite Online Hot Backup */}
      <section className="ops-surface" aria-label="SQLite 在线热备份">
        <div className="ops-section-head">
          <div className="min-w-0">
            <h2 className="ops-section-title">
              <Database size={14} aria-hidden="true" />
              <span>SQLite 在线热备份</span>
            </h2>
            <p className="ops-section-desc">
              只读热快照与完整性校验，不阻塞录音入库与检索，默认滚动保留最近快照。
            </p>
          </div>
          <button
            type="button"
            className="ops-btn ops-btn-secondary ops-btn-sm"
            disabled={busyKey === "backup"}
            onClick={handleCreateBackup}
          >
            {busyKey === "backup" ? "正在备份…" : "立即热备份"}
          </button>
        </div>

        {loading && backups.length === 0 ? (
          <div className="ops-empty-box">正在读取热备份列表…</div>
        ) : backups.length === 0 ? (
          <div className="ops-empty-box">暂无在线热备份，点击右上角「立即热备份」创建首份快照。</div>
        ) : (
          backups.map((b) => (
            <div key={b.filename} className="ops-backup-row">
              <div className="min-w-0">
                <div className="font-mono-code truncate text-xs font-medium text-[#09090b]">
                  {b.filename}
                </div>
                <div className="ops-sub-note tabular-nums">
                  {formatDateTimeShort(b.created_at)} · {formatBytes(b.byte_size)}
                </div>
              </div>
              <span className="ops-status-inline is-ok is-sm">
                <span className="ops-dot ops-dot-ok" />
                <span>0600 · 校验通过</span>
              </span>
            </div>
          ))
        )}
      </section>

      {/* Scheduled Retention Cleanup */}
      <section className="ops-surface" aria-label="历史录音定时清理策略">
        <div className="ops-section-head">
          <div className="min-w-0">
            <h2 className="ops-section-title">
              <Clock size={14} aria-hidden="true" />
              <span>历史录音定时清理策略</span>
            </h2>
            <p className="ops-section-desc tabular-nums">
              {retention?.config.last_run_at
                ? `上次执行：${formatDateTimeShort(retention.config.last_run_at)} · 瘦身 ${retention.config.last_run_sessions ?? 0} 场 · 释放 ${formatBytes(retention.config.last_run_bytes_freed ?? 0)}`
                : "带标签护栏与模拟预览的定时原声瘦身策略，受保护标签始终跳过。"}
            </p>
          </div>
          <button
            type="button"
            className="ops-btn ops-btn-secondary ops-btn-sm"
            onClick={openNewRuleModal}
          >
            <Plus size={12} aria-hidden="true" />
            <span>新增规则</span>
          </button>
        </div>

        <div className="ops-schedule-bar">
          <div className="ops-schedule-left">
            <button
              type="button"
              role="switch"
              className="ops-switch"
              aria-checked={Boolean(retention?.config.enabled)}
              aria-label="启用定时自动清理"
              disabled={!retention || busyKey === "ret-toggle"}
              onClick={handleToggleRetentionEnabled}
            >
              <span className="ops-switch-knob" />
            </button>
            <span className="text-[12.5px] font-medium text-[#18181b]">启用定时任务</span>
            <input
              type="text"
              className="ops-input ops-input-cron font-mono-code"
              value={cronDraft}
              onChange={(e) => setCronDraft(e.target.value)}
              aria-label="Cron 计划表达式"
              placeholder="0 3 * * *"
            />
            {retention?.config.timezone ? (
              <span className="text-xs text-[#8a8f98]">
                时区：{retention.config.timezone}
                {retention.config.next_run_at
                  ? ` · 下次 ${formatDateTimeShort(retention.config.next_run_at)}`
                  : ""}
              </span>
            ) : null}
          </div>

          <div className="ops-schedule-actions">
            <button
              type="button"
              className="ops-btn ops-btn-secondary ops-btn-sm"
              disabled={busyKey === "ret-cron"}
              onClick={handleSaveCron}
            >
              保存计划
            </button>
            <button
              type="button"
              className="ops-btn ops-btn-secondary ops-btn-sm"
              disabled={busyKey === "dryrun-all"}
              onClick={() => (dryRun ? setDryRun(null) : handleDryRun())}
            >
              {dryRun ? "收起预览" : "模拟预览"}
            </button>
            <button
              type="button"
              className="ops-btn ops-btn-danger-quiet ops-btn-sm"
              disabled={Boolean(busyKey)}
              onClick={handleAskRunRetentionNow}
            >
              立即执行
            </button>
          </div>
        </div>

        {dryRun ? (
          <div className="ops-dryrun-strip" role="region" aria-label="模拟清理预览结果">
            <div className="ops-dryrun-head">
              <span className="text-xs font-semibold text-[#18181b]">
                模拟预览（Dry-Run · 零磁盘删除）
              </span>
              <span className="ops-status-inline is-ok is-sm">
                <span className="ops-dot ops-dot-ok" />
                <span>安全校验通过</span>
              </span>
            </div>
            <div className="ops-kpi-grid-4 tabular-nums">
              <div className="ops-mini-stat">
                <div className="ops-mini-stat-label">预计瘦身会话</div>
                <div className="ops-mini-stat-val">
                  {dryRun.matched_sessions} / {dryRun.evaluated_sessions} 场
                </div>
              </div>
              <div className="ops-mini-stat">
                <div className="ops-mini-stat-label">预计删除音频</div>
                <div className="ops-mini-stat-val">{dryRun.estimated_files_deleted} 个文件</div>
              </div>
              <div className="ops-mini-stat">
                <div className="ops-mini-stat-label">预计释放空间</div>
                <div className="ops-mini-stat-val">
                  {formatBytes(dryRun.estimated_bytes_freed)}
                </div>
              </div>
              <div className="ops-mini-stat">
                <div className="ops-mini-stat-label">护栏保护跳过</div>
                <div className="ops-mini-stat-val">{guardedSkipTotal} 场</div>
              </div>
            </div>
          </div>
        ) : null}

        {loading && !retention ? (
          <div className="ops-empty-box">正在加载清理规则…</div>
        ) : !retention || retention.rules.length === 0 ? (
          <div className="ops-empty-box">暂无清理规则，点击右上角「新增规则」添加。</div>
        ) : (
          <div>
            {retention.rules.map((rule) => (
              <div key={rule.id} className="ops-rule-row">
                <div className="ops-rule-left">
                  <button
                    type="button"
                    role="switch"
                    className="ops-switch mt-0.5"
                    aria-checked={rule.enabled}
                    aria-label={`切换规则 ${rule.name}`}
                    disabled={busyKey === `rule-toggle-${rule.id}`}
                    onClick={() => handleToggleRuleEnabled(rule)}
                  >
                    <span className="ops-switch-knob" />
                  </button>
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="text-[13px] font-medium text-[#09090b]">{rule.name}</span>
                      <span className="ops-cell-subtle tabular-nums text-xs">
                        ≥ {rule.older_than_days} 天 · {rule.is_preset ? "预设" : "自定义"}
                      </span>
                    </div>
                    <div className="ops-sub-note">{formatRetentionRuleScope(rule)}</div>
                    {rule.expr ? (
                      <div className="mt-1.5">
                        <span className="ops-mono-tag">expr: {rule.expr}</span>
                      </div>
                    ) : null}
                  </div>
                </div>

                <div className="ops-rule-actions">
                  <button
                    type="button"
                    className="ops-btn ops-btn-ghost ops-btn-sm"
                    disabled={Boolean(busyKey)}
                    onClick={() => handleDryRun(rule.id)}
                  >
                    预览
                  </button>
                  <button
                    type="button"
                    className="ops-btn ops-btn-ghost ops-btn-sm"
                    onClick={() => openEditRuleModal(rule)}
                  >
                    编辑
                  </button>
                  {!rule.is_preset ? (
                    <button
                      type="button"
                      className="ops-btn ops-btn-danger-ghost ops-btn-sm"
                      onClick={() => handleAskDeleteRule(rule)}
                    >
                      删除
                    </button>
                  ) : null}
                </div>
              </div>
            ))}
          </div>
        )}
      </section>

      {/* Add / Edit Retention Rule Dialog */}
      {ruleModalOpen ? (
        <Dialog
          open={ruleModalOpen}
          onOpenChange={setRuleModalOpen}
          title={ruleForm.id ? "编辑清理规则" : "新增自定义清理规则"}
        description="支持按会话类型、来源、保留天数与 expr 沙盒条件组合过滤；含受保护标签的会话始终跳过。"
        footer={
          <>
            <button
              type="button"
              className="ops-btn ops-btn-secondary"
              onClick={() => setRuleModalOpen(false)}
            >
              取消
            </button>
            <button
              type="button"
              className="ops-btn ops-btn-secondary"
              disabled={busyKey === "expr-validate"}
              onClick={() => void handleValidateRuleExpr()}
            >
              {busyKey === "expr-validate" ? "校验中…" : "校验表达式"}
            </button>
            <button
              type="button"
              className="ops-btn ops-btn-primary"
              disabled={busyKey === "save-rule"}
              onClick={() => void handleSaveRule()}
            >
              {busyKey === "save-rule" ? "保存中…" : "保存规则"}
            </button>
          </>
        }
      >
        <div className="ops-form-stack">
          <div>
            <label className="ops-field-label" htmlFor="ops-rule-name">
              规则名称
            </label>
            <input
              id="ops-rule-name"
              type="text"
              className="ops-input ops-input-full"
              value={ruleForm.name}
              onChange={(e) => setRuleForm((prev) => ({ ...prev, name: e.target.value }))}
              placeholder="例如：30 天以上超长噪音录音清理"
            />
          </div>

          <div className="ops-form-grid-2">
            <div>
              <label className="ops-field-label" htmlFor="ops-rule-days">
                保留天数下限（≥ 1 天）
              </label>
              <input
                id="ops-rule-days"
                type="number"
                min={1}
                max={3650}
                className="ops-input ops-input-full tabular-nums"
                value={ruleForm.olderThanDays}
                onChange={(e) =>
                  setRuleForm((prev) => ({
                    ...prev,
                    olderThanDays: Math.max(1, Number(e.target.value) || 1),
                  }))
                }
              />
            </div>
            <div>
              <label className="ops-field-label" htmlFor="ops-rule-priority">
                匹配优先级（越小越先匹配）
              </label>
              <input
                id="ops-rule-priority"
                type="number"
                min={1}
                max={9999}
                className="ops-input ops-input-full tabular-nums"
                value={ruleForm.priority}
                onChange={(e) =>
                  setRuleForm((prev) => ({
                    ...prev,
                    priority: Math.max(1, Number(e.target.value) || 100),
                  }))
                }
              />
            </div>
          </div>

          <div>
            <span className="ops-field-label">限定会话类型（不选表示全部）</span>
            <div className="ops-chip-group">
              {KIND_CHOICES.map((kind) => {
                const selected = ruleForm.kinds.includes(kind);
                return (
                  <button
                    key={kind}
                    type="button"
                    className={cn("ops-chip-toggle", selected && "is-selected")}
                    onClick={() =>
                      setRuleForm((prev) => ({
                        ...prev,
                        kinds: toggleChip(prev.kinds, kind),
                      }))
                    }
                  >
                    {formatSessionKindLabel(kind)}
                  </button>
                );
              })}
            </div>
          </div>

          <div>
            <span className="ops-field-label">限定来源类型（不选表示全部）</span>
            <div className="ops-chip-group">
              {SOURCE_CHOICES.map((src) => {
                const selected = ruleForm.sourceTypes.includes(src);
                return (
                  <button
                    key={src}
                    type="button"
                    className={cn("ops-chip-toggle", selected && "is-selected")}
                    onClick={() =>
                      setRuleForm((prev) => ({
                        ...prev,
                        sourceTypes: toggleChip(prev.sourceTypes, src),
                      }))
                    }
                  >
                    {formatSourceTypeLabel(src)}
                  </button>
                );
              })}
            </div>
          </div>

          <div className="flex items-center gap-2.5">
            <button
              type="button"
              role="switch"
              className="ops-switch"
              aria-checked={ruleForm.onlySelfNotParticipated}
              aria-label="仅匹配本人未发言会话"
              onClick={() =>
                setRuleForm((prev) => ({
                  ...prev,
                  onlySelfNotParticipated: !prev.onlySelfNotParticipated,
                }))
              }
            >
              <span className="ops-switch-knob" />
            </button>
            <span className="text-xs text-[#3f3f46]">仅匹配本人未发言会话</span>
          </div>

          <div>
            <label className="ops-field-label" htmlFor="ops-rule-exclude-tags">
              额外排除标签（逗号分隔）
            </label>
            <input
              id="ops-rule-exclude-tags"
              type="text"
              className="ops-input ops-input-full"
              value={ruleForm.excludeTagsText}
              onChange={(e) =>
                setRuleForm((prev) => ({ ...prev, excludeTagsText: e.target.value }))
              }
              placeholder="例如：重要, 客户签约"
            />
          </div>

          <div>
            <label className="ops-field-label" htmlFor="ops-rule-expr">
              高级条件表达式（expr，可选）
            </label>
            <textarea
              id="ops-rule-expr"
              rows={2}
              className="ops-textarea font-mono-code text-xs"
              value={ruleForm.expr}
              onChange={(e) => {
                setRuleForm((prev) => ({ ...prev, expr: e.target.value }));
                setExprCheck({ status: "idle", message: "" });
              }}
              placeholder="例如：duration_min > 15 && audio_size_mb > 30"
            />
            {exprCheck.status !== "idle" ? (
              <div
                className={cn(
                  "ops-expr-feedback",
                  exprCheck.status === "ok" ? "is-ok" : "is-err",
                )}
              >
                {exprCheck.message}
              </div>
            ) : (
              <div className="ops-sub-note text-[11.5px]">
                可用变量：age_days, kind, source_type, duration_min, self_talk_sec,
                self_participated, tags, has_pending_drafts, audio_size_mb
              </div>
            )}
          </div>
        </div>
        </Dialog>
      ) : null}
    </>
  );
}
