import {
  ArrowRight,
  ArrowUpRight,
  Check,
  ChevronLeft,
  ChevronRight,
  Clock,
  Coins,
  Copy,
  Download,
  FileText,
  RefreshCw,
  SlidersHorizontal,
} from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useRegisterRailSlot, useShell } from "@/app/shell-context";
import {
  Badge,
  Button,
  Dialog,
  DialogBackdrop,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogTitle,
} from "@/components/ui";
import { useRouter } from "@/lib/router";
import { notify } from "@/lib/toast";
import {
  type DigestBlockKind,
  classifyDigestError,
  fetchDigestByPeriodDate,
  requestGenerateDigest,
} from "./api";
import { DigestsRailSlot } from "./DigestsRailSlot";
import "./digests.css";
import {
  type DigestPeriod,
  type NormalizedDigestItem,
  type NormalizedDigestResponse,
  buildDigestMarkdown,
  buildFollowupKey,
  copyTextToClipboard,
  downloadMarkdownFile,
  formatDateTimeReadable,
  formatDigestRangeLabel,
  formatDisplayDateTitle,
  formatDuration,
  formatDurationCompact,
  formatGeneratedTime,
  formatKindLabel,
  formatLocalDateISO,
  formatMastheadTitle,
  formatTimezoneReadable,
  normalizeDigestResponse,
  parseDateISO,
  shiftDateISO,
} from "./format";

const TODO_STORAGE_PREFIX = "heard_digest_todo_v1:";

function loadTodoState(periodKey: string): Record<string, boolean> {
  try {
    const raw = window.localStorage.getItem(`${TODO_STORAGE_PREFIX}${periodKey}`);
    if (!raw) return {};
    const parsed: unknown = JSON.parse(raw);
    if (typeof parsed === "object" && parsed !== null) {
      return parsed as Record<string, boolean>;
    }
  } catch {
    // Ignore storage quota or serialization errors.
  }
  return {};
}

function saveTodoState(periodKey: string, map: Record<string, boolean>): void {
  try {
    window.localStorage.setItem(`${TODO_STORAGE_PREFIX}${periodKey}`, JSON.stringify(map));
  } catch {
    // Ignore storage errors in restricted environments.
  }
}

/**
 * Issue #134 — Memory Digests (Option D: Personal Daily / Weekly Broadsheet Edition).
 */
export function DigestsPage() {
  const { state, navigate, setQueryParams } = useRouter();
  const { capabilities, refreshCapabilities, openUploadDrawer } = useShell();

  const period: DigestPeriod = state.query.period === "weekly" ? "weekly" : "daily";
  const todayISO = useMemo(() => formatLocalDateISO(new Date()), []);
  const dateISO = parseDateISO(state.query.date, new Date());

  const [digestData, setDigestData] = useState<NormalizedDigestResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [generating, setGenerating] = useState(false);
  const [loadError, setLoadError] = useState("");
  const [runtimeBlock, setRuntimeBlock] = useState<DigestBlockKind>(null);
  const [checkedFollowups, setCheckedFollowups] = useState<Record<string, boolean>>({});
  const [previewOpen, setPreviewOpen] = useState(false);

  // Monotonic request generation & active AbortController shared by GET load, manual retry,
  // and POST generate so switching period/date always discards stale in-flight responses.
  const reqSeqRef = useRef(0);
  const activeAbortRef = useRef<AbortController | null>(null);

  const railSlot = useMemo(
    () => (
      <DigestsRailSlot
        activeSection="digests"
        activePeriod={period}
        activeDate={dateISO}
      />
    ),
    [period, dateISO],
  );
  useRegisterRailSlot("digests", railSlot);

  const loadCurrentDigest = useCallback(async () => {
    activeAbortRef.current?.abort();
    const controller = new AbortController();
    activeAbortRef.current = controller;
    const seq = ++reqSeqRef.current;

    setLoading(true);
    setGenerating(false);
    setLoadError("");
    try {
      const raw = await fetchDigestByPeriodDate(period, dateISO, controller.signal);
      if (controller.signal.aborted || reqSeqRef.current !== seq) return;
      const normalized = normalizeDigestResponse(raw, period, dateISO);
      setDigestData(normalized);
      setCheckedFollowups(loadTodoState(normalized.period_key));
    } catch (err) {
      if (controller.signal.aborted || reqSeqRef.current !== seq) return;
      setDigestData(null);
      setLoadError(err instanceof Error ? err.message : "加载记忆简报失败，请稍后重试。");
    } finally {
      if (!controller.signal.aborted && reqSeqRef.current === seq) {
        setLoading(false);
      }
    }
  }, [period, dateISO]);

  useEffect(() => {
    setRuntimeBlock(null);
    void loadCurrentDigest();
    return () => {
      reqSeqRef.current += 1;
      activeAbortRef.current?.abort();
    };
  }, [loadCurrentDigest]);

  const effectiveResp = useMemo(
    () => digestData ?? normalizeDigestResponse(null, period, dateISO),
    [digestData, period, dateISO],
  );

  const llmUnconfigured =
    runtimeBlock === "llm_unconfigured" ||
    (capabilities !== null && capabilities.llm_configured === false);
  // Go backend only blocks digest generation on daily cost limit, not on ASR-only minute cap.
  const budgetTripped =
    runtimeBlock === "budget_exceeded" ||
    Boolean(
      capabilities?.budget?.tripped &&
        capabilities.budget.trip_reason !== "daily_cloud_asr_limit",
    );
  const blockedKind: DigestBlockKind = budgetTripped
    ? "budget_exceeded"
    : llmUnconfigured
      ? "llm_unconfigured"
      : null;

  const digestContent = effectiveResp.digest;
  const hasContent = Boolean(digestContent);
  const effectiveTimezone = effectiveResp.timezone || capabilities?.timezone;
  const tzReadable = formatTimezoneReadable(effectiveTimezone);
  const mastheadTitle = formatMastheadTitle(
    effectiveResp.period_type,
    effectiveResp.date,
    effectiveResp.period_key,
  );
  const displayTitle = formatDisplayDateTitle(
    effectiveResp.period_type,
    effectiveResp.date,
    effectiveResp.period_key,
  );
  const rangeLabel = formatDigestRangeLabel(effectiveResp.period_type, effectiveResp.date);

  const sessionMap = useMemo(() => {
    const map = new Map<string, NonNullable<typeof digestContent>["sessions"][number]>();
    for (const s of digestContent?.sessions ?? []) {
      map.set(s.session_id, s);
    }
    return map;
  }, [digestContent]);

  const markdownText = useMemo(
    () => buildDigestMarkdown(effectiveResp, checkedFollowups),
    [effectiveResp, checkedFollowups],
  );

  const exportFilename = `heard-digest-${effectiveResp.period_type}-${effectiveResp.period_key}.md`;

  const canGenerate =
    !generating &&
    !loading &&
    blockedKind === null &&
    effectiveResp.eligible_session_count > 0;

  async function handleGenerate(force: boolean) {
    if (generating) return;
    activeAbortRef.current?.abort();
    const controller = new AbortController();
    activeAbortRef.current = controller;
    const seq = ++reqSeqRef.current;

    setGenerating(true);
    setLoadError("");
    try {
      const raw = await requestGenerateDigest(
        {
          period,
          date: dateISO,
          force,
        },
        controller.signal,
      );
      if (controller.signal.aborted || reqSeqRef.current !== seq) return;
      const normalized = normalizeDigestResponse(raw, period, dateISO);
      setDigestData(normalized);
      setCheckedFollowups(loadTodoState(normalized.period_key));
      setRuntimeBlock(null);
      if (normalized.cached && !normalized.from_cache) {
        notify.success(
          period === "weekly" ? "已重新编排本期个人记忆周刊" : "已生成并缓存本期个人记忆日报",
        );
      } else if (normalized.cached && normalized.from_cache) {
        notify.info("当前缓存已是最新，已直接复用");
      } else if (normalized.empty_reason) {
        notify.warning(normalized.empty_reason);
      }
    } catch (err) {
      if (controller.signal.aborted || reqSeqRef.current !== seq) return;
      const block = classifyDigestError(err);
      if (block) {
        setRuntimeBlock(block);
        void refreshCapabilities();
      }
      notify.error(err instanceof Error ? err.message : "生成记忆简报失败");
    } finally {
      if (!controller.signal.aborted && reqSeqRef.current === seq) {
        setGenerating(false);
      }
    }
  }

  async function handleCopyMarkdown() {
    if (!hasContent) return;
    const ok = await copyTextToClipboard(markdownText);
    if (ok) {
      notify.success({
        title: period === "weekly" ? "已复制 Markdown 周报全文" : "已复制 Markdown 日报全文",
        action: {
          label: "预览 Markdown",
          onAction: () => setPreviewOpen(true),
        },
      });
    } else {
      setPreviewOpen(true);
      notify.warning("浏览器未授予剪贴板权限，已打开 Markdown 预览供手动复制");
    }
  }

  function handleDownloadMarkdown() {
    if (!hasContent) return;
    downloadMarkdownFile(exportFilename, markdownText);
    notify.success({
      title: `已导出 ${exportFilename}`,
      action: {
        label: "预览",
        onAction: () => setPreviewOpen(true),
      },
    });
  }

  function handleToggleFollowup(item: NormalizedDigestItem) {
    const key = buildFollowupKey(effectiveResp.period_key, item);
    setCheckedFollowups((prev) => {
      const next = { ...prev, [key]: !prev[key] };
      saveTodoState(effectiveResp.period_key, next);
      return next;
    });
  }

  function handleSwitchPeriod(nextPeriod: DigestPeriod) {
    if (nextPeriod === period) return;
    void setQueryParams({ period: nextPeriod, date: dateISO });
  }

  function handleStepDate(deltaUnits: number) {
    const deltaDays = period === "weekly" ? deltaUnits * 7 : deltaUnits;
    const nextDate = shiftDateISO(dateISO, deltaDays);
    void setQueryParams({ period, date: nextDate });
  }

  function handleJumpToday() {
    void setQueryParams({ period, date: todayISO });
  }

  const doneFollowups = (digestContent?.follow_ups ?? []).filter((item) =>
    Boolean(checkedFollowups[buildFollowupKey(effectiveResp.period_key, item)]),
  ).length;

  const budgetInfo = capabilities?.budget;
  const budgetPct = budgetInfo
    ? Math.min(100, Math.max(8, Math.round((budgetInfo.cost_ratio || 1) * 100)))
    : 100;

  return (
    <div className="dg-page">
      {/* Mobile Top Subnav Switcher (记忆简报 | 统计看板) */}
      <div className="dg-mob-subnav" role="tablist" aria-label="简报与统计切换">
        <button
          type="button"
          role="tab"
          aria-selected="true"
          className="dg-mob-subnav-btn"
        >
          记忆简报
        </button>
        <button
          type="button"
          role="tab"
          aria-selected="false"
          onClick={() => void navigate({ route: "stats" })}
          className="dg-mob-subnav-btn"
        >
          统计看板
        </button>
      </div>

      {/* Broadsheet Double-Hairline Masthead */}
      <header className="dg-masthead">
        <div className="dg-folio-row">
          <div className="dg-folio-left">
            <span className="dg-brand-kicker">heard 个人记忆刊</span>
            <span aria-hidden="true">·</span>
            {loading ? (
              <Badge tone="neutral">加载中…</Badge>
            ) : effectiveResp.cached && effectiveResp.stale ? (
              <Badge tone="warn">内容有更新，建议刷新</Badge>
            ) : effectiveResp.cached ? (
              <Badge tone="ok">
                {effectiveResp.generated_at
                  ? `已缓存 · ${formatGeneratedTime(effectiveResp.generated_at, effectiveTimezone)}`
                  : "已缓存"}
              </Badge>
            ) : (
              <Badge tone="neutral">尚未生成</Badge>
            )}
            {blockedKind === "budget_exceeded" ? (
              <Badge tone="danger">每日预算已熔断</Badge>
            ) : blockedKind === "llm_unconfigured" ? (
              <Badge tone="warn">未配置 LLM</Badge>
            ) : null}
            <span className="dg-tz-text" data-testid="digest-timezone">
              {tzReadable}
            </span>
          </div>

          <div className="dg-folio-controls">
            <div className="dg-seg-control" role="group" aria-label="简报周期切换">
              <button
                type="button"
                className="dg-seg-btn"
                aria-pressed={period === "daily"}
                onClick={() => handleSwitchPeriod("daily")}
              >
                日报
              </button>
              <button
                type="button"
                className="dg-seg-btn"
                aria-pressed={period === "weekly"}
                onClick={() => handleSwitchPeriod("weekly")}
              >
                周刊
              </button>
            </div>

            <div className="dg-date-stepper" aria-label="日期导航">
              <button
                type="button"
                className="dg-step-btn"
                aria-label={period === "weekly" ? "上一周" : "上一天"}
                title={period === "weekly" ? "上一周" : "上一天"}
                onClick={() => handleStepDate(-1)}
              >
                <ChevronLeft size={13} />
              </button>
              <span className="dg-step-sep" aria-hidden="true" />
              <button
                type="button"
                className="dg-step-btn"
                onClick={handleJumpToday}
              >
                {period === "weekly" ? "本周" : "今天"}
              </button>
              <span className="dg-step-sep" aria-hidden="true" />
              <button
                type="button"
                className="dg-step-btn"
                aria-label={period === "weekly" ? "下一周" : "下一天"}
                title={period === "weekly" ? "下一周" : "下一天"}
                onClick={() => handleStepDate(1)}
              >
                <ChevronRight size={13} />
              </button>
            </div>
          </div>
        </div>

        <div className="dg-masthead-main">
          <h1 className="dg-masthead-title">{mastheadTitle}</h1>

          <div className="dg-masthead-actions">
            <Button
              variant="secondary"
              size="sm"
              disabled={!hasContent}
              onClick={() => void handleCopyMarkdown()}
            >
              <Copy size={13} />
              <span>复制 Markdown</span>
            </Button>

            <Button
              variant="secondary"
              size="sm"
              disabled={!hasContent}
              onClick={handleDownloadMarkdown}
            >
              <Download size={13} />
              <span>下载 .md</span>
            </Button>

            {blockedKind === "budget_exceeded" ? (
              <Button
                variant="danger"
                size="sm"
                onClick={() => void navigate({ route: "usage" })}
              >
                <span>恢复预算</span>
                <ArrowRight size={13} />
              </Button>
            ) : blockedKind === "llm_unconfigured" ? (
              <Button
                variant="primary"
                size="sm"
                onClick={() => void navigate({ route: "settings" })}
              >
                <span>去配置 LLM</span>
                <ArrowRight size={13} />
              </Button>
            ) : (
              <Button
                variant={
                  (!effectiveResp.cached || effectiveResp.stale) && canGenerate
                    ? "primary"
                    : "secondary"
                }
                size="sm"
                disabled={!canGenerate}
                onClick={() => void handleGenerate(effectiveResp.cached)}
              >
                <RefreshCw size={13} className={generating ? "animate-spin" : undefined} />
                <span>
                  {generating
                    ? "生成中…"
                    : !effectiveResp.cached
                      ? "生成简报"
                      : effectiveResp.stale
                        ? "刷新"
                        : "重生成"}
                </span>
              </Button>
            )}
          </div>
        </div>

        {digestContent ? (
          <div className="dg-folio-metrics tabular-nums">
            <div className="dg-folio-stat-line">
              <span>
                <strong>
                  {effectiveResp.eligible_session_count || digestContent.sessions.length}
                </strong>{" "}
                场记录
              </span>
              <span className="dg-folio-sep" aria-hidden="true" />
              <span>
                <strong>{formatDuration(effectiveResp.total_duration_ms)}</strong> 总时长
              </span>
              <span className="dg-folio-sep" aria-hidden="true" />
              <span>
                <strong>{digestContent.follow_ups.length}</strong> 项承诺
              </span>
              <span className="dg-folio-sep" aria-hidden="true" />
              <span>
                <strong>{digestContent.top_speakers.length}</strong> 位对话人
              </span>
              <span className="dg-folio-sep" aria-hidden="true" />
              <span>
                <strong>{digestContent.voice_notes.length}</strong> 条闪念
              </span>
            </div>
            <span className="dg-range-label">{rangeLabel}</span>
          </div>
        ) : null}
      </header>

      {/* Non-Dead-End Capability Guidance: Budget Tripped or LLM Unconfigured */}
      {blockedKind === "budget_exceeded" ? (
        <section
          className="dg-edge-panel dg-edge-danger"
          role="alert"
          data-testid="digest-budget-guidance"
        >
          <div className="dg-edge-top">
            <div className="dg-edge-lead">
              <div className="dg-edge-icon" aria-hidden="true">
                <Coins size={17} />
              </div>
              <div>
                <h2 className="dg-edge-title">
                  已触发每日云端预算熔断，暂无法{hasContent ? "刷新最新简报" : "生成简报"}
                </h2>
                <p className="dg-edge-desc">
                  {budgetInfo?.message ||
                    "今日云端费用已达每日预算限额，系统已自动暂停云端 LLM 调用以避免超额计费。"}
                  {hasContent ? " 本期已缓存内容仍可完整阅读、复制与导出 Markdown。" : ""}
                </p>
              </div>
            </div>
            <Button
              variant="danger"
              size="sm"
              onClick={() => void navigate({ route: "usage" })}
            >
              <span>前往费用与用量</span>
              <ArrowRight size={13} />
            </Button>
          </div>

          {budgetInfo ? (
            <div className="dg-edge-meter tabular-nums">
              <div className="inline-flex items-center gap-2.5">
                <span>
                  今日已用 <strong>${budgetInfo.today_paid_cost_usd.toFixed(2)}</strong> / 限额 $
                  {budgetInfo.daily_cost_limit_usd.toFixed(2)}（
                  {Math.round((budgetInfo.cost_ratio || 0) * 100)}%）
                </span>
                <svg
                  className="dg-budget-bar-svg"
                  viewBox="0 0 100 6"
                  preserveAspectRatio="none"
                  aria-hidden="true"
                >
                  <rect x="0" y="0" width="100" height="6" rx="3" className="dg-budget-track" />
                  <rect
                    x="0"
                    y="0"
                    width={budgetPct}
                    height="6"
                    rx="3"
                    className="dg-budget-fill"
                  />
                </svg>
              </div>
              {budgetInfo.resumes_at ? (
                <span>
                  预计恢复：
                  <strong>
                    {formatDateTimeReadable(budgetInfo.resumes_at, effectiveTimezone)}
                  </strong>{" "}
                  · {tzReadable}
                </span>
              ) : null}
            </div>
          ) : null}

          <div className="dg-edge-checklist">
            {hasContent ? (
              <>
                <span className="dg-check-item dg-check-item-ok">
                  <Check size={13} /> 已缓存简报可正常阅读
                </span>
                <span className="dg-check-item dg-check-item-ok">
                  <Check size={13} /> 支持一键复制与下载 Markdown
                </span>
              </>
            ) : (
              <span className="dg-check-item">
                <FileText size={13} /> 当前周期已有 {effectiveResp.eligible_session_count} 场会话就绪
              </span>
            )}
            <span className="dg-check-item">
              <Clock size={13} /> 恢复额度后可一键增量刷新
            </span>
          </div>
        </section>
      ) : blockedKind === "llm_unconfigured" ? (
        <section
          className="dg-edge-panel"
          role="status"
          data-testid="digest-nollm-guidance"
        >
          <div className="dg-edge-top">
            <div className="dg-edge-lead">
              <div className="dg-edge-icon" aria-hidden="true">
                <SlidersHorizontal size={17} />
              </div>
              <div>
                <h2 className="dg-edge-title">
                  尚未配置大语言模型（LLM），暂无法生成或刷新简报
                </h2>
                <p className="dg-edge-desc">
                  {hasContent
                    ? "当前未配置可用的 LLM 服务商，刷新入口已暂停；你仍可完整阅读已有缓存简报，并随时一键复制或下载 Markdown。"
                    : `当前周期共有 ${effectiveResp.eligible_session_count} 场已完成转写的有效会话。前往「方案配置」填写 OpenAI 兼容或 Gemini / DeepSeek 接口密钥后，即可一键生成结构化记忆简报。`}
                </p>
              </div>
            </div>
            <Button
              variant="primary"
              size="sm"
              onClick={() => void navigate({ route: "settings" })}
            >
              <span>前往方案配置</span>
              <ArrowRight size={13} />
            </Button>
          </div>

          <div className="dg-edge-checklist">
            <span className="dg-check-item">
              <Check size={13} /> 录音与转写流水线不受影响
            </span>
            {hasContent ? (
              <span className="dg-check-item dg-check-item-ok">
                <Check size={13} /> 已有缓存简报可随时复制 / 导出 .md
              </span>
            ) : (
              <span className="dg-check-item">
                <FileText size={13} /> 当前周期已有 {effectiveResp.eligible_session_count} 场会话就绪待聚合
              </span>
            )}
          </div>
        </section>
      ) : null}

      {/* Load Error Banner */}
      {loadError ? (
        <div className="dg-edge-panel dg-edge-danger" role="alert">
          <div className="dg-edge-top">
            <div className="dg-edge-lead">
              <div>
                <h2 className="dg-edge-title">加载简报失败</h2>
                <p className="dg-edge-desc">{loadError}</p>
              </div>
            </div>
            <Button variant="secondary" size="sm" onClick={() => void loadCurrentDigest()}>
              <RefreshCw size={13} />
              <span>重试</span>
            </Button>
          </div>
        </div>
      ) : null}

      {/* Main Editorial Content / Empty / Uncached States */}
      {loading && !digestContent ? (
        <div className="dg-empty-card" aria-busy="true">
          <h2 className="dg-empty-title">正在翻阅本期个人记忆刊…</h2>
          <p className="dg-empty-desc">正在读取缓存简报与本周期会话记录。</p>
        </div>
      ) : !digestContent ? (
        <section className="dg-empty-card" data-testid="digest-empty-state">
          {effectiveResp.eligible_session_count > 0 ? (
            <>
              <h2 className="dg-empty-title">
                {displayTitle} · 已有 {effectiveResp.eligible_session_count} 场有效会话待编排
              </h2>
              <p className="dg-empty-desc">
                {blockedKind
                  ? "完成上方引导配置后返回本页，即可自动汇总跨场主线结论、待跟进承诺、语音闪念与高频参与人；现在也可以先浏览原始会话。"
                  : "点击「立即生成简报」，系统将聚合本周期会议、对话与语音备忘，提炼主线结论、待办承诺与对话人分布。"}
              </p>
              <div className="dg-empty-actions">
                {blockedKind === null ? (
                  <Button
                    variant="primary"
                    size="sm"
                    disabled={generating}
                    onClick={() => void handleGenerate(false)}
                  >
                    <RefreshCw size={13} className={generating ? "animate-spin" : undefined} />
                    <span>{generating ? "生成中…" : "立即生成简报"}</span>
                  </Button>
                ) : null}
                <Button
                  variant="secondary"
                  size="sm"
                  onClick={() =>
                    void navigate({
                      route: "sessions",
                      query:
                        effectiveResp.period_type === "weekly"
                          ? { from: effectiveResp.from || undefined, to: effectiveResp.to || undefined }
                          : { date: effectiveResp.date },
                    })
                  }
                >
                  <span>先去浏览这 {effectiveResp.eligible_session_count} 场原始会话</span>
                  <ArrowRight size={13} />
                </Button>
              </div>
            </>
          ) : (
            <>
              <h2 className="dg-empty-title">{displayTitle} 休刊（暂无有效记录）</h2>
              <p className="dg-empty-desc">
                {effectiveResp.empty_reason ||
                  "该时间范围内暂无已完成的本人参与会议、对话或语音备忘（已自动跳过杂音与重复副本）。"}
              </p>
              <div className="dg-empty-actions">
                {dateISO !== todayISO ? (
                  <Button variant="secondary" size="sm" onClick={handleJumpToday}>
                    回到今日刊（{todayISO.slice(5)}）
                  </Button>
                ) : null}
                <Button variant="primary" size="sm" onClick={openUploadDrawer}>
                  上传音频到收件箱
                </Button>
              </div>
            </>
          )}
        </section>
      ) : (
        <>
          {/* Warm Ivory Lead Editorial Callout */}
          <section className="dg-lead-box" aria-label="精选头条导语">
            <div className="dg-lead-kicker">头条导语</div>
            <p className="dg-lead-text">{digestContent.overview || "本周期暂无总览摘要。"}</p>
          </section>

          {/* 64/36 Magazine Bento Grid */}
          <div className="dg-mag-grid">
            {/* Left Main Editorial Column */}
            <div>
              <div className="dg-sec-head">
                <h2 className="dg-sec-title">跨场主线专栏</h2>
                <span className="dg-sec-sub tabular-nums">
                  收敛自 {effectiveResp.eligible_session_count || digestContent.sessions.length} 场沟通 · 点击溯源回跳原音
                </span>
              </div>

              {digestContent.main_conclusions.length > 0 ? (
                <div className="dg-col-articles">
                  {digestContent.main_conclusions.map((item, idx) => (
                    <article key={`${idx}-${item.text.slice(0, 16)}`} className="dg-col-article">
                      <div className="dg-col-num tabular-nums">
                        {String(idx + 1).padStart(2, "0")}
                      </div>
                      <div className="dg-col-content">
                        {item.headline ? (
                          <>
                            <h3 className="dg-col-headline">{item.headline}</h3>
                            <p className="dg-col-body">{item.text}</p>
                          </>
                        ) : (
                          <p className="dg-col-body-primary">{item.text}</p>
                        )}

                        {item.session_ids.length > 0 ? (
                          <div className="dg-provenance-bar">
                            <span>溯源：</span>
                            {item.session_ids.map((sid) => {
                              const ref = sessionMap.get(sid);
                              const fullTitle = ref ? ref.title : sid;
                              const tip = ref
                                ? `${ref.title}${ref.source_app ? ` · ${ref.source_app}` : ""}${ref.duration_ms > 0 ? ` · ${formatDurationCompact(ref.duration_ms)}` : ""}`
                                : sid;
                              return (
                                <button
                                  key={sid}
                                  type="button"
                                  className="dg-session-chip"
                                  title={tip}
                                  data-tooltip={tip}
                                  onClick={() =>
                                    void navigate({ route: "sessions", sessionId: sid })
                                  }
                                >
                                  {ref?.clock_label ? (
                                    <span className="dg-session-chip-time">{ref.clock_label}</span>
                                  ) : null}
                                  <span className="dg-session-chip-title">
                                    {ref ? ref.short_title : fullTitle}
                                  </span>
                                  <ArrowUpRight size={10} aria-hidden="true" />
                                </button>
                              );
                            })}
                          </div>
                        ) : null}
                      </div>
                    </article>
                  ))}
                </div>
              ) : (
                <div className="dg-quiet-empty">本周期暂无提炼出的跨场主线结论。</div>
              )}

              {/* Pull-Quote Voice Notes Wall */}
              <div className="dg-sec-head dg-notes-head">
                <h2 className="dg-sec-title">语音闪念 · 拾遗卡片</h2>
                <span className="dg-sec-sub tabular-nums">
                  {digestContent.voice_notes.length} 条非会议随口灵感
                </span>
              </div>

              {digestContent.voice_notes.length > 0 ? (
                <div className="dg-quote-wall">
                  {digestContent.voice_notes.map((vn, idx) => {
                    const firstSid = vn.session_ids[0];
                    const ref = firstSid ? sessionMap.get(firstSid) : undefined;
                    const sourceLabel =
                      vn.device || (ref ? formatKindLabel(ref.kind) : "语音备忘");
                    const timeLabel = vn.recorded_at || ref?.clock_label || "";
                    return (
                      <article key={`${idx}-${vn.text.slice(0, 16)}`} className="dg-quote-card">
                        <div>
                          <span className="dg-quote-mark" aria-hidden="true">
                            “
                          </span>
                          <p className="dg-quote-copy">{vn.text}</p>
                        </div>
                        <div className="dg-quote-foot tabular-nums">
                          <span>
                            {sourceLabel}
                            {timeLabel ? ` · ${timeLabel}` : ""}
                          </span>
                          {firstSid ? (
                            <button
                              type="button"
                              className="dg-quote-link"
                              onClick={() =>
                                void navigate({ route: "sessions", sessionId: firstSid })
                              }
                            >
                              原音 →
                            </button>
                          ) : null}
                        </div>
                      </article>
                    );
                  })}
                </div>
              ) : (
                <div className="dg-quiet-empty">本周期暂无语音备忘闪念。</div>
              )}
            </div>

            {/* Right Companion Column */}
            <aside>
              {/* Interactive Follow-ups Ledger */}
              <section className="dg-side-module" aria-label="待跟进承诺">
                <div className="dg-sec-head">
                  <h2 className="dg-sec-title">待跟进承诺</h2>
                  <Badge tone="neutral">
                    {doneFollowups}/{digestContent.follow_ups.length}
                  </Badge>
                </div>

                {digestContent.follow_ups.length > 0 ? (
                  digestContent.follow_ups.map((item, idx) => {
                    const key = buildFollowupKey(effectiveResp.period_key, item);
                    const checked = Boolean(checkedFollowups[key]);
                    const firstSid = item.session_ids[0];
                    const firstSess = firstSid ? sessionMap.get(firstSid) : undefined;
                    return (
                      <div key={`${key}-${idx}`} className="dg-todo-row">
                        <button
                          type="button"
                          role="checkbox"
                          aria-checked={checked}
                          aria-label={`标记承诺完成：${item.text.slice(0, 20)}`}
                          className="dg-check-btn"
                          onClick={() => handleToggleFollowup(item)}
                        >
                          {checked ? <Check size={11} /> : null}
                        </button>
                        <div className="dg-todo-body">
                          <div
                            className={
                              checked ? "dg-todo-text dg-todo-text-done" : "dg-todo-text"
                            }
                          >
                            {item.text}
                          </div>
                          <div className="dg-todo-meta">
                            {item.owner ? <Badge tone="neutral">{item.owner}</Badge> : null}
                            {item.due ? <Badge tone="neutral">{item.due}</Badge> : null}
                            {firstSid ? (
                              <button
                                type="button"
                                className="dg-inline-link"
                                title={firstSess ? firstSess.title : firstSid}
                                onClick={() =>
                                  void navigate({ route: "sessions", sessionId: firstSid })
                                }
                              >
                                {firstSess?.clock_label ? `${firstSess.clock_label} 原音` : "查看原音"}
                              </button>
                            ) : null}
                          </div>
                        </div>
                      </div>
                    );
                  })
                ) : (
                  <div className="dg-quiet-empty">本周期暂无明确的待跟进或口头承诺。</div>
                )}
              </section>

              {/* Top Speakers Companion Module */}
              <section className="dg-side-module" aria-label="高频参与人">
                <div className="dg-sec-head">
                  <h2 className="dg-sec-title">
                    {period === "weekly" ? "本周对话人" : "今日对话人"}
                  </h2>
                  <span className="dg-sec-sub">点击查相关会话</span>
                </div>

                {digestContent.top_speakers.length > 0 ? (
                  digestContent.top_speakers.map((sp) => {
                    const speakerParam = sp.speaker_id || sp.display_name || sp.speaker_label;
                    const barWidth = Math.max(4, Math.min(100, Math.round(sp.ratio * 100)));
                    return (
                      <button
                        key={`${sp.speaker_id || sp.speaker_label}-${sp.display_name}`}
                        type="button"
                        className="dg-spk-row"
                        onClick={() =>
                          void navigate({
                            route: "sessions",
                            query: { speaker: speakerParam },
                          })
                        }
                      >
                        <div className="dg-spk-head">
                          <span className="dg-spk-name-wrap">
                            <span className="dg-spk-name truncate">{sp.display_name}</span>
                            {sp.is_self ? <Badge tone="ok">本人</Badge> : null}
                          </span>
                          <span className="dg-spk-stat tabular-nums">
                            {sp.session_count} 场 · {formatDurationCompact(sp.talk_duration_ms)}
                          </span>
                        </div>
                        <svg
                          className="dg-spk-bar-svg"
                          viewBox="0 0 100 4"
                          preserveAspectRatio="none"
                          aria-hidden="true"
                        >
                          <rect x="0" y="0" width="100" height="4" className="dg-spk-track" />
                          <rect
                            x="0"
                            y="0"
                            width={barWidth}
                            height="4"
                            className={sp.is_self ? "dg-spk-fill-self" : "dg-spk-fill"}
                          />
                        </svg>
                      </button>
                    );
                  })
                ) : (
                  <div className="dg-quiet-empty">本周期暂无可统计的说话人分布。</div>
                )}
              </section>
            </aside>
          </div>
        </>
      )}

      {/* Markdown Export Preview Dialog */}
      <Dialog open={previewOpen} onOpenChange={setPreviewOpen}>
        <DialogBackdrop />
        <DialogContent className="p-5">
          <div className="flex items-start justify-between gap-3">
            <div>
              <DialogTitle>Markdown 导出预览</DialogTitle>
              <DialogDescription className="mt-1">
                {exportFilename} · 可直接粘贴至 Obsidian / 飞书 / 个人笔记
              </DialogDescription>
            </div>
            <DialogClose />
          </div>

          <pre className="dg-md-pre mt-4" data-testid="digest-markdown-preview">
            {markdownText}
          </pre>

          <div className="mt-4 flex items-center justify-end gap-2">
            <Button
              variant="secondary"
              size="sm"
              onClick={() => {
                handleDownloadMarkdown();
                setPreviewOpen(false);
              }}
            >
              <Download size={13} />
              <span>下载 .md</span>
            </Button>
            <Button
              variant="primary"
              size="sm"
              onClick={async () => {
                const ok = await copyTextToClipboard(markdownText);
                setPreviewOpen(false);
                if (ok) notify.success("已复制完整 Markdown 原文");
              }}
            >
              <Copy size={13} />
              <span>复制全文</span>
            </Button>
          </div>
        </DialogContent>
      </Dialog>
    </div>
  );
}
