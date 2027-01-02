import { useMemo, useState } from "react";
import {
  formatCompactNumber,
  type ChartMetric,
  type UsageCurrency,
  type UsageDailyPoint,
} from "./types";

export interface UsageChartProps {
  daily: UsageDailyPoint[];
  rangeTitle: string;
  currency: UsageCurrency;
  rate: number;
  metric: ChartMetric;
  onMetricChange: (metric: ChartMetric) => void;
}

const METRIC_OPTIONS: ReadonlyArray<{ id: ChartMetric; label: string }> = [
  { id: "cost", label: "估算费用" },
  { id: "tokens", label: "Token" },
  { id: "calls", label: "调用" },
  { id: "audio", label: "音频时长" },
];

export function UsageChart({
  daily,
  rangeTitle,
  currency,
  rate,
  metric,
  onMetricChange,
}: UsageChartProps) {
  const [selectedIdx, setSelectedIdx] = useState<number | null>(null);
  const isStacked = metric === "calls" || metric === "audio";

  const series = useMemo(() => {
    const safeRate = Number.isFinite(rate) && rate > 0 ? rate : 7.2;
    return daily.map((pt) => {
      if (metric === "tokens") {
        const t = pt.cloud_tokens > 0 ? pt.cloud_tokens : pt.total_tokens;
        return { cloud: t, local: 0, total: t };
      }
      if (metric === "calls") {
        const cloud = pt.cloud_calls;
        const local = pt.local_calls;
        const total = cloud + local > 0 ? cloud + local : pt.calls;
        return { cloud: cloud > 0 ? cloud : total - local, local, total };
      }
      if (metric === "audio") {
        const cloudMin = pt.cloud_audio_ms / 60_000;
        const localMin = pt.local_audio_ms / 60_000;
        const totalMin = cloudMin + localMin > 0 ? cloudMin + localMin : pt.audio_duration_ms / 60_000;
        return {
          cloud: cloudMin > 0 ? cloudMin : Math.max(0, totalMin - localMin),
          local: localMin,
          total: totalMin,
        };
      }
      const usd = pt.cloud_cost_usd > 0 ? pt.cloud_cost_usd : pt.estimated_cost_usd;
      const val = currency === "CNY" ? usd * safeRate : usd;
      return { cloud: val, local: 0, total: val };
    });
  }, [daily, metric, currency, rate]);

  const formatMetricValue = (v: number): string => {
    if (metric === "tokens") return formatCompactNumber(Math.round(v));
    if (metric === "calls") return `${Math.round(v)} 次`;
    if (metric === "audio") {
      if (v >= 60) return `${(v / 60).toFixed(1)}h`;
      return `${v.toFixed(v > 0 && v < 1 ? 1 : 0)}m`;
    }
    const sym = currency === "CNY" ? "¥" : "$";
    if (v <= 0) return `${sym}0.00`;
    if (v < 0.01) return `${sym}${v.toFixed(4)}`;
    return `${sym}${v.toFixed(2)}`;
  };

  const n = daily.length;
  const activeIdx =
    selectedIdx !== null && selectedIdx >= 0 && selectedIdx < n ? selectedIdx : Math.max(0, n - 1);
  const activePt = daily[activeIdx];
  const activeSer = series[activeIdx];

  const maxVal = Math.max(...series.map((s) => s.total), 0.01);
  const yMax = maxVal * 1.18;

  const width = 780;
  const height = 210;
  const padL = 56;
  const padR = 14;
  const padT = 18;
  const padB = 26;
  const plotW = width - padL - padR;
  const plotH = height - padT - padB;
  const baseY = padT + plotH;

  const step = plotW / Math.max(n, 1);
  const barW = Math.max(10, Math.min(36, step * 0.48));
  const labelStride = n > 14 ? Math.ceil(n / 10) : 1;

  const inspectText =
    activePt && activeSer
      ? isStacked
        ? `${activePt.date} · 合计 ${formatMetricValue(activeSer.total)}（云端 ${formatMetricValue(activeSer.cloud)} / 本地免费 ${formatMetricValue(activeSer.local)}）`
        : `${activePt.date} · ${formatMetricValue(activeSer.total)} · 云端 ${activePt.cloud_calls} 次`
      : "当前区间暂无调用数据";

  return (
    <section className="usage-section-card" aria-label="用量趋势主图">
      <div className="usage-section-head">
        <h2 className="usage-section-title">
          趋势概览
          <span className="usage-section-sub">{rangeTitle}</span>
        </h2>

        <div className="usage-seg-control" role="tablist" aria-label="图表指标">
          {METRIC_OPTIONS.map((opt) => {
            const active = metric === opt.id;
            return (
              <button
                key={opt.id}
                type="button"
                role="tab"
                aria-selected={active}
                data-active={active ? "true" : "false"}
                onClick={() => onMetricChange(opt.id)}
                className="usage-seg-btn"
              >
                {opt.label}
              </button>
            );
          })}
        </div>
      </div>

      <div className="usage-chart-body">
        <div className="usage-chart-inspect" data-testid="usage-chart-inspect">
          <span>{inspectText}</span>
          {isStacked ? (
            <div className="usage-chart-legend">
              <span className="usage-legend-item">
                <span className="usage-legend-swatch" data-kind="cloud" />
                <span>云端付费</span>
              </span>
              <span className="usage-legend-item">
                <span className="usage-legend-swatch" data-kind="local" />
                <span>本地免费 (local-infer)</span>
              </span>
            </div>
          ) : null}
        </div>

        {n === 0 ? (
          <div className="usage-empty-state">当前时间范围内暂无用量记录</div>
        ) : (
          <svg
            className="usage-svg"
            viewBox={`0 0 ${width} ${height}`}
            role="img"
            aria-label="按日用量趋势柱状图"
          >
            {/* Horizontal grid lines & Y axis labels */}
            {[0, 1, 2, 3].map((idx) => {
              const frac = idx / 3;
              const y = Number((padT + plotH * (1 - frac)).toFixed(1));
              return (
                <g key={idx}>
                  <line
                    x1={padL}
                    y1={y}
                    x2={width - padR}
                    y2={y}
                    stroke="rgba(17,19,24,0.08)"
                    strokeWidth="1"
                    strokeDasharray={idx === 0 ? undefined : "3 3"}
                  />
                  <text
                    x={padL - 8}
                    y={Number((y + 4).toFixed(1))}
                    textAnchor="end"
                    fontSize="11"
                    fill="#707582"
                  >
                    {formatMetricValue(yMax * frac)}
                  </text>
                </g>
              );
            })}

            {/* Bars */}
            {daily.map((pt, idx) => {
              const s = series[idx];
              const cx = padL + step * idx + step / 2;
              const totalH = s.total > 0 ? Math.max(3, (s.total / yMax) * plotH) : 0;
              const cloudH = s.cloud > 0 ? Math.max(2, (s.cloud / yMax) * plotH) : 0;
              const localH = isStacked && s.local > 0 ? Math.max(2, totalH - cloudH) : 0;
              const selected = activeIdx === idx;
              const fillCloud = selected ? "#111318" : "#272b34";
              const fillLocal = selected ? "#adb2be" : "#d4d7df";
              const shortDate = pt.date.length > 5 ? pt.date.slice(-5) : pt.date;
              const showXLabel = idx % labelStride === 0 || idx === n - 1 || selected;
              const showTopValue = (n <= 10 && s.total > 0) || (selected && s.total > 0);

              return (
                <g
                  key={pt.date}
                  className="usage-bar-hit"
                  role="button"
                  tabIndex={0}
                  aria-label={`${pt.date}：${formatMetricValue(s.total)}`}
                  onClick={() => setSelectedIdx(idx)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter" || e.key === " ") {
                      e.preventDefault();
                      setSelectedIdx(idx);
                    }
                  }}
                >
                  {/* Full-column click target */}
                  <rect
                    x={Number((cx - step / 2 + 2).toFixed(1))}
                    y={padT}
                    width={Number(Math.max(4, step - 4).toFixed(1))}
                    height={plotH}
                    rx="6"
                    fill={selected ? "rgba(17,19,24,0.04)" : "transparent"}
                  />

                  {cloudH > 0 ? (
                    <rect
                      x={Number((cx - barW / 2).toFixed(1))}
                      y={Number((baseY - cloudH).toFixed(1))}
                      width={Number(barW.toFixed(1))}
                      height={Number(cloudH.toFixed(1))}
                      rx={localH > 0 ? 1 : 4}
                      fill={fillCloud}
                    />
                  ) : null}

                  {localH > 0 ? (
                    <rect
                      x={Number((cx - barW / 2).toFixed(1))}
                      y={Number((baseY - cloudH - localH).toFixed(1))}
                      width={Number(barW.toFixed(1))}
                      height={Number(localH.toFixed(1))}
                      rx="4"
                      fill={fillLocal}
                    />
                  ) : null}

                  {showTopValue ? (
                    <text
                      x={Number(cx.toFixed(1))}
                      y={Number(Math.max(12, baseY - totalH - 6).toFixed(1))}
                      textAnchor="middle"
                      fontSize="10.5"
                      fontWeight="500"
                      fill="#4e535e"
                    >
                      {formatMetricValue(s.total)}
                    </text>
                  ) : null}

                  {showXLabel ? (
                    <text
                      x={Number(cx.toFixed(1))}
                      y={height - 8}
                      textAnchor="middle"
                      fontSize="11"
                      fontWeight={selected ? "600" : "400"}
                      fill={selected ? "#111318" : "#707582"}
                    >
                      {shortDate}
                    </text>
                  ) : null}
                </g>
              );
            })}
          </svg>
        )}
      </div>
    </section>
  );
}
