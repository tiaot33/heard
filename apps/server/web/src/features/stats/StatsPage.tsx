import {
  ArrowRight,
  ArrowUpRight,
  BarChart3,
  Calendar,
  ChevronRight,
  RefreshCw,
  Upload,
} from "lucide-react";
import { useCallback, useEffect, useMemo, useState } from "react";
import { useRegisterRailSlot, useShell } from "@/app/shell-context";
import { Badge, Button } from "@/components/ui";
import {
  DigestsRailSlot,
  formatDuration,
  formatDurationCompact,
  formatKindLabel,
  formatPercent,
  formatTimezoneReadable,
  resolveBrowserTimezone,
} from "@/features/digests";
import { apiRequest, getVoiceStats } from "@/lib/api";
import { useRouter } from "@/lib/router";
import { notify } from "@/lib/toast";
import type { ListSessionsOutput, SessionSummary, VoiceStatsOutput } from "@/lib/types";
import {
  GRANULARITY_OPTIONS,
  type StatsDimensionTab,
  type StatsGranularity,
  buildDimensionRows,
  buildDrilldownTarget,
  buildTrendBuckets,
  formatStatsRange,
  getGranularityLabel,
  parseGranularity,
} from "./helpers";
import "./stats.css";

/**
 * Issue #134 — Voice Stats Dashboard (Option B: Trend Main Chart & Multi-Dimensional Drilldown).
 */
export function StatsPage() {
  const { state, navigate, setQueryParams } = useRouter();
  const { capabilities, pendingDraftsCount, openUploadDrawer } = useShell();

  const granularity: StatsGranularity = parseGranularity(state.query.granularity);
  const requestTimezone = useMemo(() => {
    const serverTz = (capabilities?.timezone ?? "").trim();
    if (serverTz && serverTz.toLowerCase() !== "local") {
      return serverTz;
    }
    return resolveBrowserTimezone();
  }, [capabilities?.timezone]);
  const [dimTab, setDimTab] = useState<StatsDimensionTab>("source_app");
  const [stats, setStats] = useState<VoiceStatsOutput | null>(null);
  const [windowSessions, setWindowSessions] = useState<SessionSummary[]>([]);
  const [trendError, setTrendError] = useState("");
  const [trendTruncated, setTrendTruncated] = useState(false);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [refreshTick, setRefreshTick] = useState(0);

  const railSlot = useMemo(() => <DigestsRailSlot activeSection="stats" />, []);
  useRegisterRailSlot("digests", railSlot);

  const loadStatsData = useCallback(
    async (signal?: AbortSignal) => {
      setLoading(true);
      setLoadError("");
      setTrendError("");
      setTrendTruncated(false);
      try {
        const statsData = await getVoiceStats(granularity, requestTimezone);
        if (signal?.aborted) return;
        setStats(statsData);

        // Fetch sessions within the exact [from, to] window via cursor pagination (up to 5 pages
        // = 500 sessions max) so busy 30d windows are not silently truncated at Go's 100-item cap.
        // Includes non-self-participated sessions to align with Go GetVoiceStats scope.
        if ((statsData.session_count ?? 0) > 0 && statsData.from && statsData.to) {
          try {
            const MAX_TREND_PAGES = 5;
            const collected: SessionSummary[] = [];
            let cursor = "";
            let truncated = false;
            for (let page = 0; page < MAX_TREND_PAGES; page += 1) {
              const qs = new URLSearchParams({
                from: statsData.from,
                to: statsData.to,
                limit: "100",
                include_not_participated: "true",
              });
              if (cursor) qs.set("cursor", cursor);
              const sessOut = await apiRequest<ListSessionsOutput>(
                `/api/v1/sessions?${qs.toString()}`,
                { signal },
              );
              if (signal?.aborted) return;
              if (Array.isArray(sessOut.sessions)) {
                collected.push(...sessOut.sessions);
              }
              if (!sessOut.has_more || !sessOut.next_cursor) {
                break;
              }
              cursor = sessOut.next_cursor;
              if (page === MAX_TREND_PAGES - 1) {
                truncated = true;
              }
            }
            if (!signal?.aborted) {
              setWindowSessions(collected);
              setTrendTruncated(truncated);
            }
          } catch (err) {
            if (signal?.aborted) return;
            setWindowSessions([]);
            setTrendError(
              err instanceof Error
                ? `趋势明细加载失败：${err.message}`
                : "趋势明细加载失败，上方聚合指标不受影响。",
            );
          }
        } else {
          setWindowSessions([]);
        }
      } catch (err) {
        if (signal?.aborted) return;
        setLoadError(err instanceof Error ? err.message : "加载统计数据失败，请稍后重试。");
      } finally {
        if (!signal?.aborted) {
          setLoading(false);
        }
      }
    },
    [granularity, requestTimezone],
  );

  useEffect(() => {
    const controller = new AbortController();
    void loadStatsData(controller.signal);
    return () => controller.abort();
  }, [loadStatsData, refreshTick]);

  // Display the exact timezone used for GET /api/v1/stats aggregation.
  const tzReadable = formatTimezoneReadable(requestTimezone);
  const granLabel = getGranularityLabel(granularity);
  // Keep drilldowns and trend buckets atomically tied to the currently loaded `stats`
  // response so switching periods never pairs a new granularity with an older [from, to].
  const loadedGranularity: StatsGranularity = stats
    ? parseGranularity(stats.period)
    : granularity;

  const trendBuckets = useMemo(() => {
    if (!stats) return [];
    return buildTrendBuckets(loadedGranularity, stats.from, stats.to, windowSessions);
  }, [loadedGranularity, stats, windowSessions]);

  const trendSummary = useMemo(() => {
    if (trendBuckets.length === 0) {
      return { maxMins: 1, avgMins: 0, peak: null as (typeof trendBuckets)[number] | null };
    }
    const maxMins = Math.max(1, ...trendBuckets.map((b) => b.mins));
    const totalMins = trendBuckets.reduce((acc, b) => acc + b.mins, 0);
    const avgMins = Math.round(totalMins / trendBuckets.length);
    const peak = trendBuckets.reduce(
      (best, cur) => (cur.mins > best.mins ? cur : best),
      trendBuckets[0],
    );
    return { maxMins, avgMins, peak: peak.mins > 0 ? peak : null };
  }, [trendBuckets]);

  const dimensionRows = useMemo(
    () => (stats ? buildDimensionRows(stats, dimTab) : []),
    [stats, dimTab],
  );

  const kindEntries = useMemo(() => {
    if (!stats?.by_kind) return [];
    return Object.entries(stats.by_kind).sort(
      (a, b) => (b[1]?.duration_ms ?? 0) - (a[1]?.duration_ms ?? 0),
    );
  }, [stats]);

  const topTags = stats?.top_tags ?? [];
  const sessionCount = stats?.session_count ?? 0;
  const isEmpty = !loading && !loadError && stats !== null && sessionCount === 0;

  function handleSelectGranularity(next: StatsGranularity) {
    if (next === granularity && state.query.granularity === next) return;
    void setQueryParams({ granularity: next });
  }

  function handleRefresh() {
    setRefreshTick((t) => t + 1);
    notify.info(`已刷新${granLabel}统计数据`);
  }

  const selfRatio = Math.max(0, Math.min(1, stats?.self_talk_ratio ?? 0));
  const remoteRatio = Math.max(0, 1 - selfRatio);
  const selfSvgWidth = Math.round(selfRatio * 200);
  const remoteSvgX = Math.min(200, selfSvgWidth + (selfSvgWidth > 0 && selfSvgWidth < 200 ? 2 : 0));
  const remoteSvgWidth = Math.max(0, 200 - remoteSvgX);

  const trendGridClass =
    trendBuckets.length === 8
      ? "st-trend-grid st-trend-grid-8"
      : trendBuckets.length === 10
        ? "st-trend-grid st-trend-grid-10"
        : "st-trend-grid st-trend-grid-7";
  const trendAxisClass =
    trendBuckets.length === 8
      ? "st-trend-axis st-trend-grid-8"
      : trendBuckets.length === 10
        ? "st-trend-axis st-trend-grid-10"
        : "st-trend-axis st-trend-grid-7";

  return (
    <div className="st-page">
      {/* Mobile Top Subnav Switcher (记忆简报 | 统计看板) */}
      <div className="st-mob-subnav" role="tablist" aria-label="简报与统计切换">
        <button
          type="button"
          role="tab"
          aria-selected="false"
          onClick={() => void navigate({ route: "digests" })}
          className="st-mob-subnav-btn"
        >
          记忆简报
        </button>
        <button
          type="button"
          role="tab"
          aria-selected="true"
          className="st-mob-subnav-btn"
        >
          统计看板
        </button>
      </div>

      {/* Header & Granularity Control */}
      <header className="st-head">
        <div>
          <h1 className="st-title">统计看板</h1>
          <div className="st-range tabular-nums">
            <span>
              {stats ? formatStatsRange(stats.from, stats.to, requestTimezone) : `${granLabel}滚动窗口`}
            </span>
            <span aria-hidden="true">·</span>
            <span className="font-mono-code" data-testid="stats-timezone">
              {tzReadable}
            </span>
          </div>
        </div>

        <div className="st-controls">
          <div className="st-seg-control" role="group" aria-label="统计周期">
            {GRANULARITY_OPTIONS.map((opt) => (
              <button
                key={opt.value}
                type="button"
                className="st-seg-btn"
                aria-pressed={granularity === opt.value}
                onClick={() => handleSelectGranularity(opt.value)}
              >
                {opt.label}
              </button>
            ))}
          </div>

          <Button
            variant="secondary"
            size="icon"
            aria-label="刷新统计"
            title="刷新统计"
            disabled={loading}
            onClick={handleRefresh}
          >
            <RefreshCw size={14} className={loading ? "animate-spin" : undefined} />
          </Button>
        </div>
      </header>

      {/* Error State */}
      {loadError ? (
        <section className="st-empty-hero" role="alert">
          <h2 className="st-empty-title">加载统计数据失败</h2>
          <p className="st-empty-desc">{loadError}</p>
          <div className="st-empty-actions">
            <Button variant="primary" size="sm" onClick={handleRefresh}>
              <RefreshCw size={13} />
              <span>重试</span>
            </Button>
          </div>
        </section>
      ) : loading && !stats ? (
        <section className="st-empty-hero" aria-busy="true">
          <h2 className="st-empty-title">正在汇聚{granLabel}统计…</h2>
          <p className="st-empty-desc">正在读取语音时长、来源分布与高频标签。</p>
        </section>
      ) : isEmpty ? (
        /* Guided Empty State (Single Focused Editorial Card + Actionable Drafts KPI) */
        <div data-testid="stats-empty-state">
          <div className="st-empty-kpi-grid">
            <section className="st-card">
              <div className="st-kpi-label">总录音时长 · 双轨发言分布</div>
              <div className="st-kpi-zero tabular-nums mt-1.5">0 分钟</div>
              <svg
                className="st-dual-svg mt-3"
                viewBox="0 0 200 8"
                preserveAspectRatio="none"
                aria-hidden="true"
              >
                <rect x="0" y="0" width="200" height="8" className="st-dual-track" />
              </svg>
              <div className="st-kpi-sub">本周期暂无有效双轨发言记录</div>
            </section>

            <section className="st-card flex flex-col justify-between">
              <div className="st-kpi-label">有效会话</div>
              <div>
                <div className="st-kpi-zero tabular-nums">0 场</div>
                <div className="st-kpi-sub">当前时间窗口内无已完成会话</div>
              </div>
            </section>

            <button
              type="button"
              className="st-empty-drafts-btn"
              onClick={() => void navigate({ route: "drafts" })}
            >
              <div className="flex items-center justify-between text-xs text-[var(--color-text-muted)]">
                <span className="inline-flex items-center gap-1.5">
                  <span className="st-live-dot" aria-hidden="true" />
                  <span>待审草稿</span>
                </span>
                <ArrowUpRight size={14} aria-hidden="true" />
              </div>
              <div>
                <div className="tabular-nums text-[26px] font-semibold text-[var(--color-text)]">
                  {pendingDraftsCount}{" "}
                  <span className="text-sm font-medium text-[var(--color-text-muted)]">条</span>
                </div>
                <div className="mt-1 text-xs text-[var(--color-text-secondary)]">
                  点击直达草稿审阅
                </div>
              </div>
            </button>
          </div>

          <section className="st-empty-hero" aria-label="无数据引导">
            <div className="st-empty-emblem" aria-hidden="true">
              <BarChart3 size={22} />
            </div>
            <h2 className="st-empty-title">{granLabel}暂无已完成的语音记忆</h2>
            <p className="st-empty-desc">
              你可以切换更长的时间范围查看历史分布，或上传本地会议录音 / 开启桌面双轨内录与录音豆拉取同步；处理完成后，来源、应用、类型与高频标签将自动汇聚并支持点击下钻。
            </p>
            <div className="st-empty-actions">
              <Button
                variant="primary"
                size="sm"
                onClick={() =>
                  handleSelectGranularity(granularity === "30d" ? "7d" : "30d")
                }
              >
                <Calendar size={14} />
                <span>
                  {granularity === "30d" ? "切换至近 7 天查看" : "切换至近 30 天查看历史"}
                </span>
              </Button>
              <Button variant="secondary" size="sm" onClick={openUploadDrawer}>
                <Upload size={14} />
                <span>上传本地音频</span>
              </Button>
              <Button
                variant="ghost"
                size="sm"
                onClick={() => void navigate({ route: "settings" })}
              >
                <span>前往方案配置</span>
                <ArrowRight size={13} />
              </Button>
            </div>

            <div className="st-empty-guides">
              <div className="st-guide-step">
                <div className="st-guide-num">01 · 电脑双轨内录</div>
                <div className="st-guide-title">开启 heard 桌面端自动采集</div>
                <div className="st-guide-desc">
                  左轨录制本地麦克风、右轨内录会议声音，会议结束后自动切片上传至收件箱。
                </div>
              </div>
              <div className="st-guide-step">
                <div className="st-guide-num">02 · 外部音频导入</div>
                <div className="st-guide-title">拖入录音豆或手机备忘录</div>
                <div className="st-guide-desc">
                  支持 WAV / Ogg Opus / M4A 等格式批量上传，也可在运维中心配置 Plaud / Anker 拉取同步。
                </div>
              </div>
              <div className="st-guide-step">
                <div className="st-guide-num">03 · 确认转写引擎</div>
                <div className="st-guide-title">检查 ASR 与摘要模型状态</div>
                <div className="st-guide-desc">
                  若刚上传音频但统计仍为 0，可前往「运维中心 → 处理队列」查看当前转写进度。
                </div>
              </div>
            </div>
          </section>
        </div>
      ) : stats ? (
        <>
          {/* Hero 8:4 Split — Trend Main Column Chart + Vertical KPI Rail */}
          <div className="st-hero-split">
            <section className="st-card" aria-label="录音时长趋势">
              <div className="st-chart-head">
                <div>
                  <h2 className="st-chart-title">录音时长趋势（{granLabel}）</h2>
                  <p className="st-chart-sub tabular-nums">
                    {trendError
                      ? "明细趋势暂不可用，右侧聚合 KPI 仍为准确数据"
                      : trendSummary.peak
                        ? `单桶均值 ${formatDuration(trendSummary.avgMins * 60_000)} · 峰值 ${trendSummary.peak.label}（${formatDuration(trendSummary.peak.mins * 60_000)} / ${trendSummary.peak.sessions} 场）${trendTruncated ? ` · 仅汇总最近 ${windowSessions.length} 场` : ""} · 点击柱条下钻`
                        : `共 ${stats.session_count} 场有效记录 · 点击日期柱条下钻会话列表`}
                  </p>
                </div>
                <Badge tone="neutral">
                  我 {formatPercent(selfRatio)} / 远端 {formatPercent(remoteRatio)}
                </Badge>
              </div>

              {trendError ? (
                <div className="st-trend-error-box" role="alert" data-testid="stats-trend-error">
                  <span>{trendError}</span>
                  <Button variant="secondary" size="xs" onClick={handleRefresh}>
                    <RefreshCw size={12} />
                    <span>重试趋势</span>
                  </Button>
                </div>
              ) : (
                <div className="st-trend-stage">
                  <div className={trendGridClass}>
                    {trendBuckets.map((pt) => {
                      const isPeak = trendSummary.peak?.key === pt.key;
                      const barHeight =
                        pt.mins > 0
                          ? Math.max(8, Math.round((pt.mins / trendSummary.maxMins) * 114))
                          : 4;
                      const barY = 120 - barHeight;
                      return (
                        <button
                          key={pt.key}
                          type="button"
                          className="st-trend-col"
                          data-peak={isPeak ? "true" : "false"}
                          aria-label={`${pt.rangeLabel}，${pt.mins} 分钟，${pt.sessions} 场会话，点击下钻`}
                          title={`${pt.rangeLabel} · ${pt.mins} 分钟 · ${pt.sessions} 场会话`}
                          onClick={() =>
                            void navigate(buildDrilldownTarget("date", pt.dateKey))
                          }
                        >
                          <span className="st-trend-val tabular-nums">
                            {pt.mins > 0 ? `${pt.mins}m` : "0"}
                          </span>
                          <svg
                            className="st-trend-bar-svg"
                            viewBox="0 0 40 120"
                            preserveAspectRatio="none"
                            aria-hidden="true"
                          >
                            <rect
                              x="3"
                              y={barY}
                              width="34"
                              height={barHeight}
                              rx="5"
                              className="st-trend-rect"
                            />
                          </svg>
                        </button>
                      );
                    })}
                  </div>

                  <div className={trendAxisClass} aria-hidden="true">
                    {trendBuckets.map((pt) => (
                      <span key={`${pt.key}-axis`} className="st-trend-axis-label">
                        {pt.label}
                      </span>
                    ))}
                  </div>
                </div>
              )}

              {/* Quiet Dual-Track Self / Remote Ratio Bar */}
              <div className="st-dual-strip">
                <svg
                  className="st-dual-svg"
                  viewBox="0 0 200 8"
                  preserveAspectRatio="none"
                  aria-hidden="true"
                >
                  <rect x="0" y="0" width="200" height="8" className="st-dual-track" />
                  {selfSvgWidth > 0 ? (
                    <rect
                      x="0"
                      y="0"
                      width={selfSvgWidth}
                      height="8"
                      className="st-dual-self"
                    />
                  ) : null}
                  {remoteSvgWidth > 0 ? (
                    <rect
                      x={remoteSvgX}
                      y="0"
                      width={remoteSvgWidth}
                      height="8"
                      className="st-dual-remote"
                    />
                  ) : null}
                </svg>
                <div className="st-dual-legend tabular-nums">
                  <span>
                    我 {formatPercent(selfRatio)}（{formatDurationCompact(stats.self_talk_duration_ms)}）
                  </span>
                  <span>
                    远端 {formatPercent(remoteRatio)}（
                    {formatDurationCompact(stats.remote_talk_duration_ms)}）
                  </span>
                </div>
              </div>
            </section>

            {/* Right Vertical KPI Rail Card */}
            <aside className="st-kpi-rail" aria-label="核心统计指标">
              <div className="st-kpi-row">
                <div>
                  <div className="st-kpi-label">总录音时长</div>
                  <div className="st-kpi-num tabular-nums">
                    {formatDuration(stats.total_duration_ms)}
                  </div>
                  <div className="st-kpi-sub tabular-nums">
                    {(stats.total_turns ?? 0).toLocaleString()} 轮 · 已折叠{" "}
                    {stats.hidden_noise_count ?? 0} 杂音 / {stats.hidden_duplicate_count ?? 0} 重复
                  </div>
                </div>
              </div>

              <div className="st-kpi-row">
                <div>
                  <div className="st-kpi-label">有效会话</div>
                  <div className="st-kpi-num tabular-nums">{stats.session_count} 场</div>
                  <div className="st-kpi-sub tabular-nums">
                    我 {formatDurationCompact(stats.self_talk_duration_ms)} · 远端{" "}
                    {formatDurationCompact(stats.remote_talk_duration_ms)}
                  </div>
                </div>
              </div>

              <button
                type="button"
                className="st-kpi-link"
                data-testid="stats-drafts-card"
                onClick={() => void navigate({ route: "drafts" })}
              >
                <div>
                  <div className="st-kpi-label">
                    <span className="st-live-dot" aria-hidden="true" />
                    <span>待审草稿</span>
                  </div>
                  <div className="st-kpi-num tabular-nums">{pendingDraftsCount} 条</div>
                  <div className="st-kpi-sub">点击前往草稿审阅</div>
                </div>
                <ArrowUpRight size={16} className="text-[var(--color-text-secondary)]" />
              </button>
            </aside>
          </div>

          {/* Lower 7:5 Split — Dimension Explorer Table + Kind Quick Cards & Top Tags */}
          <div className="st-lower-split">
            <section className="st-card" aria-label="多维分布对照">
              <div className="st-dim-head">
                <div className="st-seg-control" role="tablist" aria-label="统计维度切换">
                  {(
                    [
                      { id: "source_app", label: "来源应用" },
                      { id: "source_type", label: "来源类型" },
                      { id: "kind", label: "片段类型" },
                    ] as const
                  ).map((tab) => (
                    <button
                      key={tab.id}
                      type="button"
                      role="tab"
                      aria-selected={dimTab === tab.id}
                      aria-pressed={dimTab === tab.id}
                      className="st-seg-btn"
                      onClick={() => setDimTab(tab.id)}
                    >
                      {tab.label}
                    </button>
                  ))}
                </div>
                <span className="st-dim-hint">点击任意行下钻</span>
              </div>

              {dimensionRows.length > 0 ? (
                <div className="st-dim-list">
                  <div className="st-dim-header-row" aria-hidden="true">
                    <span>维度项</span>
                    <span className="text-right">场次</span>
                    <span className="text-right">时长</span>
                    <span className="text-right">占比</span>
                    <span />
                  </div>
                  {dimensionRows.map((row) => {
                    const barW = Math.max(3, Math.min(100, Math.round(row.ratio * 100)));
                    const cells = (
                      <>
                        <span className="st-dim-name">{row.label}</span>
                        <span className="st-dim-num st-dim-col-sessions tabular-nums">
                          {row.session_count} 场
                        </span>
                        <span className="st-dim-num tabular-nums">
                          {formatDurationCompact(row.duration_ms)}
                        </span>
                        <span className="st-dim-ratio-cell">
                          <svg
                            className="st-mini-bar-svg st-dim-col-bar"
                            viewBox="0 0 100 5"
                            preserveAspectRatio="none"
                            aria-hidden="true"
                          >
                            <rect
                              x="0"
                              y="0"
                              width="100"
                              height="5"
                              className="st-mini-bar-track"
                            />
                            <rect
                              x="0"
                              y="0"
                              width={barW}
                              height="5"
                              className="st-mini-bar-fill"
                            />
                          </svg>
                          <span className="st-dim-pct tabular-nums">
                            {formatPercent(row.ratio)}
                          </span>
                        </span>
                        <span className="st-dim-chev" aria-hidden="true">
                          {row.drillable ? <ChevronRight size={14} /> : null}
                        </span>
                      </>
                    );

                    if (!row.drillable) {
                      return (
                        <div
                          key={`${row.param}:${row.rawKey}`}
                          className="st-dim-row st-dim-row-static"
                          title="未标注应用暂不支持按应用筛选"
                        >
                          {cells}
                        </div>
                      );
                    }

                    return (
                      <button
                        key={`${row.param}:${row.rawKey}`}
                        type="button"
                        className="st-dim-row"
                        onClick={() =>
                          void navigate(
                            buildDrilldownTarget(row.param, row.rawKey, loadedGranularity, {
                              from: stats.from,
                              to: stats.to,
                            }),
                          )
                        }
                      >
                        {cells}
                      </button>
                    );
                  })}
                </div>
              ) : (
                <div className="st-quiet-empty">当前维度暂无分布数据。</div>
              )}
            </section>

            <section className="st-card" aria-label="片段类型与高频标签">
              <div className="st-panel-head">
                <h2 className="st-chart-title">片段类型快览</h2>
                <span className="st-dim-hint">点击下钻</span>
              </div>

              {kindEntries.length > 0 ? (
                <div className="st-kind-strip">
                  {kindEntries.map(([kindKey, item]) => (
                    <button
                      key={kindKey}
                      type="button"
                      className="st-kind-card"
                      onClick={() =>
                        void navigate(
                          buildDrilldownTarget("kind", kindKey, loadedGranularity, {
                            from: stats.from,
                            to: stats.to,
                          }),
                        )
                      }
                    >
                      <div className="st-kind-label">{formatKindLabel(kindKey)}</div>
                      <div className="st-kind-pct tabular-nums">
                        {formatPercent(item.ratio)}
                      </div>
                      <div className="st-kind-cnt tabular-nums">{item.session_count} 场</div>
                    </button>
                  ))}
                </div>
              ) : (
                <div className="st-quiet-empty">暂无片段类型数据。</div>
              )}

              <div className="st-panel-head">
                <h2 className="st-chart-title">高频标签</h2>
                <span className="st-dim-hint tabular-nums">{topTags.length} 个标签</span>
              </div>

              {topTags.length > 0 ? (
                <div className="st-tag-cloud">
                  {topTags.map((t) => (
                    <button
                      key={t.tag}
                      type="button"
                      className="st-tag-btn"
                      onClick={() =>
                        void navigate(
                          buildDrilldownTarget("tag", t.tag, loadedGranularity, {
                            from: stats.from,
                            to: stats.to,
                          }),
                        )
                      }
                    >
                      <span>#{t.tag}</span>
                      <span className="st-tag-count tabular-nums">{t.count}</span>
                    </button>
                  ))}
                </div>
              ) : (
                <div className="st-quiet-empty">本周期暂无提炼出的高频标签。</div>
              )}
            </section>
          </div>
        </>
      ) : null}
    </div>
  );
}
