import { Suspense, lazy, useCallback, useEffect, useMemo, useState } from "react";
import { Toaster } from "@/components/ui";
import { syncHeardAgentState } from "@/lib/agent";
import {
  clearStoredToken,
  createAudioSession,
  disconnectSession,
  getCapabilities,
  getDraftsCount,
  getStoredToken,
  onUnauthorized,
} from "@/lib/api";
import { RouterProvider, routeToRailTab, useRouter } from "@/lib/router";
import type { Capabilities, RailTab } from "@/lib/types";
import { UnsavedChangesProvider } from "@/lib/unsaved";
import { AppShell } from "./AppShell";
import { AuthScreen } from "./AuthScreen";
import {
  MobileChromeProvider,
  RailSlotProvider,
  ShellProvider,
  type ShellContextValue,
} from "./shell-context";

// Phase 1 modules are strictly isolated by directory and lazy-loaded via stable index exports.
// Each Phase 1 worker replaces only its own feature directory without touching src/app/.
const SessionsPage = lazy(() =>
  import("@/features/sessions").then((m) => ({ default: m.SessionsPage })),
);
const DigestsPage = lazy(() =>
  import("@/features/digests").then((m) => ({ default: m.DigestsPage })),
);
const StatsPage = lazy(() =>
  import("@/features/stats").then((m) => ({ default: m.StatsPage })),
);
const DraftsPage = lazy(() =>
  import("@/features/drafts").then((m) => ({ default: m.DraftsPage })),
);
const SpeakersPage = lazy(() =>
  import("@/features/speakers").then((m) => ({ default: m.SpeakersPage })),
);
const HotwordsPage = lazy(() =>
  import("@/features/hotwords").then((m) => ({ default: m.HotwordsPage })),
);
const SettingsPage = lazy(() =>
  import("@/features/settings").then((m) => ({ default: m.SettingsPage })),
);
const UsagePage = lazy(() =>
  import("@/features/usage").then((m) => ({ default: m.UsagePage })),
);
const OpsPage = lazy(() =>
  import("@/features/ops").then((m) => ({ default: m.OpsPage })),
);
const UploadPage = lazy(() =>
  import("@/features/upload").then((m) => ({ default: m.UploadPage })),
);

type AuthStatus = "checking" | "unauthenticated" | "authenticated";

function RouteSkeleton() {
  return (
    <div className="mx-auto max-w-[780px] py-8 text-sm text-[var(--color-text-muted)]">
      正在加载视图…
    </div>
  );
}

function AuthenticatedWorkspace({
  capabilities,
  setCapabilities,
  onLoggedOut,
}: {
  capabilities: Capabilities | null;
  setCapabilities: (next: Capabilities | null) => void;
  onLoggedOut: (message?: string) => void;
}) {
  const { state, navigate } = useRouter();
  const [railTab, setRailTab] = useState<RailTab>(() => routeToRailTab(state.route) ?? "memories");
  const [railCollapsed, setRailCollapsed] = useState(false);
  const [railSearch, setRailSearch] = useState("");
  const [railFilterOpen, setRailFilterOpen] = useState(false);
  const [uploadOpen, setUploadOpen] = useState(false);
  const [pendingDraftsCount, setPendingDraftsCount] = useState(0);

  // Sync rail tab when navigating to a primary route via hash/command menu/back-forward.
  useEffect(() => {
    const mapped = routeToRailTab(state.route);
    if (mapped) {
      setRailTab(mapped);
    }
    if (state.route === "upload") {
      setUploadOpen(true);
    }
  }, [state.route]);

  const refreshCapabilities = useCallback(async () => {
    try {
      const caps = await getCapabilities();
      setCapabilities(caps);
    } catch {
      // Unauthorized errors are handled globally by onUnauthorized.
    }
  }, [setCapabilities]);

  const refreshPendingDraftsCount = useCallback(async () => {
    try {
      const res = await getDraftsCount("pending_review");
      setPendingDraftsCount(typeof res.count === "number" ? res.count : 0);
    } catch {
      // Non-fatal in minimal fixtures.
    }
  }, []);

  useEffect(() => {
    void refreshPendingDraftsCount();
  }, [refreshPendingDraftsCount, state.route]);

  const disconnect = useCallback(async () => {
    await disconnectSession();
    onLoggedOut("");
  }, [onLoggedOut]);

  const openUploadDrawer = useCallback(() => setUploadOpen(true), []);
  const closeUploadDrawer = useCallback(() => {
    setUploadOpen(false);
    if (state.route === "upload") {
      void navigate({ route: "sessions" }, { replace: true });
    }
  }, [navigate, state.route]);

  const toggleRail = useCallback(() => setRailCollapsed((v) => !v), []);

  // Keep UI SDK / WebMCP agent state bridge synchronized.
  useEffect(() => {
    syncHeardAgentState(
      {
        authenticated: true,
        route: state.route,
        sessionId: state.sessionId,
        query: state.query,
        hash: state.hash,
        railTab,
        railCollapsed,
        pendingDraftsCount,
        banners: {
          asrUnconfiguredVisible: Boolean(
            capabilities && !capabilities.asr_configured && state.route !== "settings",
          ),
          budgetTrippedVisible: Boolean(capabilities?.budget?.tripped),
        },
      },
      navigate,
    );
  }, [
    capabilities,
    navigate,
    pendingDraftsCount,
    railCollapsed,
    railTab,
    state.hash,
    state.query,
    state.route,
    state.sessionId,
  ]);

  const shellValue = useMemo<ShellContextValue>(
    () => ({
      capabilities,
      refreshCapabilities,
      pendingDraftsCount,
      refreshPendingDraftsCount,
      railTab,
      setRailTab,
      railCollapsed,
      setRailCollapsed,
      toggleRail,
      railSearch,
      setRailSearch,
      railFilterOpen,
      setRailFilterOpen,
      uploadOpen,
      openUploadDrawer,
      closeUploadDrawer,
      disconnect,
    }),
    [
      capabilities,
      refreshCapabilities,
      pendingDraftsCount,
      refreshPendingDraftsCount,
      railTab,
      railCollapsed,
      toggleRail,
      railSearch,
      railFilterOpen,
      uploadOpen,
      openUploadDrawer,
      closeUploadDrawer,
      disconnect,
    ],
  );

  function renderCurrentRoute() {
    switch (state.route) {
      case "sessions":
        return <SessionsPage sessionId={state.sessionId} />;
      case "digests":
        return <DigestsPage />;
      case "stats":
        return <StatsPage />;
      case "drafts":
        return <DraftsPage />;
      case "speakers":
        return <SpeakersPage />;
      case "hotwords":
        return <HotwordsPage />;
      case "settings":
        return <SettingsPage />;
      case "usage":
        return <UsagePage />;
      case "ops":
        return <OpsPage subtab={state.opsSubtab ?? "queue"} />;
      case "upload":
        return <UploadPage />;
    }
  }

  return (
    <ShellProvider value={shellValue}>
      <RailSlotProvider>
        <MobileChromeProvider>
          <AppShell>
            <Suspense fallback={<RouteSkeleton />}>{renderCurrentRoute()}</Suspense>
          </AppShell>
        </MobileChromeProvider>
      </RailSlotProvider>
    </ShellProvider>
  );
}

function AppRoot() {
  const { state, navigate } = useRouter();
  const [authStatus, setAuthStatus] = useState<AuthStatus>(() =>
    getStoredToken() ? "checking" : "unauthenticated",
  );
  const [authError, setAuthError] = useState("");
  const [capabilities, setCapabilities] = useState<Capabilities | null>(null);

  const handleLoggedOut = useCallback((message = "") => {
    setCapabilities(null);
    setAuthError(message);
    setAuthStatus("unauthenticated");
  }, []);

  useEffect(() => {
    onUnauthorized((err) => {
      clearStoredToken();
      handleLoggedOut(err.message);
    });
    return () => onUnauthorized(null);
  }, [handleLoggedOut]);

  // Verify persisted token on startup before revealing any console navigation.
  useEffect(() => {
    const stored = getStoredToken();
    if (!stored) {
      setAuthStatus("unauthenticated");
      return;
    }
    let cancelled = false;
    void (async () => {
      try {
        const caps = await getCapabilities(stored);
        try {
          await createAudioSession(stored);
        } catch {
          // Non-fatal in minimal test fixtures.
        }
        if (cancelled) return;
        setCapabilities(caps);
        setAuthError("");
        setAuthStatus("authenticated");
      } catch (err) {
        if (cancelled) return;
        clearStoredToken();
        setCapabilities(null);
        setAuthError(err instanceof Error ? err.message : "访问令牌已失效，请重新登录。");
        setAuthStatus("unauthenticated");
      }
    })();
    return () => {
      cancelled = true;
    };
  }, []);

  // Keep agent bridge updated while unauthenticated too.
  useEffect(() => {
    if (authStatus === "authenticated") return;
    syncHeardAgentState(
      {
        authenticated: false,
        route: state.route,
        sessionId: state.sessionId,
        query: state.query,
        hash: state.hash,
        railTab: "memories",
        railCollapsed: false,
        pendingDraftsCount: 0,
        banners: {
          asrUnconfiguredVisible: false,
          budgetTrippedVisible: false,
        },
      },
      navigate,
    );
  }, [authStatus, navigate, state.hash, state.query, state.route, state.sessionId]);

  if (authStatus === "checking") {
    return (
      <div className="flex min-h-screen w-full items-center justify-center bg-[var(--color-canvas)] text-sm text-[var(--color-text-muted)]">
        正在验证访问令牌…
      </div>
    );
  }

  if (authStatus !== "authenticated") {
    return (
      <AuthScreen
        initialError={authError}
        onAuthenticated={(caps) => {
          setCapabilities(caps);
          setAuthError("");
          setAuthStatus("authenticated");
        }}
      />
    );
  }

  return (
    <AuthenticatedWorkspace
      capabilities={capabilities}
      setCapabilities={setCapabilities}
      onLoggedOut={handleLoggedOut}
    />
  );
}

export function App() {
  return (
    <RouterProvider>
      <UnsavedChangesProvider>
        <AppRoot />
        <Toaster />
      </UnsavedChangesProvider>
    </RouterProvider>
  );
}
