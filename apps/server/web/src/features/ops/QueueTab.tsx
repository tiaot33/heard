import {
  AlertCircle,
  ArrowUpRight,
  ChevronDown,
  ChevronUp,
  Cpu,
  FileAudio,
  Pause,
  Play,
  RotateCw,
} from "lucide-react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { useRouter } from "@/lib/router";
import { notify } from "@/lib/toast";
import type { OpsStatus } from "@/lib/types";
import {
  cancelJob,
  deleteInboxFailed,
  pauseLocalInfer,
  resliceRawRecording,
  resumeLocalInfer,
  retryAllFailedJobs,
  retryInboxFailed,
  retryJob,
  unloadLocalInfer,
  type InboxFailedItem,
  type JobItem,
  type RawRecordingItem,
} from "./ops-api";
import {
  firstLineSummary,
  formatBytes,
  formatDateTimeShort,
  formatDurationHMS,
  formatJobStage,
  formatJobStatusLabel,
  formatJobType,
  formatRawRecordingTitle,
  formatSourceTypeLabel,
  formatSubdirLabel,
  suggestFailedFileFix,
} from "./ops-format";

export interface ConfirmRequest {
  title: string;
  description: string;
  confirmLabel: string;
  tone?: "default" | "danger";
  onConfirm: () => Promise<void>;
}

export type JobFilter = "all" | "processing" | "queued" | "failed" | "done";

export interface QueueTabProps {
  opsStatus: OpsStatus | null;
  jobs: JobItem[];
  jobFilter: JobFilter;
  failedJobsCount: number;
  jobsLoading?: boolean;
  failedFiles: InboxFailedItem[];
  rawRecordings: RawRecordingItem[];
  loading: boolean;
  onJobFilterChange: (next: JobFilter) => void;
  onRefresh: () => Promise<void>;
  onAskConfirm: (req: ConfirmRequest) => void;
}

function JobStatusDot({ status }: { status: string }) {
  const label = formatJobStatusLabel(status);
  if (status === "processing") {
    return (
      <span className="ops-status-inline">
        <span className="ops-dot ops-dot-live" />
        <span>{label}</span>
      </span>
    );
  }
  if (status === "queued") {
    return (
      <span className="ops-status-inline is-warn">
        <span className="ops-dot ops-dot-warn" />
        <span>{label}</span>
      </span>
    );
  }
  if (status === "failed") {
    return (
      <span className="ops-status-inline is-danger">
        <span className="ops-dot ops-dot-danger" />
        <span>{label}</span>
      </span>
    );
  }
  return (
    <span className="ops-status-inline is-muted">
      <span className="ops-dot ops-dot-muted" />
      <span>{label}</span>
    </span>
  );
}

export function QueueTab({
  opsStatus,
  jobs,
  jobFilter,
  failedJobsCount,
  jobsLoading = false,
  failedFiles,
  rawRecordings,
  loading,
  onJobFilterChange,
  onRefresh,
  onAskConfirm,
}: QueueTabProps) {
  const { navigate } = useRouter();
  const [expandedFailed, setExpandedFailed] = useState<Record<string, boolean>>({});
  const [busyKey, setBusyKey] = useState<string>("");

  const li = opsStatus?.local_infer;
  const displayedJobs = jobs;

  const filterBadgeCount = (key: JobFilter): number | null => {
    if (key === "failed") return failedJobsCount;
    if (jobFilter === "all") {
      if (key === "all") return jobs.length;
      return jobs.filter((j) => j.status === key).length;
    }
    if (jobFilter === key) return jobs.length;
    return null;
  };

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

  function handleTogglePauseInfer() {
    if (!li) return;
    if (li.paused) {
      void runAction("infer-resume", async () => {
        const res = await resumeLocalInfer();
        notify.success(
          res.woken_jobs > 0
            ? `已恢复本地推理，已唤醒 ${res.woken_jobs} 条排队任务`
            : "已恢复本地推理节点",
        );
        await onRefresh();
      });
    } else {
      void runAction("infer-pause", async () => {
        const res = await pauseLocalInfer(true);
        notify.info(
          res.aborted_jobs > 0
            ? `已暂停本地推理，${res.aborted_jobs} 条运行中任务已安全回退排队`
            : "已暂停本地推理节点",
        );
        await onRefresh();
      });
    }
  }

  function handleUnloadInfer() {
    void runAction("infer-unload", async () => {
      const res = await unloadLocalInfer();
      notify.success(res.unloaded ? "已卸载本地推理显存模型" : "本地推理节点当前未加载模型");
      await onRefresh();
    });
  }

  function handleRetryAllFailed() {
    void runAction("retry-all", async () => {
      const res = await retryAllFailedJobs();
      notify.success(`已重新入队 ${res.retried_count} 条失败任务`);
      await onRefresh();
    });
  }

  function handleRetryJob(job: JobItem) {
    void runAction(`retry-${job.job_id}`, async () => {
      await retryJob(job.job_id);
      notify.success("任务已重新入队等待处理");
      await onRefresh();
    });
  }

  function handleAskCancelJob(job: JobItem) {
    const label = job.session_title || job.session_id || job.job_id;
    onAskConfirm({
      title: "终止此处理任务？",
      description: `将跳过「${label}」当前排队或执行中的处理任务，原始音频文件不会被删除，后续仍可手动重试。`,
      confirmLabel: "确认终止",
      tone: "danger",
      onConfirm: async () => {
        await cancelJob(job.job_id);
        notify.info("已终止该处理任务");
        await onRefresh();
      },
    });
  }

  function handleRetryFailedFile(file: InboxFailedItem) {
    void runAction(`retry-failed-${file.path}`, async () => {
      await retryInboxFailed(file.name, file.subdir);
      notify.success(`已将「${file.name}」移回收件箱重新入队`);
      await onRefresh();
    });
  }

  function handleAskDeleteFailed(file: InboxFailedItem) {
    onAskConfirm({
      title: "删除收件箱失败音频？",
      description: `将永久删除收件箱隔离区中的「${file.name}」及其伴生 .err / 元数据侧车文件，此操作不可撤销。`,
      confirmLabel: "永久删除",
      tone: "danger",
      onConfirm: async () => {
        await deleteInboxFailed(file.name, file.subdir);
        notify.success(`已清理失败文件「${file.name}」`);
        await onRefresh();
      },
    });
  }

  function handleAskReslice(raw: RawRecordingItem) {
    const name = formatRawRecordingTitle(raw);
    onAskConfirm({
      title: "重新切场此连续录音？",
      description: `将基于原始归档音频重新运行静音切场并生成子会话（「${name}」），保留原有声纹底库。`,
      confirmLabel: "确认重新切场",
      tone: "danger",
      onConfirm: async () => {
        await resliceRawRecording(raw.raw_recording_id);
        notify.success("已提交重新切场任务");
        await onRefresh();
      },
    });
  }

  const renderComputeStrip = () => {
    const configured = Boolean(li && (li.configured || li.active || li.discovered));
    const nodeName = li?.device || (configured ? "本地推理算力节点" : "本地推理节点未接入");
    const stackParts = [li?.asr_backend, li?.aligner_backend].filter(Boolean);
    const modelStack = stackParts.length > 0 ? stackParts.join(" · ") : "使用云端转写流水线";
    const discoveryLabel = li?.discovered
      ? "本机自动发现"
      : li?.configured
        ? "已手动配置"
        : "可选扩展";

    const statusDot = !configured ? (
      <span className="ops-status-inline is-muted is-sm">
        <span className="ops-dot ops-dot-ring" />
        <span>未启用</span>
      </span>
    ) : li?.paused ? (
      <span className="ops-status-inline is-warn is-sm">
        <span className="ops-dot ops-dot-warn" />
        <span>已暂停</span>
      </span>
    ) : !li?.online ? (
      <span className="ops-status-inline is-danger is-sm">
        <span className="ops-dot ops-dot-danger" />
        <span>节点离线</span>
      </span>
    ) : (li?.active_jobs ?? 0) > 0 ? (
      <span className="ops-status-inline is-sm">
        <span className="ops-dot ops-dot-live" />
        <span>推理中</span>
      </span>
    ) : (
      <span className="ops-status-inline is-ok is-sm">
        <span className="ops-dot ops-dot-ok" />
        <span>在线待命</span>
      </span>
    );

    return (
      <>
        {li?.paused ? (
          <div className="ops-paused-strip" role="status">
            <div className="ops-paused-msg">
              <AlertCircle size={14} className="shrink-0" aria-hidden="true" />
              <span>
                本地推理已暂停：录音采集、归档与切片正常运行，恢复后自动继续队列转写。
              </span>
            </div>
            <button
              type="button"
              className="ops-btn ops-btn-secondary ops-btn-sm"
              disabled={busyKey === "infer-resume"}
              onClick={handleTogglePauseInfer}
            >
              <Play size={11} aria-hidden="true" />
              <span>恢复推理</span>
            </button>
          </div>
        ) : null}

        <section className="ops-compute-strip" aria-label="本地推理算力节点">
          <div className="ops-compute-left">
            <div className="ops-icon-tile" aria-hidden="true">
              <Cpu size={16} />
            </div>
            <div className="min-w-0">
              <div className="ops-compute-headline">
                <span className="ops-compute-name">{nodeName}</span>
                {statusDot}
                <span className="ops-sep-dot">·</span>
                <span className="text-xs text-[#71717a]">{discoveryLabel}</span>
                {configured ? (
                  <>
                    <span className="ops-sep-dot">·</span>
                    <span className="text-xs text-[#71717a]">
                      {li?.models_loaded ? "显存已加载" : "显存已释放"}
                    </span>
                  </>
                ) : null}
              </div>
              <div className="ops-compute-subline tabular-nums">
                {li?.url ? (
                  <>
                    <span className="font-mono-code text-[#52525b]">{li.url}</span>
                    <span className="ops-sep-dot">·</span>
                  </>
                ) : null}
                <span>{modelStack}</span>
                {configured ? (
                  <>
                    <span className="ops-sep-dot">·</span>
                    <span>
                      {li?.active_jobs ?? 0} 执行 / {li?.queued_jobs ?? 0} 排队
                    </span>
                    {li?.runtime?.idle_unload_sec ? (
                      <>
                        <span className="ops-sep-dot">·</span>
                        <span>闲置 {li.runtime.idle_unload_sec}s 自动释放</span>
                      </>
                    ) : null}
                  </>
                ) : null}
              </div>
            </div>
          </div>

          {configured ? (
            <div className="ops-compute-actions">
              <button
                type="button"
                className="ops-btn ops-btn-secondary ops-btn-sm"
                disabled={busyKey === "infer-pause" || busyKey === "infer-resume"}
                onClick={handleTogglePauseInfer}
              >
                {li?.paused ? <Play size={11} aria-hidden="true" /> : <Pause size={11} aria-hidden="true" />}
                <span>{li?.paused ? "恢复" : "暂停"}</span>
              </button>
              <button
                type="button"
                className="ops-btn ops-btn-ghost ops-btn-sm"
                disabled={!li?.online || !li?.models_loaded || busyKey === "infer-unload"}
                onClick={handleUnloadInfer}
              >
                卸载显存
              </button>
            </div>
          ) : null}
        </section>
      </>
    );
  };

  const renderJobAction = (job: JobItem) => {
    if (job.status === "failed") {
      return (
        <button
          type="button"
          className="ops-btn ops-btn-secondary ops-btn-sm"
          disabled={busyKey === `retry-${job.job_id}`}
          onClick={() => handleRetryJob(job)}
        >
          <RotateCw size={11} aria-hidden="true" />
          <span>重试</span>
        </button>
      );
    }
    if (job.status === "queued" || job.status === "processing") {
      return (
        <button
          type="button"
          className="ops-btn ops-btn-danger-ghost ops-btn-sm"
          disabled={Boolean(busyKey)}
          onClick={() => handleAskCancelJob(job)}
        >
          终止
        </button>
      );
    }
    if (job.session_id) {
      return (
        <button
          type="button"
          className="ops-btn ops-btn-ghost ops-btn-sm"
          onClick={() => void navigate({ route: "sessions", sessionId: job.session_id })}
        >
          <span>查看</span>
          <ArrowUpRight size={12} aria-hidden="true" />
        </button>
      );
    }
    return <span className="ops-cell-subtle text-xs">—</span>;
  };

  return (
    <>
      {renderComputeStrip()}

      {/* Processing Queue Surface */}
      <section className="ops-surface" aria-label="处理队列任务">
        <div className="ops-section-head">
          <div className="min-w-0">
            <h2 className="ops-section-title">处理队列任务</h2>
            <p className="ops-section-desc">
              点击会话标题直达阅读；失败任务完整保留原始音频与逐字稿，可单条或批量重试。
            </p>
          </div>
          <button
            type="button"
            className="ops-btn ops-btn-secondary ops-btn-sm"
            disabled={failedJobsCount === 0 || busyKey === "retry-all"}
            onClick={handleRetryAllFailed}
          >
            <RotateCw size={11} aria-hidden="true" />
            <span>重试全部失败 ({failedJobsCount})</span>
          </button>
        </div>

        <div className="ops-table-toolbar">
          <div className="ops-linear-filters" role="tablist" aria-label="队列状态筛选">
            {(
              [
                ["all", "全部"],
                ["processing", "执行中"],
                ["queued", "排队中"],
                ["failed", "失败"],
                ["done", "已完成"],
              ] as const
            ).map(([key, label]) => {
              const cnt = filterBadgeCount(key);
              return (
                <button
                  key={key}
                  type="button"
                  role="tab"
                  aria-selected={jobFilter === key}
                  className={cn(
                    "ops-linear-filter-btn tabular-nums",
                    jobFilter === key && "is-active",
                  )}
                  onClick={() => onJobFilterChange(key)}
                >
                  <span>{label}</span>
                  {cnt !== null ? <span className="ops-filter-cnt">{cnt}</span> : null}
                </button>
              );
            })}
          </div>
          <span className="ops-toolbar-meta tabular-nums">
            {jobsLoading ? "正在筛选…" : `显示 ${displayedJobs.length} 条`}
          </span>
        </div>

        {(loading || jobsLoading) && displayedJobs.length === 0 ? (
          <div className="ops-empty-box">正在加载处理队列…</div>
        ) : displayedJobs.length === 0 ? (
          <div className="ops-empty-box">当前筛选条件下暂无队列任务。</div>
        ) : (
          <>
            {/* Desktop Table */}
            <div className="ops-table-desktop">
              <table className="ops-table">
                <thead>
                  <tr>
                    <th>关联会话</th>
                    <th>任务类型</th>
                    <th>状态</th>
                    <th>当前阶段</th>
                    <th>尝试</th>
                    <th>更新</th>
                    <th className="is-right">操作</th>
                  </tr>
                </thead>
                <tbody>
                  {displayedJobs.map((job) => {
                    const displayTitle =
                      job.session_title ||
                      (job.raw_recording_id
                        ? `连续录音切场 · ${job.raw_recording_id.slice(0, 8)}`
                        : job.session_id
                          ? `会话 ${job.session_id.slice(0, 8)}`
                          : `任务 ${job.job_id.slice(0, 8)}`);
                    return (
                      <tr key={job.job_id}>
                        <td className="ops-col-title">
                          {job.session_id ? (
                            <button
                              type="button"
                              className="ops-row-title-link"
                              onClick={() =>
                                void navigate({
                                  route: "sessions",
                                  sessionId: job.session_id,
                                })
                              }
                            >
                              <span className="truncate">{displayTitle}</span>
                            </button>
                          ) : (
                            <span className="ops-row-title-static">{displayTitle}</span>
                          )}
                          {job.last_error ? (
                            <div className="ops-err-inline">
                              <AlertCircle size={12} className="mt-0.5 shrink-0" aria-hidden="true" />
                              <span>{job.last_error}</span>
                            </div>
                          ) : null}
                        </td>
                        <td className="ops-cell-muted">{formatJobType(job.job_type)}</td>
                        <td>
                          <JobStatusDot status={job.status} />
                        </td>
                        <td className="ops-cell-muted">
                          {formatJobStage(job.stage, job.failed_stage)}
                        </td>
                        <td className="tabular-nums ops-cell-subtle">
                          {job.attempts} / {job.max_attempts}
                        </td>
                        <td className="tabular-nums ops-cell-subtle">
                          {formatDateTimeShort(job.updated_at)}
                        </td>
                        <td className="is-right">{renderJobAction(job)}</td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>

            {/* Mobile Cardified Rows */}
            <div className="ops-mob-list">
              {displayedJobs.map((job) => {
                const displayTitle =
                  job.session_title ||
                  (job.raw_recording_id
                    ? `连续录音切场 · ${job.raw_recording_id.slice(0, 8)}`
                    : job.session_id
                      ? `会话 ${job.session_id.slice(0, 8)}`
                      : `任务 ${job.job_id.slice(0, 8)}`);
                return (
                  <article key={job.job_id} className="ops-mob-card-row">
                    {job.session_id ? (
                      <button
                        type="button"
                        className="ops-row-title-link ops-mob-card-title"
                        onClick={() =>
                          void navigate({ route: "sessions", sessionId: job.session_id })
                        }
                      >
                        {displayTitle}
                      </button>
                    ) : (
                      <div className="ops-mob-card-title">{displayTitle}</div>
                    )}
                    <div className="ops-mob-card-meta">
                      <JobStatusDot status={job.status} />
                      <span className="ops-sep-dot">·</span>
                      <span className="ops-cell-muted">{formatJobType(job.job_type)}</span>
                      <span className="ops-sep-dot">·</span>
                      <span className="tabular-nums ops-cell-subtle">
                        {job.attempts}/{job.max_attempts} · {formatDateTimeShort(job.updated_at)}
                      </span>
                    </div>
                    <div className="ops-mob-card-foot">
                      <span className="text-xs text-[#71717a]">
                        {formatJobStage(job.stage, job.failed_stage)}
                      </span>
                      {renderJobAction(job)}
                    </div>
                    {job.last_error ? (
                      <div className="ops-err-inline">
                        <AlertCircle size={12} className="mt-0.5 shrink-0" aria-hidden="true" />
                        <span>{job.last_error}</span>
                      </div>
                    ) : null}
                  </article>
                );
              })}
            </div>
          </>
        )}
      </section>

      {/* Inbox .failed Closure Surface */}
      <section className="ops-surface" aria-label="收件箱失败文件">
        <div className="ops-section-head">
          <div className="min-w-0">
            <h2 className="ops-section-title">
              <span>收件箱失败文件（.failed）</span>
              <span
                className={cn(
                  "ops-count-micro tabular-nums",
                  failedFiles.length > 0 && "is-danger",
                )}
              >
                {failedFiles.length}
              </span>
            </h2>
            <p className="ops-section-desc">
              同名 .err 错误日志已自动聚合至对应音频行，提供排查详情、重新入队或删除闭环。
            </p>
          </div>
        </div>

        {loading && failedFiles.length === 0 ? (
          <div className="ops-empty-box">正在扫描收件箱隔离区…</div>
        ) : failedFiles.length === 0 ? (
          <div className="ops-empty-box">
            收件箱 .failed 目录当前为空，所有入站音频均已正常入库。
          </div>
        ) : (
          <div className="ops-failed-list">
            {failedFiles.map((file) => {
              const isExpanded = Boolean(expandedFailed[file.path]);
              return (
                <div key={file.path} className="ops-failed-entry">
                  <div className="ops-failed-row">
                    <div className="ops-failed-main">
                      <div className="ops-failed-name-line">
                        <span className="ops-failed-icon" aria-hidden="true">
                          <FileAudio size={14} />
                        </span>
                        <span className="ops-failed-filename">{file.name}</span>
                        <span className="ops-cell-subtle text-xs">
                          {formatSubdirLabel(file.subdir)}
                          {file.has_sidecar ? " · 含元数据" : ""}
                        </span>
                      </div>
                      <div className="ops-failed-summary">
                        {firstLineSummary(file.error_message)}
                      </div>
                      <div className="ops-failed-meta tabular-nums">
                        <span>{formatBytes(file.byte_size)}</span>
                        <span>·</span>
                        <span>{formatDateTimeShort(file.modified_at)}</span>
                      </div>
                    </div>

                    <div className="ops-failed-actions">
                      <button
                        type="button"
                        className="ops-btn ops-btn-ghost ops-btn-sm"
                        aria-expanded={isExpanded}
                        onClick={() =>
                          setExpandedFailed((prev) => ({
                            ...prev,
                            [file.path]: !prev[file.path],
                          }))
                        }
                      >
                        <span>{isExpanded ? "收起日志" : "报错详情"}</span>
                        {isExpanded ? (
                          <ChevronUp size={12} aria-hidden="true" />
                        ) : (
                          <ChevronDown size={12} aria-hidden="true" />
                        )}
                      </button>
                      <button
                        type="button"
                        className="ops-btn ops-btn-secondary ops-btn-sm"
                        disabled={busyKey === `retry-failed-${file.path}`}
                        onClick={() => handleRetryFailedFile(file)}
                      >
                        <RotateCw size={11} aria-hidden="true" />
                        <span>重试入队</span>
                      </button>
                      <button
                        type="button"
                        className="ops-btn ops-btn-danger-ghost ops-btn-sm"
                        disabled={Boolean(busyKey)}
                        onClick={() => handleAskDeleteFailed(file)}
                      >
                        删除
                      </button>
                    </div>
                  </div>

                  {isExpanded ? (
                    <div className="ops-failed-trace">
                      <div className="ops-failed-trace-head">
                        <span>聚合错误日志（.err 伴生详情）</span>
                        <span className="font-mono-code">
                          inbox/.failed/{file.path}
                        </span>
                      </div>
                      <pre className="ops-trace-code">
                        {file.error_message?.trim() ||
                          "该失败文件未生成 .err 诊断文本，通常由早期版本或手动移入产生。"}
                      </pre>
                      <div className="ops-trace-tip">
                        <strong>排查建议：</strong>
                        {suggestFailedFileFix(file.error_message)}
                      </div>
                    </div>
                  ) : null}
                </div>
              );
            })}
          </div>
        )}
      </section>

      {/* Raw Continuous Recordings Surface */}
      <section className="ops-surface" aria-label="原始连续录音">
        <div className="ops-section-head">
          <div className="min-w-0">
            <h2 className="ops-section-title">原始连续录音（长录音切场源）</h2>
            <p className="ops-section-desc">
              硬件录音豆或整段连续录制母带，支持在保留原文件与声纹底库前提下重新切场。
            </p>
          </div>
        </div>

        {loading && rawRecordings.length === 0 ? (
          <div className="ops-empty-box">正在加载连续录音母带…</div>
        ) : rawRecordings.length === 0 ? (
          <div className="ops-empty-box">暂无长录音切场母带记录。</div>
        ) : (
          <>
            <div className="ops-table-desktop">
              <table className="ops-table">
                <thead>
                  <tr>
                    <th>连续录音</th>
                    <th>时长</th>
                    <th>归档原文件</th>
                    <th>切出子会话</th>
                    <th className="is-right">操作</th>
                  </tr>
                </thead>
                <tbody>
                  {rawRecordings.map((raw) => (
                    <tr key={raw.raw_recording_id}>
                      <td>
                        <div className="font-medium text-[#09090b]">
                          {formatRawRecordingTitle(raw)}
                        </div>
                        <div className="ops-sub-note tabular-nums">
                          {formatDateTimeShort(raw.started_at)} ·{" "}
                          {formatSourceTypeLabel(raw.source_type)}
                        </div>
                      </td>
                      <td className="tabular-nums ops-cell-muted">
                        {formatDurationHMS(raw.duration_ms)}
                      </td>
                      <td>
                        {raw.archive_exists ? (
                          <span className="ops-status-inline is-ok">
                            <span className="ops-dot ops-dot-ok" />
                            <span>原文件完好</span>
                          </span>
                        ) : (
                          <span className="ops-status-inline is-muted">
                            <span className="ops-dot ops-dot-ring" />
                            <span>原声已清理</span>
                          </span>
                        )}
                      </td>
                      <td className="tabular-nums ops-cell-muted">{raw.episode_count} 场</td>
                      <td className="is-right">
                        <button
                          type="button"
                          className="ops-btn ops-btn-secondary ops-btn-sm"
                          disabled={!raw.archive_exists || Boolean(busyKey)}
                          title={
                            raw.archive_exists
                              ? "基于归档原文件重新切场"
                              : "原始归档文件已被策略清理，无法重新切场"
                          }
                          onClick={() => handleAskReslice(raw)}
                        >
                          重新切场
                        </button>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>

            <div className="ops-mob-list">
              {rawRecordings.map((raw) => (
                <article key={raw.raw_recording_id} className="ops-mob-card-row">
                  <div className="ops-mob-card-title">{formatRawRecordingTitle(raw)}</div>
                  <div className="ops-mob-card-meta">
                    {raw.archive_exists ? (
                      <span className="ops-status-inline is-ok is-sm">
                        <span className="ops-dot ops-dot-ok" />
                        <span>原文件完好</span>
                      </span>
                    ) : (
                      <span className="ops-status-inline is-muted is-sm">
                        <span className="ops-dot ops-dot-ring" />
                        <span>原声已清理</span>
                      </span>
                    )}
                    <span className="ops-sep-dot">·</span>
                    <span className="tabular-nums ops-cell-muted">
                      {formatDurationHMS(raw.duration_ms)}
                    </span>
                    <span className="ops-sep-dot">·</span>
                    <span className="tabular-nums ops-cell-subtle">
                      {raw.episode_count} 场
                    </span>
                  </div>
                  <div className="ops-mob-card-foot">
                    <span className="ops-sub-note tabular-nums">
                      {formatDateTimeShort(raw.started_at)}
                    </span>
                    <button
                      type="button"
                      className="ops-btn ops-btn-secondary ops-btn-sm"
                      disabled={!raw.archive_exists || Boolean(busyKey)}
                      onClick={() => handleAskReslice(raw)}
                    >
                      重新切场
                    </button>
                  </div>
                </article>
              ))}
            </div>
          </>
        )}
      </section>
    </>
  );
}
