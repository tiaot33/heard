import { Plus, RefreshCw, Trash2 } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { Badge, Button, ConfirmDialog, Drawer } from "@/components/ui";
import { notify } from "@/lib/toast";
import type { UsageBudgetStatus } from "@/lib/types";
import {
  recalculateUsageCosts,
  resumeUsageBudgetToday,
  syncUsagePricing,
  updateUsageBudget,
  updateUsagePricing,
} from "./api";
import {
  formatCost,
  formatShortTimestamp,
  type ConfiguredModelPriceCheck,
  type ModelPricingRule,
  type OpsUsageReport,
  type UsageCurrency,
} from "./types";

export interface BudgetMetersProps {
  budget: UsageBudgetStatus;
  currency: UsageCurrency;
  rate: number;
}

interface EditableRuleRow {
  rowId: number;
  rule: ModelPricingRule;
}

function parseNonNegNumber(raw: string): number | null {
  const trimmed = raw.trim();
  if (trimmed === "") return null;
  const n = Number(trimmed);
  if (!Number.isFinite(n) || n < 0) return null;
  return n;
}

function ruleMatchesTarget(
  rule: ModelPricingRule,
  targetModel: string,
  targetProvider: string,
): boolean {
  if (!targetModel.trim()) return false;
  if (rule.model.trim().toLowerCase() !== targetModel.trim().toLowerCase()) {
    return false;
  }
  const tp = targetProvider.trim().toLowerCase();
  const rp = (rule.provider ?? "").trim().toLowerCase();
  return !tp || rp === tp;
}

function MeterBarSvg({ ratio }: { ratio: number }) {
  const clamped = Math.max(0, Math.min(100, Math.round(ratio * 100)));
  const fill = ratio >= 1 ? "#c81e2b" : ratio >= 0.8 ? "#925400" : "#111318";
  return (
    <svg
      className="usage-meter-svg"
      viewBox="0 0 100 6"
      preserveAspectRatio="none"
      aria-hidden="true"
    >
      <rect x="0" y="0" width="100" height="6" rx="3" fill="#f5f5f7" />
      {clamped > 0 ? <rect x="0" y="0" width={clamped} height="6" rx="3" fill={fill} /> : null}
    </svg>
  );
}

export function BudgetMeters({ budget, currency, rate }: BudgetMetersProps) {
  const costRatio =
    budget.daily_cost_limit_usd > 0
      ? budget.today_paid_cost_usd / budget.daily_cost_limit_usd
      : 0;
  const asrRatio =
    budget.daily_cloud_asr_minutes > 0
      ? budget.today_cloud_asr_minutes / budget.daily_cloud_asr_minutes
      : 0;

  return (
    <div className="usage-meters-stack">
      <div className="usage-meter">
        <div className="usage-meter-head">
          <span className="usage-meter-label">今日付费估算费用</span>
          <span className="usage-meter-val">
            {formatCost(budget.today_paid_cost_usd, currency, rate)} /{" "}
            {budget.daily_cost_limit_usd > 0
              ? `${formatCost(budget.daily_cost_limit_usd, currency, rate)} (${Math.round(costRatio * 100)}%)`
              : "不限"}
          </span>
        </div>
        <MeterBarSvg ratio={costRatio} />
      </div>

      <div className="usage-meter">
        <div className="usage-meter-head">
          <span className="usage-meter-label">今日云端转写时长</span>
          <span className="usage-meter-val">
            {budget.today_cloud_asr_minutes.toFixed(1)} /{" "}
            {budget.daily_cloud_asr_minutes > 0
              ? `${budget.daily_cloud_asr_minutes} 分钟 (${Math.round(asrRatio * 100)}%)`
              : "不限"}
          </span>
        </div>
        <MeterBarSvg ratio={asrRatio} />
      </div>
    </div>
  );
}

export interface PricingBudgetDrawerProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  report: OpsUsageReport;
  currency: UsageCurrency;
  configuredChecks: ConfiguredModelPriceCheck[];
  highlightModel: string;
  highlightProvider?: string;
  prefillRule?: ModelPricingRule | null;
  onMutated: () => Promise<void>;
}

export function PricingBudgetDrawer({
  open,
  onOpenChange,
  report,
  currency,
  configuredChecks,
  highlightModel,
  highlightProvider = "",
  prefillRule,
  onMutated,
}: PricingBudgetDrawerProps) {
  const [isMobile, setIsMobile] = useState(
    () => typeof window !== "undefined" && window.innerWidth < 768,
  );
  const nextRowIdRef = useRef(1);
  const wasOpenRef = useRef(false);

  const toEditableRows = useCallback((models: ModelPricingRule[]): EditableRuleRow[] => {
    return models.map((rule) => ({
      rowId: nextRowIdRef.current++,
      rule: { ...rule },
    }));
  }, []);

  const [costLimitInput, setCostLimitInput] = useState(
    String(report.budget.daily_cost_limit_usd ?? 0),
  );
  const [asrLimitInput, setAsrLimitInput] = useState(
    String(report.budget.daily_cloud_asr_minutes ?? 0),
  );
  const [budgetDirty, setBudgetDirty] = useState(false);
  const [budgetValidationError, setBudgetValidationError] = useState("");

  const [fxRateInput, setFxRateInput] = useState(String(report.pricing.usd_to_cny || 7.2));
  const [defaultCurrency, setDefaultCurrency] = useState<UsageCurrency>(
    report.pricing.display_currency === "USD" ? "USD" : "CNY",
  );
  const [ruleRows, setRuleRows] = useState<EditableRuleRow[]>(() =>
    toEditableRows(report.pricing.models ?? []),
  );
  const [pricingDirty, setPricingDirty] = useState(false);
  const [recalcOnSave, setRecalcOnSave] = useState(true);

  const [savingBudget, setSavingBudget] = useState(false);
  const [resumingBudget, setResumingBudget] = useState(false);
  const [syncingPricing, setSyncingPricing] = useState(false);
  const [savingPricing, setSavingPricing] = useState(false);
  const [recalculating, setRecalculating] = useState(false);
  const [confirmRecalcAllOpen, setConfirmRecalcAllOpen] = useState(false);

  useEffect(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") return;
    const mq = window.matchMedia("(max-width: 767px)");
    const handleChange = () => setIsMobile(mq.matches);
    handleChange();
    mq.addEventListener("change", handleChange);
    return () => mq.removeEventListener("change", handleChange);
  }, []);

  // Re-sync sections independently: fresh open resets both sections, while background
  // report refreshes (e.g. after saving budget or syncing pricing) never wipe unsaved
  // edits in the other section.
  useEffect(() => {
    const justOpened = open && !wasOpenRef.current;
    wasOpenRef.current = open;
    if (!open) return;

    if (justOpened || !budgetDirty) {
      setCostLimitInput(String(report.budget.daily_cost_limit_usd ?? 0));
      setAsrLimitInput(String(report.budget.daily_cloud_asr_minutes ?? 0));
      setBudgetValidationError("");
      if (justOpened) setBudgetDirty(false);
    }

    if (justOpened || !pricingDirty) {
      setFxRateInput(String(report.pricing.usd_to_cny || 7.2));
      setDefaultCurrency(report.pricing.display_currency === "USD" ? "USD" : "CNY");

      const baseModels = (report.pricing.models ?? []).map((r) => ({ ...r }));
      if (highlightModel) {
        const exists = baseModels.some((r) =>
          ruleMatchesTarget(r, highlightModel, highlightProvider),
        );
        if (!exists) {
          baseModels.unshift(
            prefillRule
              ? { ...prefillRule }
              : {
                  provider: highlightProvider || "openai_compat",
                  model: highlightModel,
                  display_name: highlightModel,
                  input_per_1m_usd: 0,
                  cached_input_per_1m_usd: 0,
                  audio_input_per_1m_usd: 0,
                  output_per_1m_usd: 0,
                  audio_per_hour_usd: 0,
                },
          );
        }
      }
      setRuleRows(toEditableRows(baseModels));
      if (justOpened) setPricingDirty(false);
    }
  }, [
    open,
    report,
    highlightModel,
    highlightProvider,
    prefillRule,
    budgetDirty,
    pricingDirty,
    toEditableRows,
  ]);

  const budget = report.budget;
  const rate = report.usd_to_cny || 7.2;
  const parsedCostLimit = parseNonNegNumber(costLimitInput);
  const parsedAsrLimit = parseNonNegNumber(asrLimitInput);

  const matchedConfigured = configuredChecks.filter((c) => c.matched).length;
  const totalConfigured = configuredChecks.length;

  const badgeTone = budget.tripped
    ? "danger"
    : budget.override_active
      ? "warn"
      : budget.daily_cost_limit_usd > 0 || budget.daily_cloud_asr_minutes > 0
        ? "ok"
        : "neutral";
  const badgeText = budget.tripped
    ? "今日已熔断"
    : budget.override_active
      ? "今日已手动放行"
      : budget.daily_cost_limit_usd > 0 || budget.daily_cloud_asr_minutes > 0
        ? "预算护栏运行中"
        : "未设限额";

  const handleSaveBudget = async (clearOverride = false) => {
    const validCost = parseNonNegNumber(costLimitInput);
    const validAsr = parseNonNegNumber(asrLimitInput);
    if (validCost === null || validAsr === null) {
      const msg = "预算上限必须为大于等于 0 的有效数字（输入 0 表示不限）";
      setBudgetValidationError(msg);
      notify.error(msg);
      return;
    }

    setBudgetValidationError("");
    setSavingBudget(true);
    try {
      const st = await updateUsageBudget({
        daily_cost_limit_usd: validCost,
        daily_cloud_asr_minutes: validAsr,
        ...(clearOverride ? { clear_override: true } : {}),
      });
      setBudgetDirty(false);
      notify.success(
        clearOverride
          ? "已恢复今日预算限制"
          : st.woken_jobs && st.woken_jobs > 0
            ? `每日预算阈值已保存，并已唤醒 ${st.woken_jobs} 条队列任务`
            : "每日预算软上限已保存",
      );
      await onMutated();
    } catch (err) {
      notify.error({
        title: "保存预算阈值失败",
        description: err instanceof Error ? err.message : "请稍后重试",
      });
    } finally {
      setSavingBudget(false);
    }
  };

  const handleResumeBudget = async () => {
    setResumingBudget(true);
    try {
      const st = await resumeUsageBudgetToday();
      notify.success(
        st.woken_jobs && st.woken_jobs > 0
          ? `已临时解除今日熔断，唤醒 ${st.woken_jobs} 条任务，次日零点自动恢复限额`
          : "已临时解除今日熔断，次日零点自动恢复限额",
      );
      await onMutated();
    } catch (err) {
      notify.error({
        title: "解除今日熔断失败",
        description: err instanceof Error ? err.message : "请稍后重试",
      });
    } finally {
      setResumingBudget(false);
    }
  };

  const handleSyncModels = async () => {
    setSyncingPricing(true);
    try {
      const res = await syncUsagePricing(true);
      const recalcMsg =
        res.recalculated_count && res.recalculated_count > 0
          ? `，并补算 ${res.recalculated_count} 条未计费记录`
          : "";
      notify.success(`已完成已配置模型单价同步${recalcMsg}`);
      await onMutated();
    } catch (err) {
      notify.error({
        title: "同步单价失败",
        description: err instanceof Error ? err.message : "请确认网络可达 models.dev",
      });
    } finally {
      setSyncingPricing(false);
    }
  };

  const handleUpdateRule = (
    rowId: number,
    field: keyof ModelPricingRule,
    rawVal: string,
  ) => {
    setPricingDirty(true);
    setRuleRows((prev) =>
      prev.map((entry) => {
        if (entry.rowId !== rowId) return entry;
        if (field === "provider" || field === "model" || field === "display_name") {
          return { ...entry, rule: { ...entry.rule, [field]: rawVal } };
        }
        const num = Number(rawVal);
        return {
          ...entry,
          rule: { ...entry.rule, [field]: Number.isFinite(num) && num >= 0 ? num : 0 },
        };
      }),
    );
  };

  const handleAddRule = () => {
    setPricingDirty(true);
    setRuleRows((prev) => [
      ...prev,
      {
        rowId: nextRowIdRef.current++,
        rule: {
          provider: "openai_compat",
          model: "",
          display_name: "",
          input_per_1m_usd: 0,
          cached_input_per_1m_usd: 0,
          audio_input_per_1m_usd: 0,
          output_per_1m_usd: 0,
          audio_per_hour_usd: 0,
        },
      },
    ]);
  };

  const handleDeleteRule = (rowId: number) => {
    setPricingDirty(true);
    setRuleRows((prev) => prev.filter((entry) => entry.rowId !== rowId));
  };

  const handleSavePricing = async () => {
    const parsedRate = Number(fxRateInput);
    if (!Number.isFinite(parsedRate) || parsedRate <= 0 || parsedRate > 1000) {
      notify.error("汇率必须为 0 到 1000 之间的有效数字");
      return;
    }
    const cleaned = ruleRows
      .map((entry) => entry.rule)
      .filter((r) => (r.provider ?? "").trim() !== "" || r.model.trim() !== "")
      .map((r) => {
        const prov = (r.provider ?? "").trim().toLowerCase();
        return {
          provider: prov,
          model: r.model.trim() || "*",
          display_name: (r.display_name ?? "").trim(),
          input_per_1m_usd: Math.max(0, Number(r.input_per_1m_usd) || 0),
          cached_input_per_1m_usd: Math.max(0, Number(r.cached_input_per_1m_usd) || 0),
          audio_input_per_1m_usd: Math.max(0, Number(r.audio_input_per_1m_usd) || 0),
          output_per_1m_usd: Math.max(0, Number(r.output_per_1m_usd) || 0),
          reasoning_per_1m_usd: Math.max(0, Number(r.reasoning_per_1m_usd) || 0),
          audio_per_hour_usd: Math.max(0, Number(r.audio_per_hour_usd) || 0),
          free: Boolean(r.free) || prov === "local_infer",
        };
      });

    setSavingPricing(true);
    try {
      const saved = await updateUsagePricing({
        usd_to_cny: parsedRate,
        display_currency: defaultCurrency,
        models: cleaned,
        recalculate_unpriced: recalcOnSave,
      });
      setPricingDirty(false);
      notify.success(
        saved.recalculated_count && saved.recalculated_count > 0
          ? `自定义单价已保存，并补算 ${saved.recalculated_count} 条未计费记录`
          : "自定义单价与汇率已保存",
      );
      await onMutated();
    } catch (err) {
      notify.error({
        title: "保存自定义单价失败",
        description: err instanceof Error ? err.message : "请检查是否存在重复规则",
      });
    } finally {
      setSavingPricing(false);
    }
  };

  const handleRecalculate = async (scope: "unpriced" | "all") => {
    setRecalculating(true);
    try {
      const res = await recalculateUsageCosts(scope);
      if (scope === "unpriced") {
        notify.success(
          res.updated > 0
            ? `已补算 ${res.updated} 条未计费记录（变化 ${formatCost(Math.abs(res.delta_usd), currency, rate)}）`
            : "当前没有需要补算的未计费记录",
        );
      } else {
        notify.success(
          `已按最新单价重算全部历史（扫描 ${res.scanned} 条，更新 ${res.updated} 条）`,
        );
      }
      await onMutated();
    } catch (err) {
      notify.error({
        title: "重算历史费用失败",
        description: err instanceof Error ? err.message : "请稍后重试",
      });
    } finally {
      setRecalculating(false);
      setConfirmRecalcAllOpen(false);
    }
  };

  return (
    <>
      <Drawer
        open={open}
        onOpenChange={onOpenChange}
        side={isMobile ? "bottom" : "right"}
        title="单价与预算管理"
        description="管理每日软上限熔断、已配置模型单价同步与自定义覆盖规则。"
      >
        <div className="usage-drawer-sections" data-testid="pricing-budget-drawer">
          {/* Section 1: Daily Budget Soft Limit */}
          <section className="usage-drawer-section">
            <div className="usage-drawer-sec-head">
              <h3 className="usage-drawer-sec-title">每日预算软上限与熔断保护</h3>
              <Badge tone={badgeTone}>{badgeText}</Badge>
            </div>

            <BudgetMeters budget={budget} currency={currency} rate={rate} />

            <div className="usage-drawer-field-grid">
              <div className="usage-drawer-field">
                <label className="usage-drawer-label" htmlFor="drawer-budget-cost">
                  每日费用上限 (USD)
                </label>
                <input
                  id="drawer-budget-cost"
                  className="usage-drawer-input font-mono-code"
                  type="number"
                  step="0.5"
                  min="0"
                  value={costLimitInput}
                  onChange={(e) => {
                    setCostLimitInput(e.target.value);
                    setBudgetDirty(true);
                    setBudgetValidationError("");
                  }}
                />
                <span className="usage-panel-hint tabular-nums">
                  {parsedCostLimit === null ? (
                    <span className="usage-text-err">请输入大于等于 0 的有效数字</span>
                  ) : parsedCostLimit > 0 ? (
                    `约合 ¥${(parsedCostLimit * rate).toFixed(2)} / 日（0 为不限）`
                  ) : (
                    "设为 0 表示不限制每日费用"
                  )}
                </span>
              </div>

              <div className="usage-drawer-field">
                <label className="usage-drawer-label" htmlFor="drawer-budget-asr">
                  每日云端 ASR (分钟)
                </label>
                <input
                  id="drawer-budget-asr"
                  className="usage-drawer-input font-mono-code"
                  type="number"
                  step="10"
                  min="0"
                  value={asrLimitInput}
                  onChange={(e) => {
                    setAsrLimitInput(e.target.value);
                    setBudgetDirty(true);
                    setBudgetValidationError("");
                  }}
                />
                <span className="usage-panel-hint tabular-nums">
                  {parsedAsrLimit === null ? (
                    <span className="usage-text-err">请输入大于等于 0 的有效数字</span>
                  ) : parsedAsrLimit > 0 ? (
                    `约合 ${(parsedAsrLimit / 60).toFixed(1)} 小时 / 日`
                  ) : (
                    "设为 0 表示不限制云端转写时长"
                  )}
                </span>
              </div>
            </div>

            {budgetValidationError ? (
              <p
                className="usage-panel-hint usage-text-err"
                role="alert"
                data-testid="budget-validation-error"
              >
                {budgetValidationError}
              </p>
            ) : null}

            <div className="usage-drawer-actions">
              <Button
                variant="primary"
                size="sm"
                disabled={savingBudget}
                onClick={() => void handleSaveBudget(false)}
                data-testid="drawer-save-budget-btn"
              >
                {savingBudget ? "保存中…" : "保存预算阈值"}
              </Button>
              {budget.tripped ? (
                <Button
                  variant="danger"
                  size="sm"
                  disabled={resumingBudget}
                  onClick={() => void handleResumeBudget()}
                  data-testid="drawer-resume-budget-btn"
                >
                  {resumingBudget ? "解除中…" : "临时解除今日熔断"}
                </Button>
              ) : null}
              {budget.override_active ? (
                <Button
                  variant="secondary"
                  size="sm"
                  disabled={savingBudget}
                  onClick={() => void handleSaveBudget(true)}
                >
                  恢复今日限制
                </Button>
              ) : null}
            </div>
          </section>

          {/* Section 2: Sync Configured Models Pricing (NEVER show global catalog model count) */}
          <section className="usage-drawer-section">
            <div className="usage-drawer-sec-head">
              <h3 className="usage-drawer-sec-title">已配置模型单价同步</h3>
              <span className="usage-source-tag tabular-nums">
                {totalConfigured > 0
                  ? `${matchedConfigured}/${totalConfigured} 已匹配`
                  : "尚无云端模型"}
              </span>
            </div>
            <p className="usage-panel-hint">
              上次核对：
              {formatShortTimestamp(
                report.pricing.catalog.last_checked_at || report.pricing.catalog.synced_at,
              )}
              。从 models.dev 拉取并核对当前已配置及已调用云端模型的单价。
            </p>
            <div className="usage-drawer-actions">
              <Button
                variant="secondary"
                size="sm"
                disabled={syncingPricing}
                onClick={() => void handleSyncModels()}
                data-testid="drawer-sync-pricing-btn"
              >
                <RefreshCw size={13} aria-hidden="true" />
                <span>{syncingPricing ? "同步中…" : "同步已配置模型单价并补算"}</span>
              </Button>
            </div>
          </section>

          {/* Section 3: Custom Pricing Override Table */}
          <section className="usage-drawer-section">
            <div className="usage-drawer-sec-head">
              <h3 className="usage-drawer-sec-title">自定义单价覆盖表</h3>
              <Button variant="ghost" size="sm" onClick={handleAddRule}>
                <Plus size={12} aria-hidden="true" />
                <span>新增覆盖</span>
              </Button>
            </div>

            <div className="usage-drawer-field-grid">
              <div className="usage-drawer-field">
                <label className="usage-drawer-label" htmlFor="drawer-fx-rate">
                  汇率 (1 USD → CNY)
                </label>
                <input
                  id="drawer-fx-rate"
                  className="usage-drawer-input font-mono-code"
                  type="number"
                  step="0.05"
                  min="0.1"
                  value={fxRateInput}
                  onChange={(e) => {
                    setFxRateInput(e.target.value);
                    setPricingDirty(true);
                  }}
                />
              </div>

              <div className="usage-drawer-field">
                <label className="usage-drawer-label" htmlFor="drawer-def-cur">
                  默认展示币种
                </label>
                <select
                  id="drawer-def-cur"
                  className="usage-drawer-select"
                  value={defaultCurrency}
                  onChange={(e) => {
                    setDefaultCurrency(e.target.value === "USD" ? "USD" : "CNY");
                    setPricingDirty(true);
                  }}
                >
                  <option value="CNY">人民币 (CNY ¥)</option>
                  <option value="USD">美元 (USD $)</option>
                </select>
              </div>
            </div>

            <div className="usage-table-scroll heard-scroll">
              <table className="usage-pricing-table">
                <thead>
                  <tr>
                    <th>提供商</th>
                    <th>模型</th>
                    <th>输入 $/1M</th>
                    <th>输出 $/1M</th>
                    <th>音频 $/h</th>
                    <th />
                  </tr>
                </thead>
                <tbody>
                  {ruleRows.map(({ rowId, rule: r }, idx) => {
                    const hl = ruleMatchesTarget(r, highlightModel, highlightProvider);
                    return (
                      <tr key={rowId} data-highlighted={hl ? "true" : "false"}>
                        <td>
                          <input
                            type="text"
                            aria-label={`第 ${idx + 1} 行提供商`}
                            className="usage-pricing-input usage-pricing-input-wide font-mono-code"
                            value={r.provider ?? ""}
                            onChange={(e) => handleUpdateRule(rowId, "provider", e.target.value)}
                          />
                        </td>
                        <td>
                          <input
                            type="text"
                            aria-label={`第 ${idx + 1} 行模型`}
                            className="usage-pricing-input usage-pricing-input-wide font-mono-code"
                            value={r.model}
                            onChange={(e) => handleUpdateRule(rowId, "model", e.target.value)}
                          />
                        </td>
                        <td>
                          <input
                            type="number"
                            step="any"
                            min="0"
                            aria-label={`第 ${idx + 1} 行输入单价`}
                            className="usage-pricing-input font-mono-code"
                            value={r.input_per_1m_usd}
                            onChange={(e) =>
                              handleUpdateRule(rowId, "input_per_1m_usd", e.target.value)
                            }
                          />
                        </td>
                        <td>
                          <input
                            type="number"
                            step="any"
                            min="0"
                            aria-label={`第 ${idx + 1} 行输出单价`}
                            className="usage-pricing-input font-mono-code"
                            value={r.output_per_1m_usd}
                            onChange={(e) =>
                              handleUpdateRule(rowId, "output_per_1m_usd", e.target.value)
                            }
                          />
                        </td>
                        <td>
                          <input
                            type="number"
                            step="any"
                            min="0"
                            aria-label={`第 ${idx + 1} 行音频单价`}
                            className="usage-pricing-input font-mono-code"
                            value={r.audio_per_hour_usd}
                            onChange={(e) =>
                              handleUpdateRule(rowId, "audio_per_hour_usd", e.target.value)
                            }
                          />
                        </td>
                        <td>
                          <Button
                            variant="ghost"
                            size="sm"
                            aria-label="删除单价规则"
                            onClick={() => handleDeleteRule(rowId)}
                          >
                            <Trash2 size={12} aria-hidden="true" />
                          </Button>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>

            <div className="usage-drawer-actions-end">
              <label className="usage-checkbox-row">
                <input
                  type="checkbox"
                  checked={recalcOnSave}
                  onChange={(e) => setRecalcOnSave(e.target.checked)}
                />
                <span>保存后自动补算未计费记录</span>
              </label>

              <Button
                variant="primary"
                size="sm"
                disabled={savingPricing}
                onClick={() => void handleSavePricing()}
                data-testid="drawer-save-pricing-btn"
              >
                {savingPricing ? "保存中…" : "保存自定义单价"}
              </Button>
            </div>
          </section>

          {/* Section 4: Historical Cost Recalculation */}
          <section className="usage-drawer-section">
            <div className="usage-drawer-sec-head">
              <h3 className="usage-drawer-sec-title">历史账单重算</h3>
            </div>
            <p className="usage-panel-hint">
              「仅补算未计费记录」只更新当前费用为 0
              的云端历史；「重算全部历史」会用最新单价覆盖全部历史计费快照。
            </p>
            <div className="usage-drawer-actions">
              <Button
                variant="secondary"
                size="sm"
                disabled={recalculating}
                onClick={() => void handleRecalculate("unpriced")}
                data-testid="recalc-unpriced-btn"
              >
                仅补算未计费记录
              </Button>
              <Button
                variant="danger"
                size="sm"
                disabled={recalculating}
                onClick={() => setConfirmRecalcAllOpen(true)}
                data-testid="recalc-all-trigger-btn"
              >
                重算全部历史…
              </Button>
            </div>
          </section>
        </div>
      </Drawer>

      <ConfirmDialog
        open={confirmRecalcAllOpen}
        onOpenChange={setConfirmRecalcAllOpen}
        title="确认重算全部历史费用？"
        description={`此操作将使用当前最新单价表重新计算并覆盖所有历史云端调用的估算费用快照（当前统计区间含 ${report.kpi.total_calls} 条调用），原有历史计费快照将被替换且不可撤销。如果只想补齐未定价模型，请选择「仅补算未计费记录」。`}
        confirmLabel="确认重算全部历史"
        cancelLabel="取消"
        tone="danger"
        onConfirm={() => void handleRecalculate("all")}
        onCancel={() => setConfirmRecalcAllOpen(false)}
      />
    </>
  );
}
