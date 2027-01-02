import { createAgent, registerTools } from "@ui-sdk/react/agent";
import type { NavigateTarget } from "./router";
import type { RailTab, RouteId } from "./types";

export interface HeardAgentStateSnapshot {
  authenticated: boolean;
  route: RouteId;
  sessionId?: string;
  query: Record<string, string>;
  hash: string;
  railTab: RailTab;
  railCollapsed: boolean;
  pendingDraftsCount: number;
  banners: {
    asrUnconfiguredVisible: boolean;
    budgetTrippedVisible: boolean;
  };
}

export interface HeardAgentBridge {
  agent: ReturnType<typeof createAgent>;
  getState: () => HeardAgentStateSnapshot;
  navigate: (target: NavigateTarget | string) => Promise<boolean>;
}

// Create the UI SDK agent before React renders so it observes every component on mount.
export const uiSdkAgent = createAgent({
  allow: (step) => !step.confirm,
});

let currentSnapshot: HeardAgentStateSnapshot = {
  authenticated: false,
  route: "sessions",
  sessionId: undefined,
  query: {},
  hash: "#/sessions",
  railTab: "memories",
  railCollapsed: false,
  pendingDraftsCount: 0,
  banners: {
    asrUnconfiguredVisible: false,
    budgetTrippedVisible: false,
  },
};

let navigateImpl: (target: NavigateTarget | string) => Promise<boolean> = async () => false;
let webMcpUnregister: (() => void) | null = null;

declare global {
  interface Window {
    __HEARD_AGENT__?: HeardAgentBridge;
  }
}

export function initHeardAgentBridge(): HeardAgentBridge {
  const bridge: HeardAgentBridge = {
    agent: uiSdkAgent,
    getState: () => ({
      ...currentSnapshot,
      query: { ...currentSnapshot.query },
      banners: { ...currentSnapshot.banners },
    }),
    navigate: (target) => navigateImpl(target),
  };

  if (typeof window !== "undefined") {
    window.__HEARD_AGENT__ = bridge;
  }

  if (!webMcpUnregister && typeof document !== "undefined") {
    try {
      webMcpUnregister = registerTools(uiSdkAgent, {
        allow: (step) => !step.confirm,
      });
    } catch {
      // Ignore if browser does not expose WebMCP modelContext.
    }
  }

  return bridge;
}

export function syncHeardAgentState(
  snapshot: HeardAgentStateSnapshot,
  navigate: (target: NavigateTarget | string) => Promise<boolean>,
): void {
  currentSnapshot = snapshot;
  navigateImpl = navigate;
}
