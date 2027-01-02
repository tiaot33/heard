import type { RawRecordingItem, RetentionRule } from "./ops-api";

export function formatBytes(bytes: number): string {
  const n = Number(bytes) || 0;
  if (n <= 0) return "0 B";
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  if (n < 1024 * 1024 * 1024) return `${(n / (1024 * 1024)).toFixed(1)} MB`;
  return `${(n / (1024 * 1024 * 1024)).toFixed(2)} GB`;
}

export function formatDurationHMS(ms: number): string {
  const totalSec = Math.max(0, Math.round((Number(ms) || 0) / 1000));
  const hrs = Math.floor(totalSec / 3600);
  const mins = Math.floor((totalSec % 3600) / 60);
  const secs = totalSec % 60;
  if (hrs > 0) {
    return `${String(hrs).padStart(2, "0")}:${String(mins).padStart(2, "0")}:${String(secs).padStart(2, "0")}`;
  }
  return `${String(mins).padStart(2, "0")}:${String(secs).padStart(2, "0")}`;
}

export function formatDateTimeShort(iso?: string): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  const now = new Date();
  const sameDay =
    d.getFullYear() === now.getFullYear() &&
    d.getMonth() === now.getMonth() &&
    d.getDate() === now.getDate();
  const hhmm = d.toLocaleTimeString("zh-CN", {
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  });
  if (sameDay) return `今天 ${hhmm}`;
  const yesterday = new Date(now);
  yesterday.setDate(now.getDate() - 1);
  if (
    d.getFullYear() === yesterday.getFullYear() &&
    d.getMonth() === yesterday.getMonth() &&
    d.getDate() === yesterday.getDate()
  ) {
    return `昨天 ${hhmm}`;
  }
  return `${d.getMonth() + 1}月${d.getDate()}日 ${hhmm}`;
}

export function formatClockNow(): string {
  return new Date().toLocaleTimeString("zh-CN", {
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
    hour12: false,
  });
}

export function formatJobType(jobType: string): string {
  switch (jobType) {
    case "transcribe":
      return "转写与纪要";
    case "slice":
      return "长录音切场";
    case "voiceprint":
      return "跨场声纹";
    case "rerun_correct":
    case "recorrect":
      return "重跑精校";
    case "rerun_summarize":
    case "resummarize":
      return "重算纪要";
    case "rerun_embed":
    case "reembed":
      return "向量索引";
    default:
      return jobType || "后台任务";
  }
}

export function formatJobStage(stage?: string, failedStage?: string): string {
  const s = (stage || "").trim();
  const mapStage = (code: string): string => {
    switch (code) {
      case "ingested":
        return "已入库排队";
      case "queued":
        return "排队等待中";
      case "asr":
      case "transcribe":
        return "语音转写";
      case "correct":
        return "词级校对";
      case "summarize":
        return "生成纪要";
      case "embed":
        return "写入语义向量";
      case "voiceprint":
      case "cold_start_self":
        return "声纹提取与匹配";
      case "slice":
      case "vad":
        return "静音边界切场";
      case "done":
        return "全文与向量已写入";
      case "cancelled":
        return "已人工终止";
      case "failed":
        return failedStage ? `${mapStage(failedStage)}失败` : "处理失败";
      default:
        return code || "—";
    }
  };
  return mapStage(s);
}

export function formatJobStatusLabel(status: string): string {
  switch (status) {
    case "processing":
      return "执行中";
    case "queued":
      return "排队中";
    case "failed":
      return "失败";
    case "done":
      return "已完成";
    default:
      return status || "未知";
  }
}

export function formatSourceTypeLabel(sourceType: string): string {
  switch (sourceType) {
    case "desktop_macos":
      return "macOS 电脑内录";
    case "desktop_windows":
      return "Windows 电脑内录";
    case "offline_bean":
      return "离线录音豆";
    case "phone_memo":
      return "手机语音备忘录";
    case "phone_call":
      return "手机通话录音";
    case "manual_import":
      return "手动导入";
    default:
      return sourceType || "外部来源";
  }
}

export function formatSubdirLabel(subdir?: string): string {
  switch ((subdir || "").trim().toLowerCase()) {
    case "plaud":
      return "Plaud 同步收件箱";
    case "anker":
      return "Anker 同步收件箱";
    case "":
      return "通用收件箱";
    default:
      return `${subdir} 收件箱`;
  }
}

export function formatRawRecordingTitle(raw: RawRecordingItem): string {
  const device = (raw.device_name || raw.source_app || "").trim().toLowerCase();
  let prefix = formatSourceTypeLabel(raw.source_type);
  if (device === "plaud") prefix = "Plaud 录音豆";
  else if (device === "anker_work" || device === "anker") prefix = "Anker Work 录音豆";

  const orig = (raw.original_filename || "").trim();
  if (orig) {
    const clean = orig.replace(/\.[^/.]+$/, "");
    if (clean.length <= 42) return `${prefix} · ${clean}`;
    return `${prefix} · ${clean.slice(0, 39)}…`;
  }
  return `${prefix} · ${formatDateTimeShort(raw.started_at)} 连续录制`;
}

export function formatSessionKindLabel(kind: string): string {
  switch (kind) {
    case "meeting":
      return "会议";
    case "conversation":
      return "日常对话";
    case "voice_note":
      return "语音备忘";
    case "media_or_noise":
      return "媒体或噪音";
    default:
      return kind;
  }
}

export function formatRetentionRuleScope(rule: RetentionRule): string {
  const parts: string[] = [];
  if (rule.kinds && rule.kinds.length > 0) {
    parts.push(`类型：${rule.kinds.map(formatSessionKindLabel).join(" / ")}`);
  } else {
    parts.push("全部会话类型");
  }
  if (rule.source_types && rule.source_types.length > 0) {
    parts.push(`来源：${rule.source_types.map(formatSourceTypeLabel).join(" / ")}`);
  }
  if (rule.only_self_not_participated) {
    parts.push("仅本人未发言");
  }
  if (rule.exclude_tags && rule.exclude_tags.length > 0) {
    parts.push(`排除标签：${rule.exclude_tags.join("、")}`);
  }
  return parts.join(" · ");
}

export function suggestFailedFileFix(errorMessage?: string): string {
  const msg = (errorMessage || "").toLowerCase();
  if (!msg) {
    return "可尝试点击「重试入队」重新检测，若重复失败请核对原音频是否完整。";
  }
  if (msg.includes("sha256") || msg.includes("meta") || msg.includes("schema")) {
    return "元数据侧车校验未通过，可检查同名 .meta.json 或直接删去坏侧车后重试入队。";
  }
  if (msg.includes("moov") || msg.includes("corrupt") || msg.includes("truncat") || msg.includes("opus") || msg.includes("invalid")) {
    return "音频封装可能未写完或已损坏；建议用 ffmpeg 重新封装后再通过批量上传重新导入，或删除此残缺文件。";
  }
  if (msg.includes("empty") || msg.includes("size")) {
    return "音频文件体积为空或异常，确认来源录音导出完成后可安全删除。";
  }
  return "先查看上方错误日志定位原因，排除外部问题后点击「重试入队」即可重新触发收件箱处理。";
}

export function firstLineSummary(text?: string): string {
  const trimmed = (text || "").trim();
  if (!trimmed) return "收件箱校验或解封装未通过（未附带 .err 诊断详情）";
  const firstLine = trimmed.split(/\r?\n/)[0]?.trim() || trimmed;
  return firstLine.length > 140 ? `${firstLine.slice(0, 137)}…` : firstLine;
}
