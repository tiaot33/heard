import { ArrowUpRight, ChevronDown, RotateCw, Upload, X } from "lucide-react";
import {
  useRef,
  useState,
  useSyncExternalStore,
  type DragEvent,
  type KeyboardEvent,
  type RefObject,
} from "react";
import { cn } from "@/lib/cn";
import { useRouter } from "@/lib/router";
import {
  SUPPORTED_AUDIO_ACCEPT,
  UPLOAD_CHANNEL_OPTIONS,
  UPLOAD_SOURCE_OPTIONS,
  clearCompletedUploads,
  enqueueUploadFiles,
  formatUploadBytes,
  getUploadStoreSnapshot,
  removeUploadItem,
  retryUploadItem,
  startDraftUploads,
  subscribeUploadStore,
  updateUploadDefaults,
  updateUploadItemTitle,
  type UploadFileItem,
} from "./upload-store";
import "./upload.css";

export interface UploadWorkbenchProps {
  fileInputRef?: RefObject<HTMLInputElement | null>;
  onNavigateAway?: () => void;
  idPrefix?: string;
}

export function UploadWorkbench({
  fileInputRef,
  onNavigateAway,
  idPrefix = "upload",
}: UploadWorkbenchProps) {
  const { navigate } = useRouter();
  const internalInputRef = useRef<HTMLInputElement | null>(null);
  const inputRef = fileInputRef ?? internalInputRef;

  const { defaults, items } = useSyncExternalStore(
    subscribeUploadStore,
    getUploadStoreSnapshot,
    getUploadStoreSnapshot,
  );
  const [dragging, setDragging] = useState(false);

  const draftCount = items.filter((it) => it.status === "draft").length;
  const activeCount = items.filter(
    (it) => it.status === "pending" || it.status === "hashing" || it.status === "uploading",
  ).length;
  const queuedCount = items.filter((it) => it.status === "queued").length;
  const dupCount = items.filter((it) => it.status === "duplicate").length;
  const failedCount = items.filter((it) => it.status === "failed").length;

  function triggerFilePicker() {
    inputRef.current?.click();
  }

  function handleDropzoneKeyDown(e: KeyboardEvent<HTMLDivElement>) {
    if (e.key === "Enter" || e.key === " ") {
      e.preventDefault();
      triggerFilePicker();
    }
  }

  function handleDragOver(e: DragEvent<HTMLDivElement>) {
    e.preventDefault();
    if (!dragging) setDragging(true);
  }

  function handleDragLeave(e: DragEvent<HTMLDivElement>) {
    e.preventDefault();
    if (dragging) setDragging(false);
  }

  function handleDrop(e: DragEvent<HTMLDivElement>) {
    e.preventDefault();
    setDragging(false);
    if (e.dataTransfer?.files && e.dataTransfer.files.length > 0) {
      enqueueUploadFiles(e.dataTransfer.files);
    }
  }

  function handleOpenSession(sessionId: string) {
    onNavigateAway?.();
    void navigate({ route: "sessions", sessionId });
  }

  function handleOpenQueue() {
    onNavigateAway?.();
    void navigate({ route: "ops", opsSubtab: "queue" });
  }

  function renderStatusBadge(item: UploadFileItem) {
    if (item.status === "draft") {
      return (
        <span className="upload-status-inline is-muted">
          <span className="upload-dot upload-dot-muted" />
          <span>待上传</span>
        </span>
      );
    }
    if (item.status === "pending") {
      return (
        <span className="upload-status-inline is-muted">
          <span className="upload-dot upload-dot-muted" />
          <span>等待中</span>
        </span>
      );
    }
    if (item.status === "hashing" || item.status === "uploading") {
      return (
        <span className="upload-status-inline tabular-nums">
          <span className="upload-dot upload-dot-live" />
          <span>{item.progress}%</span>
        </span>
      );
    }
    if (item.status === "queued") {
      return (
        <span className="upload-status-inline is-ok">
          <span className="upload-dot upload-dot-ok" />
          <span>已入队</span>
        </span>
      );
    }
    if (item.status === "duplicate") {
      return (
        <span className="upload-status-inline is-warn">
          <span className="upload-dot upload-dot-warn" />
          <span>重复跳过</span>
        </span>
      );
    }
    return (
      <span className="upload-status-inline is-danger">
        <span className="upload-dot upload-dot-danger" />
        <span>上传失败</span>
      </span>
    );
  }

  const summaryParts: string[] = [];
  if (draftCount > 0) summaryParts.push(`${draftCount} 待上传`);
  if (activeCount > 0) summaryParts.push(`${activeCount} 进行中`);
  if (queuedCount > 0) summaryParts.push(`${queuedCount} 已入队`);
  if (dupCount > 0) summaryParts.push(`${dupCount} 重复`);
  if (failedCount > 0) summaryParts.push(`${failedCount} 失败`);

  return (
    <div className="upload-stack">
      <input
        ref={inputRef}
        type="file"
        multiple
        accept={SUPPORTED_AUDIO_ACCEPT}
        className="upload-hidden-input"
        aria-label="选择要批量上传的音频文件"
        onChange={(e) => {
          if (e.target.files && e.target.files.length > 0) {
            enqueueUploadFiles(e.target.files);
          }
          e.target.value = "";
        }}
      />

      {/* Multi-file Drag & Drop Zone */}
      <div
        className={cn("upload-dropzone", dragging && "is-dragging")}
        role="button"
        tabIndex={0}
        onClick={triggerFilePicker}
        onKeyDown={handleDropzoneKeyDown}
        onDragOver={handleDragOver}
        onDragLeave={handleDragLeave}
        onDrop={handleDrop}
      >
        <div className="upload-dropzone-left">
          <div className="upload-icon-tile" aria-hidden="true">
            <Upload size={14} />
          </div>
          <div className="min-w-0">
            <div className="upload-drop-title">拖入多个音频文件，或点击选择</div>
            <div className="upload-drop-sub">WAV / M4A / MP3 / OPUS / OGG / FLAC · 支持多选</div>
          </div>
        </div>
        <span className="upload-btn upload-btn-secondary">选择文件</span>
      </div>

      {/* Pure Chinese Metadata Form (Zero Raw English Enums) */}
      <div className="upload-meta-box">
        <div className="upload-field-grid-2">
          <div>
            <label className="upload-field-label" htmlFor={`${idPrefix}-source`}>
              来源类型
            </label>
            <div className="upload-select-wrap">
              <select
                id={`${idPrefix}-source`}
                className="upload-select"
                value={defaults.sourceType}
                onChange={(e) => updateUploadDefaults({ sourceType: e.target.value })}
              >
                {UPLOAD_SOURCE_OPTIONS.map((opt) => (
                  <option key={opt.value} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
              <ChevronDown size={12} className="upload-select-chevron" aria-hidden="true" />
            </div>
          </div>

          <div>
            <label className="upload-field-label" htmlFor={`${idPrefix}-channel`}>
              声道布局
            </label>
            <div className="upload-select-wrap">
              <select
                id={`${idPrefix}-channel`}
                className="upload-select"
                value={defaults.channelLayout}
                onChange={(e) => updateUploadDefaults({ channelLayout: e.target.value })}
              >
                {UPLOAD_CHANNEL_OPTIONS.map((opt) => (
                  <option key={opt.value} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
              <ChevronDown size={12} className="upload-select-chevron" aria-hidden="true" />
            </div>
          </div>
        </div>

        <div className="upload-tags-row">
          <label className="upload-tags-label" htmlFor={`${idPrefix}-tags`}>
            统一标签
          </label>
          <input
            id={`${idPrefix}-tags`}
            type="text"
            className="upload-input"
            value={defaults.tagsText}
            onChange={(e) => updateUploadDefaults({ tagsText: e.target.value })}
            placeholder="例如：周会, 客户访谈（逗号分隔）"
          />
        </div>
      </div>

      {/* Upload Queue */}
      <div>
        <div className="upload-queue-head">
          <span className="upload-queue-title tabular-nums">上传队列（{items.length}）</span>
          <div className="flex items-center gap-2">
            {summaryParts.length > 0 ? (
              <span className="upload-queue-summary tabular-nums">
                {summaryParts.join(" · ")}
              </span>
            ) : null}
            {draftCount > 0 ? (
              <button
                type="button"
                className="upload-btn upload-btn-primary"
                onClick={() => startDraftUploads()}
              >
                <Upload size={11} aria-hidden="true" />
                <span>开始上传 ({draftCount})</span>
              </button>
            ) : null}
            {queuedCount + dupCount > 0 ? (
              <button
                type="button"
                className="upload-btn upload-btn-ghost upload-btn-link"
                onClick={clearCompletedUploads}
              >
                清空已完成
              </button>
            ) : null}
          </div>
        </div>

        {items.length === 0 ? (
          <div className="upload-empty-hint">
            尚未添加文件。可一次选择或拖入多个录音文件，编辑标题与元数据后点击「开始上传」。
          </div>
        ) : (
          <div className="upload-list-box">
            {items.map((item) => {
              const titleEditable = item.status === "draft" || item.status === "failed";
              const showProgress =
                item.status === "hashing" ||
                item.status === "uploading" ||
                item.status === "failed";
              const barWidth = Math.max(0, Math.min(100, item.progress));

              return (
                <div key={item.id} className="upload-item-row">
                  <div className="upload-item-top">
                    <div className="min-w-0 flex-1">
                      <div className="upload-item-name" title={item.filename}>
                        {item.filename}
                      </div>
                      <div className="upload-item-meta tabular-nums">
                        {formatUploadBytes(item.sizeBytes)}
                        {item.sha256 ? (
                          <>
                            {" "}
                            · SHA-256{" "}
                            <span className="font-mono-code">{item.sha256.slice(0, 12)}</span>
                          </>
                        ) : null}
                      </div>
                    </div>
                    {renderStatusBadge(item)}
                  </div>

                  <input
                    type="text"
                    className="upload-title-input"
                    value={item.title}
                    disabled={!titleEditable}
                    aria-label={`文件 ${item.filename} 的会话标题`}
                    placeholder="自定义会话标题"
                    onChange={(e) => updateUploadItemTitle(item.id, e.target.value)}
                  />

                  {showProgress ? (
                    <svg
                      className="upload-progress-svg"
                      viewBox="0 0 100 3"
                      preserveAspectRatio="none"
                      aria-hidden="true"
                    >
                      <rect className="upload-progress-bg" x="0" y="0" width="100" height="3" rx="1.5" />
                      <rect
                        className={cn(
                          "upload-progress-fill",
                          item.status === "failed" && "is-danger",
                        )}
                        x="0"
                        y="0"
                        width={item.status === "failed" ? Math.max(12, barWidth) : barWidth}
                        height="3"
                        rx="1.5"
                      />
                    </svg>
                  ) : null}

                  <div className="upload-item-foot">
                    <span
                      className={cn("upload-note", item.status === "failed" && "is-danger")}
                      title={item.error || item.note}
                    >
                      {item.error || item.note}
                    </span>

                    {item.status === "draft" ? (
                      <button
                        type="button"
                        className="upload-btn upload-btn-ghost upload-btn-link"
                        aria-label={`移除待上传文件 ${item.filename}`}
                        onClick={() => removeUploadItem(item.id)}
                      >
                        <X size={11} aria-hidden="true" />
                        <span>移除</span>
                      </button>
                    ) : item.status === "queued" ? (
                      item.sessionId ? (
                        <button
                          type="button"
                          className="upload-btn upload-btn-ghost upload-btn-link"
                          onClick={() => handleOpenSession(item.sessionId!)}
                        >
                          <span>直达会话</span>
                          <ArrowUpRight size={11} aria-hidden="true" />
                        </button>
                      ) : (
                        <button
                          type="button"
                          className="upload-btn upload-btn-ghost upload-btn-link"
                          onClick={handleOpenQueue}
                        >
                          <span>查看队列</span>
                          <ArrowUpRight size={11} aria-hidden="true" />
                        </button>
                      )
                    ) : item.status === "duplicate" ? (
                      item.sessionId ? (
                        <button
                          type="button"
                          className="upload-btn upload-btn-ghost upload-btn-link"
                          onClick={() => handleOpenSession(item.sessionId!)}
                        >
                          <span>打开已有</span>
                          <ArrowUpRight size={11} aria-hidden="true" />
                        </button>
                      ) : (
                        <button
                          type="button"
                          className="upload-btn upload-btn-ghost upload-btn-link"
                          onClick={handleOpenQueue}
                        >
                          <span>查看队列</span>
                          <ArrowUpRight size={11} aria-hidden="true" />
                        </button>
                      )
                    ) : item.status === "failed" && item.codec ? (
                      <button
                        type="button"
                        className="upload-btn upload-btn-secondary"
                        onClick={() => retryUploadItem(item.id)}
                      >
                        <RotateCw size={10} aria-hidden="true" />
                        <span>重试</span>
                      </button>
                    ) : null}
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </div>
    </div>
  );
}
