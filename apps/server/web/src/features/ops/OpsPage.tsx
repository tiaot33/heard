import { RefreshCw } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { ConfirmDialog } from "@/components/ui";
import { cn } from "@/lib/cn";
import { useRouter } from "@/lib/router";
import { notify } from "@/lib/toast";
import type { OpsStatus, OpsSubtab } from "@/lib/types";
import { EnginesTab } from "./EnginesTab";
import {
  fetchBackups,
  fetchEmbeddingStatus,
  fetchInboxFailed,
  fetchJobs,
  fetchOpsStatus,
  fetchPullSyncStatus,
  fetchRawRecordings,
  fetchRetentionState,
  fetchStorageBreakdown,
  fetchVoiceprintStatus,
  type BackupInfo,
  type EmbeddingStatusOutput,
  type InboxFailedItem,
  type JobItem,
  type PullSyncSourceStatus,
  type RawRecordingItem,
  type RetentionStateOutput,
  type StorageBreakdown,
  type VoiceprintStatusOutput,
} from "./ops-api";
import { formatClockNow } from "./ops-format";
import { QueueTab, type ConfirmRequest } from "./QueueTab";
import { StorageTab } from "./StorageTab";
import { SyncTab } from "./SyncTab";
import "./ops.css";

export interface OpsPageProps {
  subtab: OpsSubtab;
}

type CanonicalOpsSubtab = "queue" | "storage" | "engines" | "sync";

const OPS_SUBTABS: ReadonlyArray<{
  id: CanonicalOpsSubtab;
  label: string;
  mobileLabel: string;
}> = [
  { id: "queue", label: "处理队列与收件箱", mobileLabel: "队列" },
  { id: "storage", label: "存储与定时清理", mobileLabel: "存储" },
  { id: "engines", label: "索引与声纹维护", mobileLabel: "引擎" },
  { id: "sync", label: "硬件同步", mobileLabel: "同步" },
];

function normalizeSubtab(raw: OpsSubtab): CanonicalOpsSubtab {
  switch (raw) {
    case "storage":
      return "storage";
    case "engines":
    case "compute":
      return "engines";
    case "sync":
      return "sync";
    default:
      return "queue";
  }
}

export function OpsPage({ subtab }: OpsPageProps) {
  const { navigate } = useRouter();
  const activeTab = normalizeSubtab(subtab);

  const [loading, setLoading] = useState(false);
  const [errorMsg, setErrorMsg] = useState("");
  const [lastRefreshed, setLastRefreshed] = useState<string>(() => formatClockNow());
  const [confirmReq, setConfirmReq] = useState<ConfirmRequest | null>(null);

  // Per-subtab isolated state slices (strictly loaded on demand)
  const [opsStatus, setOpsStatus] = useState<OpsStatus | null>(null);
  const [jobs, setJobs] = useState<JobItem[]>([]);
  const [failedFiles, setFailedFiles] = useState<InboxFailedItem[]>([]);
  const [rawRecordings, setRawRecordings] = useState<RawRecordingItem[]>([]);

  const [storage, setStorage] = useState<StorageBreakdown | null>(null);
  const [backups, setBackups] = useState<BackupInfo[]>([]);
  const [retention, setRetention] = useState<RetentionStateOutput | null>(null);

  const [embedding, setEmbedding] = useState<EmbeddingStatusOutput | null>(null);
  const [voiceprint, setVoiceprint] = useState<VoiceprintStatusOutput | null>(null);

  const [syncSources, setSyncSources] = useState<PullSyncSourceStatus[]>([]);

  const loadSeqRef = useRef(0);

  const loadActiveSubtab = useCallback(
    async (tab: CanonicalOpsSubtab, manualRefresh = false) => {
      const seq = ++loadSeqRef.current;
      setLoading(true);
      setErrorMsg("");

      try {
        if (tab === "queue") {
          const [statusRes, jobsRes, failedRes, rawRes] = await Promise.allSettled([
            fetchOpsStatus(manualRefresh),
            fetchJobs(50),
            fetchInboxFailed(),
            fetchRawRecordings(30),
          ]);
          if (seq !== loadSeqRef.current) return;
          if (statusRes.status === "fulfilled") setOpsStatus(statusRes.value);
          if (jobsRes.status === "fulfilled") setJobs(jobsRes.value.jobs ?? []);
          if (failedRes.status === "fulfilled") setFailedFiles(failedRes.value.items ?? []);
          if (rawRes.status === "fulfilled") setRawRecordings(rawRes.value.raw_recordings ?? []);

          const firstErr = [statusRes, jobsRes, failedRes, rawRes].find(
            (r): r is PromiseRejectedResult => r.status === "rejected",
          );
          if (firstErr) {
            setErrorMsg(
              firstErr.reason instanceof Error ? firstErr.reason.message : "部分队列状态拉取失败",
            );
          }
        } else if (tab === "storage") {
          const [stRes, bkRes, retRes] = await Promise.allSettled([
            fetchStorageBreakdown(),
            fetchBackups(),
            fetchRetentionState(),
          ]);
          if (seq !== loadSeqRef.current) return;
          if (stRes.status === "fulfilled") setStorage(stRes.value);
          if (bkRes.status === "fulfilled") setBackups(bkRes.value.backups ?? []);
          if (retRes.status === "fulfilled") setRetention(retRes.value);

          const firstErr = [stRes, bkRes, retRes].find(
            (r): r is PromiseRejectedResult => r.status === "rejected",
          );
          if (firstErr) {
            setErrorMsg(
              firstErr.reason instanceof Error ? firstErr.reason.message : "部分存储数据拉取失败",
            );
          }
        } else if (tab === "engines") {
          const [embRes, vpRes] = await Promise.allSettled([
            fetchEmbeddingStatus(),
            fetchVoiceprintStatus(),
          ]);
          if (seq !== loadSeqRef.current) return;
          if (embRes.status === "fulfilled") setEmbedding(embRes.value);
          if (vpRes.status === "fulfilled") setVoiceprint(vpRes.value);

          const firstErr = [embRes, vpRes].find(
            (r): r is PromiseRejectedResult => r.status === "rejected",
          );
          if (firstErr) {
            setErrorMsg(
              firstErr.reason instanceof Error ? firstErr.reason.message : "引擎状态拉取失败",
            );
          }
        } else {
          const syncRes = await fetchPullSyncStatus();
          if (seq !== loadSeqRef.current) return;
          setSyncSources(syncRes.sources ?? []);
        }
        setLastRefreshed(formatClockNow());
      } catch (err) {
        if (seq !== loadSeqRef.current) return;
        setErrorMsg(err instanceof Error ? err.message : "加载运维状态失败");
      } finally {
        if (seq === loadSeqRef.current) {
          setLoading(false);
        }
      }
    },
    [],
  );

  useEffect(() => {
    void loadActiveSubtab(activeTab, false);
  }, [activeTab, loadActiveSubtab]);

  const handleRefresh = useCallback(async () => {
    await loadActiveSubtab(activeTab, true);
  }, [activeTab, loadActiveSubtab]);

  const queueAlertCount =
    jobs.filter((j) => j.status === "failed").length + failedFiles.length;

  return (
    <div className="ops-wrap">
      <div className="ops-head-row">
        <div>
          <h1 className="ops-h1">运维中心</h1>
          <p className="ops-sub">按子系统独立加载与维护，单页仅保留一枚统一刷新控制。</p>
        </div>

        {/* Mobile-only compact refresh trigger alongside title */}
        <button
          type="button"
          className="ops-btn ops-btn-secondary ops-btn-sm ops-mob-only-btn"
          disabled={loading}
          onClick={() => void handleRefresh()}
          aria-label="刷新当前运维子页"
        >
          <RefreshCw size={12} className={loading ? "ops-spin" : undefined} aria-hidden="true" />
          <span>刷新</span>
        </button>
      </div>

      {/* Desktop 32px Geist 4-Segmented Bar + Single Unified Refresh */}
      <div className="ops-nav-bar">
        <div className="ops-geist-seg" role="tablist" aria-label="运维中心四子标签">
          {OPS_SUBTABS.map((tab) => {
            const active = activeTab === tab.id;
            return (
              <button
                key={tab.id}
                type="button"
                role="tab"
                aria-selected={active}
                className={cn("ops-geist-seg-btn", active && "is-active")}
                onClick={() => void navigate({ route: "ops", opsSubtab: tab.id })}
              >
                <span>{tab.label}</span>
                {tab.id === "queue" && queueAlertCount > 0 ? (
                  <span className="ops-count-micro is-danger tabular-nums">
                    {queueAlertCount}
                  </span>
                ) : null}
              </button>
            );
          })}
        </div>

        <div className="ops-refresh-cluster">
          <span className="ops-refresh-time tabular-nums">更新于 {lastRefreshed}</span>
          <button
            type="button"
            className="ops-btn ops-btn-secondary"
            disabled={loading}
            onClick={() => void handleRefresh()}
          >
            <RefreshCw
              size={13}
              className={loading ? "ops-spin" : undefined}
              aria-hidden="true"
            />
            <span>刷新</span>
          </button>
        </div>
      </div>

      {/* Mobile 4-column Segmented Subtabs */}
      <div className="ops-mob-seg-4" role="tablist" aria-label="移动端运维四子标签">
        {OPS_SUBTABS.map((tab) => {
          const active = activeTab === tab.id;
          return (
            <button
              key={tab.id}
              type="button"
              role="tab"
              aria-selected={active}
              className={cn("ops-mob-seg-btn", active && "is-active")}
              onClick={() => void navigate({ route: "ops", opsSubtab: tab.id })}
            >
              <span>{tab.mobileLabel}</span>
            </button>
          );
        })}
      </div>

      {errorMsg ? (
        <div className="ops-error-strip" role="alert">
          <span>{errorMsg}</span>
          <button
            type="button"
            className="ops-btn ops-btn-secondary ops-btn-sm"
            onClick={() => void handleRefresh()}
          >
            重试
          </button>
        </div>
      ) : null}

      {activeTab === "queue" ? (
        <QueueTab
          opsStatus={opsStatus}
          jobs={jobs}
          failedFiles={failedFiles}
          rawRecordings={rawRecordings}
          loading={loading}
          onRefresh={handleRefresh}
          onAskConfirm={setConfirmReq}
        />
      ) : activeTab === "storage" ? (
        <StorageTab
          storage={storage}
          backups={backups}
          retention={retention}
          loading={loading}
          onRefresh={handleRefresh}
          onAskConfirm={setConfirmReq}
        />
      ) : activeTab === "engines" ? (
        <EnginesTab
          embedding={embedding}
          voiceprint={voiceprint}
          loading={loading}
          onRefresh={handleRefresh}
          onAskConfirm={setConfirmReq}
        />
      ) : (
        <SyncTab
          sources={syncSources}
          loading={loading}
          onRefresh={handleRefresh}
          onAskConfirm={setConfirmReq}
        />
      )}

      <ConfirmDialog
        open={Boolean(confirmReq)}
        onOpenChange={(open) => {
          if (!open) setConfirmReq(null);
        }}
        title={confirmReq?.title ?? ""}
        description={confirmReq?.description}
        confirmLabel={confirmReq?.confirmLabel ?? "确认"}
        tone={confirmReq?.tone ?? "danger"}
        onConfirm={async () => {
          const req = confirmReq;
          setConfirmReq(null);
          if (!req) return;
          try {
            await req.onConfirm();
          } catch (err) {
            notify.error(err instanceof Error ? err.message : "操作失败，请稍后重试");
          }
        }}
        onCancel={() => setConfirmReq(null)}
      />
    </div>
  );
}
