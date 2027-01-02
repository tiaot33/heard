import { getStoredToken, localizeApiError } from "@/lib/api";
import { computeFileSHA256 } from "./sha256";

export interface SelectOption {
  value: string;
  label: string;
}

// Pure Chinese labels — zero raw English enum parentheticals
export const UPLOAD_SOURCE_OPTIONS: readonly SelectOption[] = [
  { value: "manual_import", label: "手动导入" },
  { value: "phone_memo", label: "手机语音备忘录" },
  { value: "offline_bean", label: "离线录音豆" },
  { value: "phone_call", label: "手机通话录音" },
  { value: "desktop_macos", label: "macOS 电脑内录" },
  { value: "desktop_windows", label: "Windows 电脑内录" },
];

export const UPLOAD_CHANNEL_OPTIONS: readonly SelectOption[] = [
  { value: "mono_mixed", label: "单声道混合" },
  { value: "stereo_mixed", label: "立体声混合" },
  { value: "dual_me_remote", label: "双轨（左我右远端）" },
];

export const SUPPORTED_AUDIO_ACCEPT = ".wav,.m4a,.mp3,.opus,.ogg,.flac,audio/*";

const EXT_TO_CODEC: Record<string, string> = {
  ".wav": "wav",
  ".m4a": "m4a",
  ".mp3": "mp3",
  ".opus": "opus",
  ".ogg": "ogg_opus",
  ".flac": "flac",
};

// Fixed concurrency limit (2) balances upload throughput against browser memory and LAN bandwidth.
const MAX_CONCURRENT_UPLOADS = 2;

export type UploadItemStatus =
  | "draft"
  | "pending"
  | "hashing"
  | "uploading"
  | "queued"
  | "duplicate"
  | "failed";

export interface UploadDefaults {
  sourceType: string;
  channelLayout: string;
  tagsText: string;
}

export interface UploadFileItem {
  id: string;
  file: File;
  filename: string;
  sizeBytes: number;
  codec: string;
  title: string;
  sourceType: string;
  channelLayout: string;
  tags: string[];
  sha256?: string;
  status: UploadItemStatus;
  progress: number;
  note: string;
  error?: string;
  sessionId?: string;
  rawRecordingId?: string;
  jobId?: string;
}

export interface UploadStoreSnapshot {
  defaults: UploadDefaults;
  items: UploadFileItem[];
}

interface IngestUploadResponse {
  job_id?: string;
  session_id?: string;
  asset_id?: string;
  raw_recording_id?: string;
  role?: string;
  deduplicated?: boolean;
  status?: string;
}

let seqCounter = 0;
let activeCount = 0;
let snapshot: UploadStoreSnapshot = {
  defaults: {
    sourceType: "manual_import",
    channelLayout: "mono_mixed",
    tagsText: "",
  },
  items: [],
};

const listeners = new Set<() => void>();

function emit(): void {
  for (const l of listeners) {
    l();
  }
}

function setState(updater: (prev: UploadStoreSnapshot) => UploadStoreSnapshot): void {
  snapshot = updater(snapshot);
  emit();
}

export function subscribeUploadStore(listener: () => void): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

export function getUploadStoreSnapshot(): UploadStoreSnapshot {
  return snapshot;
}

export function resetUploadStore(): void {
  activeCount = 0;
  seqCounter = 0;
  snapshot = {
    defaults: {
      sourceType: "manual_import",
      channelLayout: "mono_mixed",
      tagsText: "",
    },
    items: [],
  };
  emit();
}

function parseTagsText(raw: string): string[] {
  return raw
    .split(/[,，]/)
    .map((t) => t.trim())
    .filter(Boolean);
}

export function updateUploadDefaults(patch: Partial<UploadDefaults>): void {
  setState((prev) => {
    const nextDefaults = { ...prev.defaults, ...patch };
    const nextTags = parseTagsText(nextDefaults.tagsText);
    // Sync metadata edits onto unstarted draft items only; already-queued/uploading/failed
    // items keep their immutable batch metadata snapshot.
    const nextItems = prev.items.map((item) =>
      item.status === "draft"
        ? {
            ...item,
            sourceType: nextDefaults.sourceType,
            channelLayout: nextDefaults.channelLayout,
            tags: nextTags,
          }
        : item,
    );
    return {
      ...prev,
      defaults: nextDefaults,
      items: nextItems,
    };
  });
}

export function updateUploadItemTitle(id: string, title: string): void {
  setState((prev) => ({
    ...prev,
    items: prev.items.map((item) => (item.id === id ? { ...item, title } : item)),
  }));
}

export function removeUploadItem(id: string): void {
  setState((prev) => ({
    ...prev,
    items: prev.items.filter((item) => item.id !== id),
  }));
}

export function clearCompletedUploads(): void {
  setState((prev) => ({
    ...prev,
    items: prev.items.filter(
      (item) => item.status !== "queued" && item.status !== "duplicate",
    ),
  }));
}

function getFileExtension(filename: string): string {
  const idx = filename.lastIndexOf(".");
  if (idx < 0) return "";
  return filename.slice(idx).toLowerCase();
}

function defaultTitleFromFilename(filename: string): string {
  const idx = filename.lastIndexOf(".");
  const stem = idx > 0 ? filename.slice(0, idx) : filename;
  return stem.replace(/[_]+/g, " ").trim() || filename;
}

export function formatUploadBytes(bytes: number): string {
  const n = Number(bytes) || 0;
  if (n <= 0) return "0 B";
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  if (n < 1024 * 1024 * 1024) return `${(n / (1024 * 1024)).toFixed(1)} MB`;
  return `${(n / (1024 * 1024 * 1024)).toFixed(2)} GB`;
}

export function enqueueUploadFiles(files: FileList | File[]): number {
  const list = Array.from(files);
  if (list.length === 0) return 0;

  const { defaults } = snapshot;
  const snapTags = parseTagsText(defaults.tagsText);

  const additions: UploadFileItem[] = list.map((file) => {
    const ext = getFileExtension(file.name);
    const codec = EXT_TO_CODEC[ext] ?? "";
    const id = `up-${++seqCounter}`;
    if (!codec) {
      return {
        id,
        file,
        filename: file.name,
        sizeBytes: file.size,
        codec: "",
        title: defaultTitleFromFilename(file.name),
        sourceType: defaults.sourceType || "manual_import",
        channelLayout: defaults.channelLayout || "mono_mixed",
        tags: snapTags,
        status: "failed",
        progress: 0,
        note: "不支持的音频格式",
        error: `不支持的文件格式（${ext || "无扩展名"}），仅支持 WAV / M4A / MP3 / OPUS / OGG / FLAC`,
      };
    }
    return {
      id,
      file,
      filename: file.name,
      sizeBytes: file.size,
      codec,
      title: defaultTitleFromFilename(file.name),
      sourceType: defaults.sourceType || "manual_import",
      channelLayout: defaults.channelLayout || "mono_mixed",
      tags: snapTags,
      status: "draft",
      progress: 0,
      note: "可编辑自定义标题与元数据，点击「开始上传」入队",
    };
  });

  setState((prev) => ({
    ...prev,
    items: [...additions, ...prev.items],
  }));

  return additions.length;
}

export function startDraftUploads(): number {
  let started = 0;
  setState((prev) => ({
    ...prev,
    items: prev.items.map((it) => {
      if (it.status !== "draft") return it;
      started += 1;
      return {
        ...it,
        status: "pending",
        progress: 0,
        note: "排队等待计算校验和…",
      };
    }),
  }));
  if (started > 0) {
    pumpUploadQueue();
  }
  return started;
}

export function retryUploadItem(id: string): void {
  const target = snapshot.items.find((it) => it.id === id);
  if (!target || target.status !== "failed" || !target.codec) return;

  setState((prev) => ({
    ...prev,
    items: prev.items.map((it) =>
      it.id === id
        ? {
            ...it,
            status: "pending",
            progress: 0,
            error: undefined,
            note: "等待重新上传…",
          }
        : it,
    ),
  }));
  pumpUploadQueue();
}

function patchItem(id: string, patch: Partial<UploadFileItem>): void {
  setState((prev) => ({
    ...prev,
    items: prev.items.map((it) => (it.id === id ? { ...it, ...patch } : it)),
  }));
}

function uploadFormData(
  formData: FormData,
  onProgress: (ratio: number) => void,
): Promise<IngestUploadResponse> {
  const token = getStoredToken().trim();

  // In Vitest test environments, use fetch so vi.stubGlobal("fetch", ...) intercepts uploads cleanly.
  // In real browsers, use XMLHttpRequest for granular upload byte progress events.
  const useFetch =
    import.meta.env.MODE === "test" || typeof XMLHttpRequest === "undefined";

  if (useFetch) {
    return (async () => {
      const headers = new Headers();
      if (token) headers.set("Authorization", `Bearer ${token}`);
      let resp: Response;
      try {
        resp = await fetch("/api/v1/ingest/upload", {
          method: "POST",
          headers,
          body: formData,
          credentials: "same-origin",
        });
      } catch {
        throw new Error(localizeApiError(0));
      }
      onProgress(1);
      const text = await resp.text();
      let parsed: Record<string, unknown> | null = null;
      if (text.trim()) {
        try {
          parsed = JSON.parse(text) as Record<string, unknown>;
        } catch {
          parsed = null;
        }
      }
      if (!resp.ok) {
        const rawErr = parsed && typeof parsed.error === "string" ? parsed.error : "";
        throw new Error(localizeApiError(resp.status, rawErr));
      }
      return (parsed ?? {}) as IngestUploadResponse;
    })();
  }

  return new Promise<IngestUploadResponse>((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open("POST", "/api/v1/ingest/upload", true);
    if (token) {
      xhr.setRequestHeader("Authorization", `Bearer ${token}`);
    }
    xhr.upload.addEventListener("progress", (evt) => {
      if (evt.lengthComputable && evt.total > 0) {
        onProgress(evt.loaded / evt.total);
      }
    });
    xhr.addEventListener("load", () => {
      let data: Record<string, unknown> | null = null;
      try {
        data = xhr.responseText
          ? (JSON.parse(xhr.responseText) as Record<string, unknown>)
          : null;
      } catch {
        data = null;
      }
      if (xhr.status >= 200 && xhr.status < 300) {
        onProgress(1);
        resolve((data ?? {}) as IngestUploadResponse);
      } else {
        const rawErr = data && typeof data.error === "string" ? data.error : "";
        reject(new Error(localizeApiError(xhr.status, rawErr)));
      }
    });
    xhr.addEventListener("error", () => reject(new Error("网络连接中断，请重试")));
    xhr.addEventListener("timeout", () => reject(new Error("上传超时，请稍后重试")));
    xhr.addEventListener("abort", () => reject(new Error("上传已取消")));
    xhr.send(formData);
  });
}

async function processSingleItem(id: string): Promise<void> {
  const current = snapshot.items.find((it) => it.id === id);
  if (!current) return;

  try {
    let sha256 = current.sha256;
    if (!sha256) {
      patchItem(id, {
        status: "hashing",
        progress: 6,
        note: "正在浏览器内计算 SHA-256…",
      });
      sha256 = await computeFileSHA256(current.file, (ratio) => {
        patchItem(id, {
          progress: Math.max(6, Math.min(35, Math.round(6 + ratio * 29))),
          note: `正在计算 SHA-256 (${Math.round(ratio * 100)}%)…`,
        });
      });
      patchItem(id, { sha256, progress: 36 });
    }

    // Use the item's own snapshotted metadata & title so later batch default edits never mutate this item.
    const latest = snapshot.items.find((it) => it.id === id);
    if (!latest) return;

    const refMs =
      Number.isFinite(latest.file.lastModified) && latest.file.lastModified > 0
        ? latest.file.lastModified
        : Date.now();

    const meta: Record<string, unknown> = {
      schema_version: "1.0",
      source_type: latest.sourceType || "manual_import",
      channel_layout: latest.channelLayout || "mono_mixed",
      codec: latest.codec,
      started_at: new Date(refMs).toISOString(),
      sha256,
    };
    const trimmedTitle = latest.title.trim();
    if (trimmedTitle) {
      meta.title_hint = trimmedTitle;
    }
    if (latest.tags.length > 0) {
      meta.tags = latest.tags;
    }

    const formData = new FormData();
    formData.append("meta", JSON.stringify(meta));
    formData.append("audio", latest.file, latest.filename);

    patchItem(id, {
      status: "uploading",
      progress: 40,
      note: "正在上传到收件箱…",
    });

    const res = await uploadFormData(formData, (ratio) => {
      const pct = Math.max(40, Math.min(98, Math.round(40 + ratio * 58)));
      patchItem(id, {
        progress: pct,
        note: `正在上传到收件箱 (${Math.round(ratio * 100)}%)…`,
      });
    });

    const isRaw = Boolean(res.role === "raw" || (!res.session_id && res.raw_recording_id));
    if (res.deduplicated) {
      patchItem(id, {
        status: "duplicate",
        progress: 100,
        sessionId: res.session_id,
        rawRecordingId: res.raw_recording_id,
        jobId: res.job_id,
        note: "SHA-256 命中已有归档，已自动跳过",
      });
    } else {
      patchItem(id, {
        status: "queued",
        progress: 100,
        sessionId: res.session_id,
        rawRecordingId: res.raw_recording_id,
        jobId: res.job_id,
        note: isRaw ? "长录音已入队等待静音切场" : "已入队等待转写与纪要",
      });
    }
  } catch (err) {
    const msg = err instanceof Error ? err.message : "上传失败，请稍后重试";
    patchItem(id, {
      status: "failed",
      error: msg,
      note: msg,
    });
  }
}

function pumpUploadQueue(): void {
  while (activeCount < MAX_CONCURRENT_UPLOADS) {
    const next = [...snapshot.items].reverse().find((it) => it.status === "pending");
    if (!next) break;
    activeCount += 1;
    // Mark immediately as hashing before spawning async work so the while loop won't pick it twice.
    patchItem(next.id, { status: "hashing", progress: 4, note: "准备计算校验和…" });
    void processSingleItem(next.id).finally(() => {
      activeCount = Math.max(0, activeCount - 1);
      pumpUploadQueue();
    });
  }
}
