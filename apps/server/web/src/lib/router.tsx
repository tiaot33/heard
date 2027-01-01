import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import type { OpsSubtab, RailTab, RouteId, RouteState } from "./types";

export interface RouteDefinition {
  id: RouteId;
  label: string;
  hash: string;
  keywords: string[];
  description: string;
}

export const ROUTE_DEFINITIONS: readonly RouteDefinition[] = [
  {
    id: "sessions",
    label: "会话记忆",
    hash: "#/sessions",
    keywords: ["sessions", "memories", "transcript", "audio", "会议", "录音", "逐字稿"],
    description: "浏览、检索与回听个人语音会话与 AI 纪要",
  },
  {
    id: "digests",
    label: "记忆简报",
    hash: "#/digests",
    keywords: ["digests", "daily", "weekly", "日报", "周报", "摘要"],
    description: "每日与每周自动聚合的记忆简报与待办",
  },
  {
    id: "stats",
    label: "统计看板",
    hash: "#/stats",
    keywords: ["stats", "analytics", "dashboard", "时长", "分布", "标签"],
    description: "滚动 24 小时 / 7 天 / 30 天语音时长与来源统计",
  },
  {
    id: "drafts",
    label: "草稿审阅",
    hash: "#/drafts",
    keywords: ["drafts", "review", "propose", "审批", "待审"],
    description: "审阅并确认 AI 与声纹提交的改名、标题和纪要草稿",
  },
  {
    id: "speakers",
    label: "说话人与声纹",
    hash: "#/speakers",
    keywords: ["speakers", "voiceprint", "people", "clusters", "人物", "声纹"],
    description: "管理已建档说话人、声纹样本与未归属声纹簇",
  },
  {
    id: "hotwords",
    label: "热词表",
    hash: "#/hotwords",
    keywords: ["hotwords", "vocab", "专有名词", "词表"],
    description: "专有名词与常见误识别变体词表管理",
  },
  {
    id: "settings",
    label: "方案配置",
    hash: "#/settings",
    keywords: ["settings", "pipeline", "asr", "llm", "配置", "模型"],
    description: "识别引擎、LLM 精校、简报与向量模型热切换配置",
  },
  {
    id: "usage",
    label: "费用与用量",
    hash: "#/usage",
    keywords: ["usage", "cost", "budget", "pricing", "账单", "预算"],
    description: "模型用量趋势、费用拆解、单价同步与每日预算熔断",
  },
  {
    id: "ops",
    label: "运维中心",
    hash: "#/ops/queue",
    keywords: ["ops", "queue", "storage", "compute", "sync", "队列", "存储", "同步"],
    description: "处理队列、存储与保留规则、本地推理节点与拉取同步",
  },
];

export const SETTINGS_WORKSPACE_TABS: ReadonlyArray<{
  id: Extract<RouteId, "settings" | "usage" | "ops" | "hotwords">;
  label: string;
  hash: string;
  description: string;
}> = [
  {
    id: "settings",
    label: "方案配置",
    hash: "#/settings",
    description: "识别引擎、LLM 精校与简报模型配置（环境变量锁定 + 未保存保护）",
  },
  {
    id: "usage",
    label: "费用与用量",
    hash: "#/usage",
    description: "趋势图、按模型拆解、单价同步与每日预算熔断",
  },
  {
    id: "ops",
    label: "运维中心",
    hash: "#/ops/queue",
    description: "处理队列（含 .failed 重试/删除）、存储清理、本地引擎与同步状态",
  },
  {
    id: "hotwords",
    label: "热词表",
    hash: "#/hotwords",
    description: "专有名词与常见误识别变体映射，支持即时搜索与撤销删除",
  },
];

export function isSettingsWorkspaceRoute(route: RouteId): boolean {
  return route === "settings" || route === "usage" || route === "ops" || route === "hotwords";
}

export function routeToRailTab(route: RouteId): RailTab | null {
  if (route === "sessions") return "memories";
  if (route === "digests" || route === "stats") return "digests";
  if (route === "speakers") return "people";
  return null;
}

export function getRouteDefinition(route: RouteId): RouteDefinition {
  if (route === "upload") {
    return {
      id: "upload",
      label: "批量上传音频",
      hash: "#/upload",
      keywords: ["upload", "ingest", "上传"],
      description: "将本地音频或录音豆文件上传到 heard 收件箱",
    };
  }
  return ROUTE_DEFINITIONS.find((item) => item.id === route) ?? ROUTE_DEFINITIONS[0];
}

export interface NavigateTarget {
  route: RouteId;
  sessionId?: string;
  opsSubtab?: OpsSubtab;
  query?: Record<string, string | undefined | null>;
}

export function buildHash(target: NavigateTarget | string): string {
  if (typeof target === "string") {
    if (target.startsWith("#/")) return target;
    if (target.startsWith("/")) return `#${target}`;
    return `#/${target}`;
  }

  let pathname = "/sessions";
  switch (target.route) {
    case "sessions":
      pathname = target.sessionId
        ? `/sessions/${encodeURIComponent(target.sessionId)}`
        : "/sessions";
      break;
    case "ops":
      pathname = `/ops/${encodeURIComponent(target.opsSubtab || "queue")}`;
      break;
    default:
      pathname = `/${target.route}`;
      break;
  }

  const params = new URLSearchParams();
  if (target.query) {
    for (const key of Object.keys(target.query).sort()) {
      const val = target.query[key];
      if (val !== undefined && val !== null && val !== "") {
        params.set(key, val);
      }
    }
  }
  const qs = params.toString();
  return `#${pathname}${qs ? `?${qs}` : ""}`;
}

export function parseHash(rawHash: string): RouteState {
  const cleaned = (rawHash || "").trim().replace(/^#/, "");
  const [rawPath = "", rawSearch = ""] = cleaned.split("?");
  const segments = rawPath
    .split("/")
    .map((s) => s.trim())
    .filter(Boolean);

  const query: Record<string, string> = {};
  if (rawSearch) {
    const sp = new URLSearchParams(rawSearch);
    sp.forEach((v, k) => {
      query[k] = v;
    });
  }

  const head = (segments[0] || "sessions").toLowerCase();
  const second = segments[1] ? decodeURIComponent(segments[1]) : undefined;

  let route: RouteId = "sessions";
  let sessionId: string | undefined;
  let opsSubtab: OpsSubtab | undefined;

  switch (head) {
    case "sessions":
      route = "sessions";
      sessionId = second;
      break;
    case "digests":
      route = "digests";
      break;
    case "stats":
      route = "stats";
      break;
    case "drafts":
      route = "drafts";
      break;
    case "speakers":
      route = "speakers";
      break;
    case "hotwords":
      route = "hotwords";
      break;
    case "settings":
      route = "settings";
      break;
    case "usage":
      route = "usage";
      break;
    case "ops":
      route = "ops";
      opsSubtab = (second || "queue") as OpsSubtab;
      break;
    case "upload":
      route = "upload";
      break;
    default:
      route = "sessions";
      break;
  }

  return {
    route,
    sessionId,
    opsSubtab,
    query,
    hash: buildHash({ route, sessionId, opsSubtab, query }),
  };
}

export type NavigationGuard = (next: RouteState, current: RouteState) => boolean | Promise<boolean>;

interface RouterContextValue {
  state: RouteState;
  navigate: (target: NavigateTarget | string, options?: { replace?: boolean }) => Promise<boolean>;
  setQueryParams: (
    updates: Record<string, string | undefined | null>,
    options?: { replace?: boolean },
  ) => Promise<boolean>;
  registerGuard: (guard: NavigationGuard) => () => void;
}

const RouterContext = createContext<RouterContextValue | null>(null);

export function RouterProvider({ children }: { children: ReactNode }) {
  const [state, setState] = useState<RouteState>(() => parseHash(window.location.hash));
  const stateRef = useRef(state);
  stateRef.current = state;

  const guardsRef = useRef<Set<NavigationGuard>>(new Set());
  const internalHashChangeRef = useRef(false);
  const navSeqRef = useRef(0);

  const registerGuard = useCallback((guard: NavigationGuard) => {
    guardsRef.current.add(guard);
    return () => {
      guardsRef.current.delete(guard);
    };
  }, []);

  const runGuards = useCallback(async (next: RouteState, current: RouteState) => {
    if (next.hash === current.hash) return true;
    for (const guard of Array.from(guardsRef.current)) {
      const ok = await guard(next, current);
      if (!ok) return false;
    }
    return true;
  }, []);

  const commitHash = useCallback((nextHash: string, replace = false) => {
    const parsed = parseHash(nextHash);
    if (window.location.hash !== parsed.hash) {
      internalHashChangeRef.current = true;
      if (replace) {
        window.history.replaceState(null, "", parsed.hash);
      } else {
        window.location.hash = parsed.hash;
      }
      queueMicrotask(() => {
        internalHashChangeRef.current = false;
      });
    }
    stateRef.current = parsed;
    setState(parsed);
  }, []);

  const restoreUrlHash = useCallback((targetHash: string) => {
    if (window.location.hash === targetHash) return;
    internalHashChangeRef.current = true;
    window.history.replaceState(null, "", targetHash);
    queueMicrotask(() => {
      internalHashChangeRef.current = false;
    });
  }, []);

  const navigate = useCallback(
    async (target: NavigateTarget | string, options?: { replace?: boolean }) => {
      const nextHash = buildHash(target);
      const next = parseHash(nextHash);
      const seq = ++navSeqRef.current;
      const allowed = await runGuards(next, stateRef.current);
      if (seq !== navSeqRef.current) return false;
      if (!allowed) {
        restoreUrlHash(stateRef.current.hash);
        return false;
      }
      commitHash(next.hash, options?.replace);
      return true;
    },
    [commitHash, restoreUrlHash, runGuards],
  );

  const setQueryParams = useCallback(
    async (
      updates: Record<string, string | undefined | null>,
      options?: { replace?: boolean },
    ) => {
      const cur = stateRef.current;
      const merged: Record<string, string | undefined | null> = { ...cur.query, ...updates };
      return navigate(
        {
          route: cur.route,
          sessionId: cur.sessionId,
          opsSubtab: cur.opsSubtab,
          query: merged,
        },
        options,
      );
    },
    [navigate],
  );

  useEffect(() => {
    if (!window.location.hash) {
      window.history.replaceState(null, "", stateRef.current.hash);
    }
    const handleHashChange = () => {
      if (internalHashChangeRef.current) return;
      const next = parseHash(window.location.hash);
      const prev = stateRef.current;
      if (next.hash === prev.hash) return;
      const seq = ++navSeqRef.current;
      void (async () => {
        const allowed = await runGuards(next, prev);
        // Ignore superseded navigation attempts so an older cancelled guard
        // can never roll back or clobber a newer hashchange / navigate.
        if (seq !== navSeqRef.current) return;
        if (allowed) {
          commitHash(next.hash, true);
        } else {
          // Restore last committed route hash when user cancels leaving a dirty form.
          restoreUrlHash(stateRef.current.hash);
        }
      })();
    };
    window.addEventListener("hashchange", handleHashChange);
    return () => window.removeEventListener("hashchange", handleHashChange);
  }, [commitHash, restoreUrlHash, runGuards]);

  const value = useMemo<RouterContextValue>(
    () => ({ state, navigate, setQueryParams, registerGuard }),
    [state, navigate, setQueryParams, registerGuard],
  );

  return <RouterContext.Provider value={value}>{children}</RouterContext.Provider>;
}

export function useRouter(): RouterContextValue {
  const ctx = useContext(RouterContext);
  if (!ctx) {
    throw new Error("useRouter must be used within RouterProvider");
  }
  return ctx;
}
