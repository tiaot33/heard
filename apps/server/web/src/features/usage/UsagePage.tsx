import { ArrowUpRight, Check, RefreshCw } from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useShell } from "@/app/shell-context";
import { Badge, Button } from "@/components/ui";
import { useRouter } from "@/lib/router";
import { notify } from "@/lib/toast";
import {
  getOpsUsage,
  getPipelineModelSnapshot,
  resumeUsageBudgetToday,
  syncUsagePricing,
} from "./api";
import { BudgetMeters, PricingBudgetDrawer } from "./PricingBudgetDrawer";
import {
  USAGE_RANGE_OPTIONS,
  buildConfiguredModelChecks,
  formatAudioDurationMinutes,
  formatCompactNumber,
  formatCost,
  formatEventTime,
  formatLatencyMs,
  formatStageLabel,
  formatStatusLabel,
  usageRangeTitle,
  type BreakdownTab,
  type ChartMetric,
  type LedgerTab,
  type ModelPricingRule,
  type OpsUsageReport,
  type PipelineModelConfigSnapshot,
  type SlowestScope,
  type UsageCurrency,
  type UsageRange,
} from "./types";
import { UsageChart } from "./UsageChart";
import "./usage.css";

function CostMicroBarSvg({ pct }: { pct: number }) {
  const clamped = Math.max(6, Math.min(100, Math.round(pct)));
  return (
    <svg
      className="usage-cost-bar-svg"
      viewBox="0 0 100 3"
      preserveAspectRatio="none"
      aria-hidden="true"
    >
      <rect x="0" y="0" width="100" height="3" rx="1.5" fill="#f5f5f7" />
      <rect x="0" y="0" width={clamped} height="3" rx="1.5" fill="#111318" />
    </svg>
  );
}

export function UsagePage() {
  const { refreshCapabilities } = useShell();
  const { navigate } = useRouter();

  const [range, setRange] = useState<UsageRange>("7d");
  const [currency, setCurrency] = useState<UsageCurrency>("CNY");
  const [currencyExplicit, setCurrencyExplicit] = useState(false);
  const [metric, setMetric] = useState<ChartMetric>("cost");
  const [breakdownTab, setBreakdownTab] = useState<BreakdownTab>("model");
  const [ledgerTab, setLedgerTab] = useState<LedgerTab>("cloud");
  const [slowestScope, setSlowestScope] = useState<SlowestScope>("cloud");

  const [report, setReport] = useState<OpsUsageReport | null>(null);
  const [pipelineSnap, setPipelineSnap] = useState<PipelineModelConfigSnapshot | null>(null);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [syncingQuick, setSyncingQuick] = useState(false);
  const [resumingQuick, setResumingQuick] = useState(false);

  const [drawerOpen, setDrawerOpen] = useState(false);
  const [highlightModel, setHighlightModel] = useState("");
  const [highlightProvider, setHighlightProvider] = useState("");
  const [prefillRule, setPrefillRule] = useState<ModelPricingRule | null>(null);

  const rangeRef = useRef<UsageRange>(range);
  rangeRef.current = range;
  const activeControllerRef = useRef<AbortController | null>(null);
  const reqSeqRef = useRef(0);

  const loadData = useCallback(
    async (targetRange: UsageRange) => {
      activeControllerRef.current?.abort();
      const controller = new AbortController();
      activeControllerRef.current = controller;
      const seq = ++reqSeqRef.current;

      setLoading(true);
      setLoadError("");
      try {
        const [usageData, pipeData] = await Promise.all([
          getOpsUsage(targetRange, controller.signal),
          getPipelineModelSnapshot(controller.signal),
        ]);
        if (controller.signal.aborted || seq !== reqSeqRef.current) return;
        setReport(usageData);
        setPipelineSnap(pipeData);
        if (!currencyExplicit && usageData.currency) {
          setCurrency(usageData.currency === "USD" ? "USD" : "CNY");
        }
      } catch (err) {
        if (
          (err instanceof DOMException && err.name === "AbortError") ||
          seq !== reqSeqRef.current
        ) {
          return;
        }
        setLoadError(err instanceof Error ? err.message : "加载费用与用量数据失败");
      } finally {
        if (!controller.signal.aborted && seq === reqSeqRef.current) {
          setLoading(false);
        }
      }
    },
    [currencyExplicit],
  );

  useEffect(() => {
    void loadData(range);
    return () => {
      activeControllerRef.current?.abort();
    };
  }, [range, loadData]);

  const handleMutated = useCallback(async () => {
    await Promise.all([loadData(rangeRef.current), refreshCapabilities()]);
  }, [loadData, refreshCapabilities]);

  const configuredChecks = useMemo(
    () => buildConfiguredModelChecks(report, pipelineSnap),
    [report, pipelineSnap],
  );

  const duplicateModelNames = useMemo(() => {
    const counts = new Map<string, number>();
    for (const item of configuredChecks) {
      const key = item.model.trim().toLowerCase();
      counts.set(key, (counts.get(key) ?? 0) + 1);
    }
    return counts;
  }, [configuredChecks]);

  const openFixModelDrawer = useCallback(
    (modelName: string, providerName?: string) => {
      const normProv = (providerName ?? "").trim().toLowerCase();
      const normMod = modelName.trim().toLowerCase();
      const unpriced = report?.unpriced_models?.find(
        (u) =>
          u.model.trim().toLowerCase() === normMod &&
          (!normProv || u.provider.trim().toLowerCase() === normProv),
      );
      const resolvedProv = normProv || unpriced?.provider || "openai_compat";
      setHighlightModel(modelName);
      setHighlightProvider(resolvedProv);
      setPrefillRule(
        unpriced?.suggested_rule
          ? { ...unpriced.suggested_rule, provider: resolvedProv }
          : {
              provider: resolvedProv,
              model: modelName,
              display_name: modelName,
              input_per_1m_usd: 0,
              cached_input_per_1m_usd: 0,
              audio_input_per_1m_usd: 0,
              output_per_1m_usd: 0,
              audio_per_hour_usd: 0,
            },
      );
      setDrawerOpen(true);
    },
    [report],
  );

  const handleQuickSyncModels = async () => {
    if (syncingQuick) return;
    setSyncingQuick(true);
    try {
      const res = await syncUsagePricing(true);
      const recalcSuffix =
        res.recalculated_count && res.recalculated_count > 0
          ? `，并补算 ${res.recalculated_count} 条未计费记录`
          : "";
      notify.success(`已完成已配置模型单价同步${recalcSuffix}`);
      await handleMutated();
    } catch (err) {
      notify.error({
        title: "同步单价失败",
        description: err instanceof Error ? err.message : "请确认网络可达 models.dev",
      });
    } finally {
      setSyncingQuick(false);
    }
  };

  const handleQuickResumeBudget = async () => {
    if (resumingQuick) return;
    setResumingQuick(true);
    try {
      const st = await resumeUsageBudgetToday();
      notify.success(
        st.woken_jobs && st.woken_jobs > 0
          ? `已临时解除今日熔断，唤醒 ${st.woken_jobs} 条任务，次日零点自动恢复限额`
          : "已临时解除今日熔断，次日零点自动恢复限额",
      );
      await handleMutated();
    } catch (err) {
      notify.error({
        title: "临时解除熔断失败",
        description: err instanceof Error ? err.message : "请稍后重试",
      });
    } finally {
      setResumingQuick(false);
    }
  };

  const handleJumpSession = (sessionId?: string) => {
    if (!sessionId) return;
    void navigate({ route: "sessions", sessionId });
  };

  if (loading && !report) {
    return (
      <div className="usage-b-wrap" aria-busy="true">
        <div className="usage-page-head">
          <div>
            <h1 className="usage-page-title">费用与用量</h1>
            <p className="usage-page-desc">正在加载云端账单、Token 消耗与本地推理统计…</p>
          </div>
        </div>
        <div className="usage-section-card">
          <div className="usage-empty-state">正在读取统计报表…</div>
        </div>
      </div>
    );
  }

  if (loadError && !report) {
    return (
      <div className="usage-b-wrap">
        <div className="usage-page-head">
          <div>
            <h1 className="usage-page-title">费用与用量</h1>
            <p className="usage-page-desc">云端账单、Token 消耗与本地推理卸载总览。</p>
          </div>
        </div>
        <div className="usage-error-box" role="alert">
          <span>加载费用与用量失败：{loadError}</span>
          <Button variant="secondary" size="sm" onClick={() => void loadData(range)}>
            <RefreshCw size={13} aria-hidden="true" />
            <span>重试</span>
          </Button>
        </div>
      </div>
    );
  }

  if (!report) return null;

  const rate = report.usd_to_cny || 7.2;
  const rangeTitle = usageRangeTitle(range);
  const cloudKpi = report.cloud_kpi;
  const localKpi = report.local_kpi;
  const budget = report.budget;

  const successPct =
    cloudKpi.calls > 0 ? `${(cloudKpi.success_rate * 100).toFixed(1)}%` : "—";
  const localMinutes = Math.round(localKpi.audio_duration_ms / 60_000);

  const matchedCount = configuredChecks.filter((c) => c.status === "matched").length;
  const unpricedCount = configuredChecks.filter((c) => c.status === "unpriced").length;
  const unverifiedCount = configuredChecks.filter((c) => c.status === "unverified").length;
  const pendingSummaryParts: string[] = [];
  if (unpricedCount > 0) pendingSummaryParts.push(`${unpricedCount} 待补填`);
  if (unverifiedCount > 0) pendingSummaryParts.push(`${unverifiedCount} 待核对`);

  const budgetBadgeTone = budget.tripped
    ? "danger"
    : budget.override_active
      ? "warn"
      : budget.daily_cost_limit_usd > 0 || budget.daily_cloud_asr_minutes > 0
        ? "ok"
        : "neutral";
  const budgetBadgeText = budget.tripped
    ? "今日已熔断"
    : budget.override_active
      ? "今日已放行"
      : budget.daily_cost_limit_usd > 0 || budget.daily_cloud_asr_minutes > 0
        ? "护栏运行中"
        : "未设限额";

  const breakdownRows = breakdownTab === "model" ? report.by_model : report.by_stage;
  const maxBreakdownCost = Math.max(
    ...breakdownRows.map((r) => r.estimated_cost_usd || 0),
    0.01,
  );

  const slowestRows =
    slowestScope === "cloud"
      ? report.cloud_slowest_calls
      : slowestScope === "local"
        ? report.slowest_calls.filter(
            (ev) => (ev.provider ?? "").toLowerCase() === "local_infer",
          )
        : report.slowest_calls;

  return (
    <div className="usage-b-wrap" data-testid="usage-page">
      {/* Header + Global Range & Currency Controls */}
      <div className="usage-page-head">
        <div>
          <h1 className="usage-page-title">费用与用量</h1>
          <p className="usage-page-desc">云端账单、Token 消耗与本地推理卸载总览。</p>
        </div>

        <div className="usage-controls">
          <div className="usage-seg-control" role="tablist" aria-label="统计区间">
            {USAGE_RANGE_OPTIONS.map((opt) => {
              const active = range === opt.id;
              return (
                <button
                  key={opt.id}
                  type="button"
                  role="tab"
                  aria-selected={active}
                  data-active={active ? "true" : "false"}
                  onClick={() => setRange(opt.id)}
                  className="usage-seg-btn"
                >
                  {opt.label}
                </button>
              );
            })}
          </div>

          <div className="usage-seg-control" role="tablist" aria-label="展示币种">
            {(["CNY", "USD"] as const).map((cur) => {
              const active = currency === cur;
              return (
                <button
                  key={cur}
                  type="button"
                  role="tab"
                  aria-selected={active}
                  data-active={active ? "true" : "false"}
                  onClick={() => {
                    setCurrency(cur);
                    setCurrencyExplicit(true);
                  }}
                  className="usage-seg-btn"
                >
                  {cur === "CNY" ? "CNY ¥" : "USD $"}
                </button>
              );
            })}
          </div>

          <Button
            variant="secondary"
            size="sm"
            className="usage-mobile-drawer-btn"
            onClick={() => {
              setHighlightModel("");
              setHighlightProvider("");
              setPrefillRule(null);
              setDrawerOpen(true);
            }}
          >
            <span
              className="usage-dot"
              data-tone={budget.tripped ? "danger" : "ok"}
            />
            <span>{budget.tripped ? "预算已熔断 · 管理" : "单价与预算"}</span>
          </Button>
        </div>
      </div>

      {/* TOP SECTION: Asymmetric 2-Column Aligned Grid */}
      <div className="usage-top-grid">
        {/* Top-Left: 4 Restrained KPI Cards + Interactive SVG Trend Chart */}
        <div className="usage-top-left">
          <div className="usage-kpi-grid" data-testid="usage-kpi-grid">
            <div className="usage-kpi-card">
              <div className="usage-kpi-label">云端估算费用（{rangeTitle}）</div>
              <div className="usage-kpi-val" data-testid="kpi-cloud-cost">
                {formatCost(cloudKpi.range_cost_usd, currency, rate)}
              </div>
              <div className="usage-kpi-sub">
                今日 {formatCost(cloudKpi.today_cost_usd, currency, rate)} · 近 30 天{" "}
                {formatCost(cloudKpi.month_cost_usd, currency, rate)}
              </div>
            </div>

            <div className="usage-kpi-card">
              <div className="usage-kpi-label">云端 Token 消耗</div>
              <div className="usage-kpi-val" data-testid="kpi-cloud-tokens">
                {formatCompactNumber(cloudKpi.total_tokens)}
              </div>
              <div className="usage-kpi-sub">
                文本入 {formatCompactNumber(cloudKpi.input_tokens)} · 音频入{" "}
                {formatCompactNumber(cloudKpi.audio_input_tokens)} · 缓存{" "}
                {formatCompactNumber(cloudKpi.cached_tokens)} · 出{" "}
                {formatCompactNumber(cloudKpi.output_tokens)}
              </div>
            </div>

            <div className="usage-kpi-card">
              <div className="usage-kpi-label">云端调用与健康</div>
              <div className="usage-kpi-val">
                {cloudKpi.calls}
                <span className="usage-kpi-unit">次</span>
              </div>
              <div className="usage-kpi-sub">
                {successPct} 成功 · 均耗 {formatLatencyMs(cloudKpi.avg_latency_ms)}
                {cloudKpi.error_calls > 0 ? ` · ${cloudKpi.error_calls} 失败` : ""}
              </div>
            </div>

            <div className="usage-kpi-card">
              <div className="usage-kpi-label">本地免费卸载</div>
              <div className="usage-kpi-val">
                {localMinutes}
                <span className="usage-kpi-unit">分钟</span>
              </div>
              <div className="usage-kpi-sub">
                local-infer {localKpi.calls} 次 · 均耗 {formatLatencyMs(localKpi.avg_latency_ms)} ·
                零云端费
              </div>
            </div>
          </div>

          <UsageChart
            daily={report.daily}
            rangeTitle={rangeTitle}
            currency={currency}
            rate={rate}
            metric={metric}
            onMetricChange={setMetric}
          />
        </div>

        {/* Top-Right (Aligned bottom edge): Daily Budget Soft-Limit + Configured Model Prices */}
        <aside className="usage-b-aside" aria-label="每日预算与已配置模型单价">
          <div className="usage-panel-card" data-testid="usage-budget-card">
            <div className="usage-panel-head">
              <h3 className="usage-panel-title">每日预算软上限</h3>
              <Badge tone={budgetBadgeTone}>{budgetBadgeText}</Badge>
            </div>

            <BudgetMeters budget={budget} currency={currency} rate={rate} />

            <p className="usage-panel-hint">
              超限仅暂停云端作业，本地录音与 local-infer 不受影响。
            </p>

            <div className="usage-panel-actions">
              {budget.tripped ? (
                <Button
                  variant="danger"
                  size="sm"
                  className="usage-btn-grow"
                  disabled={resumingQuick}
                  onClick={() => void handleQuickResumeBudget()}
                  data-testid="aside-resume-budget-btn"
                >
                  {resumingQuick ? "解除中…" : "临时解除今日熔断"}
                </Button>
              ) : null}
              <Button
                variant="secondary"
                size="sm"
                className="usage-btn-grow"
                onClick={() => {
                  setHighlightModel("");
                  setHighlightProvider("");
                  setPrefillRule(null);
                  setDrawerOpen(true);
                }}
                data-testid="open-budget-drawer-btn"
              >
                调整阈值与单价
              </Button>
            </div>
          </div>

          <div
            className="usage-panel-card usage-panel-card-grow"
            data-testid="configured-model-pricing-card"
          >
            <div className="usage-panel-head">
              <h3 className="usage-panel-title">已配置模型单价</h3>
              <span className="usage-source-tag tabular-nums" data-testid="configured-model-summary">
                {configuredChecks.length === 0
                  ? "尚无云端模型"
                  : pendingSummaryParts.length > 0
                    ? `${matchedCount}/${configuredChecks.length} · ${pendingSummaryParts.join(" · ")}`
                    : `${matchedCount}/${configuredChecks.length} 已匹配`}
              </span>
            </div>

            {configuredChecks.length > 0 ? (
              <div className="usage-model-check-list">
                {configuredChecks.map((item) => {
                  const hasDup =
                    (duplicateModelNames.get(item.model.trim().toLowerCase()) ?? 0) > 1;
                  const displayName = hasDup ? `${item.model} (${item.provider})` : item.model;
                  return (
                    <div key={`${item.provider}-${item.model}`} className="usage-model-check-row">
                      <span className="usage-model-check-name" title={`${item.provider} / ${item.model}`}>
                        {displayName}
                      </span>
                      {item.status === "matched" ? (
                        <span className="usage-model-check-ok">
                          <Check size={12} aria-hidden="true" />
                          <span>已匹配</span>
                        </span>
                      ) : item.status === "unpriced" ? (
                        <button
                          type="button"
                          className="usage-model-check-warn-btn"
                          onClick={() => openFixModelDrawer(item.model, item.provider)}
                        >
                          待补填
                        </button>
                      ) : (
                        <button
                          type="button"
                          className="usage-model-check-warn-btn"
                          onClick={() => openFixModelDrawer(item.model, item.provider)}
                        >
                          待核对
                        </button>
                      )}
                    </div>
                  );
                })}
              </div>
            ) : (
              <p className="usage-panel-hint">
                暂未检测到已配置或已调用的云端模型。前往方案配置或首次调用后将自动核对单价。
              </p>
            )}

            <p className="usage-panel-hint tabular-nums">
              1 USD = {rate.toFixed(2)} CNY · 仅核对已配置与已调用模型
            </p>

            <div className="usage-panel-actions-bottom">
              <Button
                variant="primary"
                size="sm"
                className="usage-btn-grow"
                disabled={syncingQuick}
                onClick={() => void handleQuickSyncModels()}
                data-testid="aside-sync-models-btn"
              >
                {syncingQuick ? "同步中…" : "同步已配置模型单价"}
              </Button>
              <Button
                variant="secondary"
                size="sm"
                onClick={() => {
                  setHighlightModel("");
                  setHighlightProvider("");
                  setPrefillRule(null);
                  setDrawerOpen(true);
                }}
              >
                单价表
              </Button>
            </div>
          </div>
        </aside>
      </div>

      {/* BOTTOM SECTION (100% FULL WIDTH): Breakdown Table */}
      <section className="usage-section-card" aria-label="消耗拆解" data-testid="usage-breakdown-card">
        <div className="usage-section-head">
          <h2 className="usage-section-title">
            消耗拆解
            <span className="usage-section-sub">
              {breakdownTab === "model"
                ? `${report.by_model.length} 个模型`
                : `${report.by_stage.length} 个处理阶段`}
            </span>
          </h2>

          <div className="usage-seg-control" role="tablist" aria-label="拆解维度">
            <button
              type="button"
              role="tab"
              aria-selected={breakdownTab === "model"}
              data-active={breakdownTab === "model" ? "true" : "false"}
              onClick={() => setBreakdownTab("model")}
              className="usage-seg-btn"
            >
              按模型拆解
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={breakdownTab === "stage"}
              data-active={breakdownTab === "stage" ? "true" : "false"}
              onClick={() => setBreakdownTab("stage")}
              className="usage-seg-btn"
            >
              按处理阶段拆解
            </button>
          </div>
        </div>

        <div className="usage-table-scroll heard-scroll">
          {breakdownRows.length === 0 ? (
            <div className="usage-empty-state">当前时间范围内暂无消耗记录</div>
          ) : (
            <table className="usage-data-table">
              <thead>
                <tr>
                  <th>{breakdownTab === "model" ? "模型与来源" : "处理阶段"}</th>
                  <th className="num">调用</th>
                  <th className="num">输入 Token</th>
                  <th className="num">输出 Token</th>
                  <th className="num">音频时长</th>
                  <th className="num">平均耗时</th>
                  <th className="num">错误率</th>
                  <th className="num">估算费用</th>
                </tr>
              </thead>
              <tbody>
                {breakdownRows.map((row, idx) => {
                  const totalIn = (row.input_tokens || 0) + (row.audio_input_tokens || 0);
                  const inSubParts: string[] = [];
                  if (row.audio_input_tokens > 0) {
                    inSubParts.push(`音频 ${formatCompactNumber(row.audio_input_tokens)}`);
                  }
                  if (row.cached_tokens > 0) {
                    inSubParts.push(`缓存 ${formatCompactNumber(row.cached_tokens)}`);
                  }
                  const totalOut = (row.output_tokens || 0) + (row.reasoning_tokens || 0);
                  const isLocal = Boolean(row.is_local);
                  const isUnpriced =
                    breakdownTab === "model" && !isLocal && row.pricing_status === "unpriced";
                  const costPct =
                    maxBreakdownCost > 0
                      ? (row.estimated_cost_usd / maxBreakdownCost) * 100
                      : 0;

                  const stageScope =
                    (row.cloud_calls ?? 0) > 0 && (row.local_calls ?? 0) > 0
                      ? "云端 + 本地"
                      : isLocal
                        ? "本地"
                        : "云端";

                  return (
                    <tr
                      key={
                        breakdownTab === "model"
                          ? `${row.provider ?? ""}-${row.model ?? ""}-${idx}`
                          : `${row.stage ?? ""}-${idx}`
                      }
                    >
                      <td>
                        {breakdownTab === "model" ? (
                          <>
                            <span className="usage-cell-main font-mono-code">
                              {row.model || "未知模型"}
                            </span>
                            <span className="usage-cell-sub">
                              {isLocal
                                ? "本地免费 · local_infer"
                                : `云端 · ${row.provider || "unknown"}`}
                            </span>
                          </>
                        ) : (
                          <>
                            <span className="usage-cell-main">
                              {formatStageLabel(row.stage)}
                            </span>
                            <span className="usage-cell-sub">{stageScope}</span>
                          </>
                        )}
                      </td>
                      <td className="num">{row.calls}</td>
                      <td className="num">
                        {totalIn > 0 ? (
                          <>
                            <span>{formatCompactNumber(totalIn)}</span>
                            {inSubParts.length > 0 ? (
                              <span className="usage-cell-sub">{inSubParts.join(" · ")}</span>
                            ) : null}
                          </>
                        ) : (
                          "—"
                        )}
                      </td>
                      <td className="num">
                        {totalOut > 0 ? (
                          <>
                            <span>{formatCompactNumber(totalOut)}</span>
                            {row.reasoning_tokens > 0 ? (
                              <span className="usage-cell-sub">
                                思考 {formatCompactNumber(row.reasoning_tokens)}
                              </span>
                            ) : null}
                          </>
                        ) : (
                          "—"
                        )}
                      </td>
                      <td className="num">{formatAudioDurationMinutes(row.audio_duration_ms)}</td>
                      <td className="num">{formatLatencyMs(row.avg_latency_ms)}</td>
                      <td className="num">
                        <span
                          className={
                            row.error_rate > 0 ? "usage-text-err" : "usage-text-secondary"
                          }
                        >
                          {(row.error_rate * 100).toFixed(1)}%
                        </span>
                      </td>
                      {/* Cost column: strictly NO redundant pricing source label (models.dev / 内置单价) */}
                      <td className="num">
                        {isLocal ? (
                          <span className="usage-text-muted">本地免费</span>
                        ) : isUnpriced ? (
                          <div className="usage-cost-stack">
                            <span className="usage-text-warn">未匹配单价</span>
                            <button
                              type="button"
                              className="usage-inline-link"
                              onClick={() =>
                                openFixModelDrawer(row.model || "", row.provider)
                              }
                            >
                              补填单价
                            </button>
                          </div>
                        ) : (
                          <div className="usage-cost-stack">
                            <span className="usage-cost-val">
                              {formatCost(row.estimated_cost_usd, currency, rate)}
                            </span>
                            <CostMicroBarSvg pct={costPct} />
                          </div>
                        )}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          )}
        </div>
      </section>

      {/* BOTTOM SECTION (100% FULL WIDTH): Call Ledger Table */}
      <section className="usage-section-card" aria-label="调用明细" data-testid="usage-ledger-card">
        <div className="usage-section-head">
          <div className="usage-section-head-left">
            <h2 className="usage-section-title">调用明细</h2>
            <div className="usage-seg-control" role="tablist" aria-label="明细分类">
              <button
                type="button"
                role="tab"
                aria-selected={ledgerTab === "cloud"}
                data-active={ledgerTab === "cloud" ? "true" : "false"}
                onClick={() => setLedgerTab("cloud")}
                className="usage-seg-btn"
              >
                最近云端调用
              </button>
              <button
                type="button"
                role="tab"
                aria-selected={ledgerTab === "failures"}
                data-active={ledgerTab === "failures" ? "true" : "false"}
                onClick={() => setLedgerTab("failures")}
                className="usage-seg-btn"
              >
                失败异常 ({report.recent_failures.length})
              </button>
              <button
                type="button"
                role="tab"
                aria-selected={ledgerTab === "slowest"}
                data-active={ledgerTab === "slowest" ? "true" : "false"}
                onClick={() => setLedgerTab("slowest")}
                className="usage-seg-btn"
              >
                高耗时排行
              </button>
            </div>
          </div>

          {ledgerTab === "slowest" ? (
            <div className="usage-seg-control" role="tablist" aria-label="高耗时范围">
              {(
                [
                  { id: "cloud", label: "云端" },
                  { id: "local", label: "本地" },
                  { id: "all", label: "全部" },
                ] as const
              ).map((s) => (
                <button
                  key={s.id}
                  type="button"
                  role="tab"
                  aria-selected={slowestScope === s.id}
                  data-active={slowestScope === s.id ? "true" : "false"}
                  onClick={() => setSlowestScope(s.id)}
                  className="usage-seg-btn"
                >
                  {s.label}
                </button>
              ))}
            </div>
          ) : null}
        </div>

        <div className="usage-table-scroll heard-scroll">
          {ledgerTab === "cloud" ? (
            report.recent_cloud_calls.length === 0 ? (
              <div className="usage-empty-state">当前区间暂无云端调用明细</div>
            ) : (
              <table className="usage-data-table">
                <thead>
                  <tr>
                    <th>时间</th>
                    <th>关联会话</th>
                    <th>阶段与模型</th>
                    <th className="num">Token / 音频</th>
                    <th className="num">耗时</th>
                    <th className="num">估算费用</th>
                  </tr>
                </thead>
                <tbody>
                  {report.recent_cloud_calls.map((ev) => {
                    const totalIn = ev.input_tokens + ev.audio_input_tokens;
                    const totalOut = ev.output_tokens + ev.reasoning_tokens;
                    const volume =
                      ev.audio_duration_ms > 0
                        ? `${(ev.audio_duration_ms / 60_000).toFixed(1)} 分钟`
                        : totalIn > 0 || totalOut > 0
                          ? `${formatCompactNumber(totalIn)} / ${formatCompactNumber(totalOut)}`
                          : "—";
                    const isUnpriced =
                      ev.estimated_cost_usd <= 0 &&
                      ev.status === "ok" &&
                      (ev.provider ?? "").toLowerCase() !== "local_infer";

                    return (
                      <tr key={ev.id}>
                        <td className="tabular-nums usage-text-secondary">
                          {formatEventTime(ev.created_at)}
                        </td>
                        <td>
                          {ev.session_id ? (
                            <button
                              type="button"
                              className="usage-inline-link font-mono-code"
                              onClick={() => handleJumpSession(ev.session_id)}
                            >
                              <span>{ev.session_id}</span>
                              <ArrowUpRight size={12} aria-hidden="true" />
                            </button>
                          ) : (
                            <span className="usage-text-muted">系统任务</span>
                          )}
                        </td>
                        <td>
                          <span className="usage-cell-main">{formatStageLabel(ev.stage)}</span>
                          <span className="usage-cell-sub font-mono-code">{ev.model}</span>
                        </td>
                        <td className="num">{volume}</td>
                        <td className="num">{formatLatencyMs(ev.latency_ms)}</td>
                        <td className="num">
                          {isUnpriced ? (
                            <button
                              type="button"
                              className="usage-inline-link usage-inline-link-warn"
                              onClick={() => openFixModelDrawer(ev.model, ev.provider)}
                            >
                              未定价
                            </button>
                          ) : (
                            <span className="font-mono-code">
                              {formatCost(ev.estimated_cost_usd, currency, rate)}
                            </span>
                          )}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            )
          ) : ledgerTab === "failures" ? (
            report.recent_failures.length === 0 ? (
              <div className="usage-empty-state">当前区间没有失败或异常调用记录</div>
            ) : (
              <table className="usage-data-table">
                <thead>
                  <tr>
                    <th>时间</th>
                    <th>关联会话</th>
                    <th>阶段与模型</th>
                    <th>错误状态</th>
                    <th className="num">耗时</th>
                  </tr>
                </thead>
                <tbody>
                  {report.recent_failures.map((ev) => (
                    <tr key={ev.id}>
                      <td className="tabular-nums usage-text-secondary">
                        {formatEventTime(ev.created_at)}
                      </td>
                      <td>
                        {ev.session_id ? (
                          <button
                            type="button"
                            className="usage-inline-link font-mono-code"
                            onClick={() => handleJumpSession(ev.session_id)}
                          >
                            <span>{ev.session_id}</span>
                            <ArrowUpRight size={12} aria-hidden="true" />
                          </button>
                        ) : (
                          <span className="usage-text-muted">系统任务</span>
                        )}
                      </td>
                      <td>
                        <span className="usage-cell-main">{formatStageLabel(ev.stage)}</span>
                        <span className="usage-cell-sub font-mono-code">{ev.model}</span>
                      </td>
                      <td>
                        <span className="usage-text-err">{formatStatusLabel(ev.status)}</span>
                        {ev.error_code ? (
                          <span className="usage-cell-sub font-mono-code">{ev.error_code}</span>
                        ) : null}
                      </td>
                      <td className="num">{formatLatencyMs(ev.latency_ms)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )
          ) : slowestRows.length === 0 ? (
            <div className="usage-empty-state">当前筛选下暂无调用记录</div>
          ) : (
            <table className="usage-data-table">
              <thead>
                <tr>
                  <th className="num">耗时</th>
                  <th>关联会话</th>
                  <th>阶段与模型</th>
                  <th className="num">规模</th>
                  <th>时间</th>
                </tr>
              </thead>
              <tbody>
                {slowestRows.map((ev) => {
                  const isLocal = (ev.provider ?? "").toLowerCase() === "local_infer";
                  const totalTok =
                    ev.input_tokens +
                    ev.audio_input_tokens +
                    ev.output_tokens +
                    ev.reasoning_tokens;
                  const vol =
                    ev.audio_duration_ms > 0
                      ? `${(ev.audio_duration_ms / 60_000).toFixed(1)} 分钟`
                      : totalTok > 0
                        ? `${formatCompactNumber(totalTok)} tok`
                        : "—";
                  return (
                    <tr key={ev.id}>
                      <td className="num font-mono-code">{formatLatencyMs(ev.latency_ms)}</td>
                      <td>
                        {ev.session_id ? (
                          <button
                            type="button"
                            className="usage-inline-link font-mono-code"
                            onClick={() => handleJumpSession(ev.session_id)}
                          >
                            <span>{ev.session_id}</span>
                            <ArrowUpRight size={12} aria-hidden="true" />
                          </button>
                        ) : (
                          <span className="usage-text-muted">系统任务</span>
                        )}
                      </td>
                      <td>
                        <span className="usage-cell-main">{formatStageLabel(ev.stage)}</span>
                        <span className="usage-cell-sub">
                          {isLocal ? "本地" : "云端"} · {ev.model}
                        </span>
                      </td>
                      <td className="num">{vol}</td>
                      <td className="tabular-nums usage-text-secondary">
                        {formatEventTime(ev.created_at)}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          )}
        </div>
      </section>

      {/* Slide-Over Pricing & Budget Management Drawer */}
      <PricingBudgetDrawer
        open={drawerOpen}
        onOpenChange={(next) => {
          setDrawerOpen(next);
          if (!next) {
            setHighlightModel("");
            setHighlightProvider("");
            setPrefillRule(null);
          }
        }}
        report={report}
        currency={currency}
        configuredChecks={configuredChecks}
        highlightModel={highlightModel}
        highlightProvider={highlightProvider}
        prefillRule={prefillRule}
        onMutated={handleMutated}
      />
    </div>
  );
}
