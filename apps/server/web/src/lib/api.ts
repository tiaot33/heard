import type {
  AudioSessionResponse,
  Capabilities,
  DigestResponse,
  DraftCountResponse,
  HotwordItem,
  ListSessionsOutput,
  OpsStatus,
  SpeakerDirectoryItem,
  UnmatchedClustersOutput,
  VoiceStatsOutput,
} from "./types";

export const TOKEN_STORAGE_KEY = "heard_bearer_token";
export const REMEMBER_STORAGE_KEY = "heard_remember_token";

export class ApiClientError extends Error {
  readonly status: number;
  readonly rawMessage: string;

  constructor(message: string, status: number, rawMessage = "") {
    super(message);
    this.name = "ApiClientError";
    this.status = status;
    this.rawMessage = rawMessage;
  }
}

let inMemoryToken = "";
let authGeneration = 0;
let unauthorizedListener: ((err: ApiClientError) => void) | null = null;

function safeStorage(kind: "local" | "session"): Storage | null {
  try {
    return kind === "local" ? window.localStorage : window.sessionStorage;
  } catch {
    return null;
  }
}

export function getRememberPreference(): boolean {
  const local = safeStorage("local");
  const flag = local?.getItem(REMEMBER_STORAGE_KEY);
  if (flag === "0") return false;
  if (flag === "1") return true;
  return true;
}

export function getStoredToken(): string {
  if (inMemoryToken) return inMemoryToken;
  const session = safeStorage("session");
  const local = safeStorage("local");
  const found =
    session?.getItem(TOKEN_STORAGE_KEY)?.trim() ||
    local?.getItem(TOKEN_STORAGE_KEY)?.trim() ||
    "";
  inMemoryToken = found;
  return found;
}

export function saveStoredToken(token: string, remember: boolean): void {
  const trimmed = token.trim();
  if (!trimmed) {
    clearStoredToken();
    return;
  }
  authGeneration += 1;
  inMemoryToken = trimmed;
  const local = safeStorage("local");
  const session = safeStorage("session");
  if (remember) {
    local?.setItem(TOKEN_STORAGE_KEY, trimmed);
    local?.setItem(REMEMBER_STORAGE_KEY, "1");
    session?.removeItem(TOKEN_STORAGE_KEY);
  } else {
    session?.setItem(TOKEN_STORAGE_KEY, trimmed);
    local?.removeItem(TOKEN_STORAGE_KEY);
    local?.setItem(REMEMBER_STORAGE_KEY, "0");
  }
}

export function clearStoredToken(): void {
  authGeneration += 1;
  inMemoryToken = "";
  const local = safeStorage("local");
  const session = safeStorage("session");
  local?.removeItem(TOKEN_STORAGE_KEY);
  session?.removeItem(TOKEN_STORAGE_KEY);
}

export function onUnauthorized(listener: ((err: ApiClientError) => void) | null): void {
  unauthorizedListener = listener;
}

export function localizeApiError(status: number, rawMessage?: string): string {
  const msg = (rawMessage ?? "").trim();
  const lower = msg.toLowerCase();

  if (status === 401 || lower === "unauthorized" || lower.includes("invalid token")) {
    return "访问令牌无效或已过期，请核对服务端 HEARD_AUTH_TOKEN 配置后重试。";
  }
  if (status === 403) {
    return "当前令牌无权执行此操作，请确认服务端访问权限配置。";
  }
  if (status === 404) {
    return "请求的资源不存在或已被删除。";
  }
  if (status === 410) {
    return "原音频文件已按保留策略清理，逐字稿与纪要内容仍完整保留。";
  }
  if (status === 413) {
    return "上传内容超出服务端允许的最大体积限制。";
  }
  if (status === 429) {
    return "请求过于频繁，请稍后再试。";
  }
  if (status >= 500) {
    return msg ? `服务端处理失败（HTTP ${status}）：${msg}` : `服务端内部错误（HTTP ${status}），请稍后重试。`;
  }
  if (status === 0) {
    return "无法连接到 heard 服务端，请确认服务正在运行后重试。";
  }
  return msg || `请求失败（HTTP ${status}）。`;
}

export interface ApiRequestOptions {
  method?: string;
  body?: unknown;
  headers?: Record<string, string>;
  token?: string;
  signal?: AbortSignal;
  suppressUnauthorizedEvent?: boolean;
}

export async function apiRequest<T>(
  path: string,
  options: ApiRequestOptions = {},
): Promise<T> {
  const token = (options.token ?? getStoredToken()).trim();
  const requestGeneration = authGeneration;
  const headers = new Headers(options.headers);
  if (token) {
    headers.set("Authorization", `Bearer ${token}`);
  }

  let body: BodyInit | undefined;
  if (options.body !== undefined) {
    if (options.body instanceof FormData || typeof options.body === "string") {
      body = options.body;
    } else {
      headers.set("Content-Type", "application/json");
      body = JSON.stringify(options.body);
    }
  }

  let resp: Response;
  try {
    resp = await fetch(path, {
      method: options.method ?? "GET",
      headers,
      body,
      credentials: "same-origin",
      signal: options.signal,
    });
  } catch (err) {
    if (err instanceof DOMException && err.name === "AbortError") {
      throw err;
    }
    throw new ApiClientError(localizeApiError(0), 0, err instanceof Error ? err.message : "");
  }

  const text = await resp.text();
  let parsed: unknown = null;
  if (text.trim()) {
    try {
      parsed = JSON.parse(text);
    } catch {
      parsed = text;
    }
  }

  if (!resp.ok) {
    const rawMsg =
      typeof parsed === "object" && parsed !== null && "error" in parsed
        ? String((parsed as { error?: unknown }).error ?? "")
        : typeof parsed === "string"
          ? parsed
          : "";
    const apiErr = new ApiClientError(
      localizeApiError(resp.status, rawMsg),
      resp.status,
      rawMsg,
    );
    if (
      resp.status === 401 &&
      !options.suppressUnauthorizedEvent &&
      unauthorizedListener &&
      requestGeneration === authGeneration &&
      token !== "" &&
      token === getStoredToken()
    ) {
      unauthorizedListener(apiErr);
    }
    throw apiErr;
  }

  return (parsed ?? {}) as T;
}

export async function createAudioSession(token?: string): Promise<AudioSessionResponse> {
  return apiRequest<AudioSessionResponse>("/api/v1/web/audio-session", {
    method: "POST",
    token,
    suppressUnauthorizedEvent: true,
  });
}

export async function deleteAudioSession(token?: string): Promise<void> {
  try {
    await apiRequest<{ ok: boolean }>("/api/v1/web/audio-session", {
      method: "DELETE",
      token,
      suppressUnauthorizedEvent: true,
    });
  } catch {
    // Best-effort cookie revocation during disconnect.
  }
}

export async function getCapabilities(token?: string): Promise<Capabilities> {
  return apiRequest<Capabilities>("/api/v1/capabilities", {
    token,
    suppressUnauthorizedEvent: Boolean(token),
  });
}

export async function verifyTokenAndConnect(
  rawToken: string,
  remember: boolean,
): Promise<Capabilities> {
  const token = rawToken.trim();
  if (!token) {
    throw new ApiClientError("请输入访问令牌后再连接。", 400, "empty_token");
  }
  const caps = await getCapabilities(token);
  try {
    await createAudioSession(token);
  } catch {
    // Minimal test servers without web audio-session handler shouldn't block login.
  }
  saveStoredToken(token, remember);
  return caps;
}

export async function disconnectSession(): Promise<void> {
  const tok = getStoredToken();
  await deleteAudioSession(tok);
  clearStoredToken();
}

export async function getDraftsCount(status = "pending_review"): Promise<DraftCountResponse> {
  const qs = new URLSearchParams({ status });
  return apiRequest<DraftCountResponse>(`/api/v1/drafts/count?${qs.toString()}`);
}

export async function listSessions(params: {
  limit?: number;
  cursor?: string;
  kind?: string;
  source_type?: string;
  tag?: string;
  include_noise?: boolean;
  include_duplicates?: boolean;
  include_not_participated?: boolean;
} = {}): Promise<ListSessionsOutput> {
  const qs = new URLSearchParams();
  if (params.limit) qs.set("limit", String(params.limit));
  if (params.cursor) qs.set("cursor", params.cursor);
  if (params.kind) qs.set("kind", params.kind);
  if (params.source_type) qs.set("source_type", params.source_type);
  if (params.tag) qs.set("tag", params.tag);
  if (params.include_noise) qs.set("include_noise", "true");
  if (params.include_duplicates) qs.set("include_duplicates", "true");
  if (params.include_not_participated) qs.set("include_not_participated", "true");
  const suffix = qs.toString();
  return apiRequest<ListSessionsOutput>(`/api/v1/sessions${suffix ? `?${suffix}` : ""}`);
}

export async function listSpeakers(): Promise<{ speakers: SpeakerDirectoryItem[] }> {
  return apiRequest<{ speakers: SpeakerDirectoryItem[] }>("/api/v1/speakers");
}

export async function listVoiceprintClusters(): Promise<UnmatchedClustersOutput> {
  return apiRequest<UnmatchedClustersOutput>("/api/v1/voiceprint/clusters");
}

export async function listHotwords(): Promise<{ hotwords: HotwordItem[] }> {
  return apiRequest<{ hotwords: HotwordItem[] }>("/api/v1/hotwords");
}

export async function getDigest(period: "daily" | "weekly" = "daily"): Promise<DigestResponse> {
  const qs = new URLSearchParams({ period });
  return apiRequest<DigestResponse>(`/api/v1/digests?${qs.toString()}`);
}

export async function getVoiceStats(
  granularity: "24h" | "7d" | "30d" = "7d",
  timezone?: string,
): Promise<VoiceStatsOutput> {
  const tz = timezone || Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
  const qs = new URLSearchParams({ granularity, timezone: tz });
  return apiRequest<VoiceStatsOutput>(`/api/v1/stats?${qs.toString()}`);
}

export async function getOpsStatus(): Promise<OpsStatus> {
  return apiRequest<OpsStatus>("/api/v1/ops/status");
}
