import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { App } from "@/app/App";
import { useHideMobileBottomNav } from "@/app/shell-context";
import { ConfirmDialog, Toaster } from "@/components/ui";
import { initHeardAgentBridge } from "@/lib/agent";
import {
  TOKEN_STORAGE_KEY,
  clearStoredToken,
  onUnauthorized,
  saveStoredToken,
} from "@/lib/api";
import { RouterProvider, useRouter } from "@/lib/router";
import { notify } from "@/lib/toast";
import { UnsavedChangesProvider, useUnsavedChangesContext, useUnsavedChangesGuard } from "@/lib/unsaved";

interface MockServerOptions {
  validToken?: string;
  asrConfigured?: boolean;
  budgetTripped?: boolean;
  pendingDraftsCount?: number;
}

function installFetchMock(opts: MockServerOptions = {}) {
  const validToken = opts.validToken ?? "heard-phase0-test-token";
  const asrConfigured = opts.asrConfigured ?? false;
  const budgetTripped = opts.budgetTripped ?? false;
  const pendingDraftsCount = opts.pendingDraftsCount ?? 3;

  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const auth = new Headers(init?.headers).get("Authorization");

      if (url === "/api/v1/web/audio-session" && init?.method === "DELETE") {
        return new Response(JSON.stringify({ ok: true }), { status: 200 });
      }
      if (auth !== `Bearer ${validToken}`) {
        return new Response(JSON.stringify({ error: "unauthorized" }), { status: 401 });
      }
      if (url === "/api/v1/capabilities") {
        return new Response(
          JSON.stringify({
            version: "0.1.7",
            max_upload_bytes: 500_000_000,
            timezone: "Asia/Shanghai",
            asr_configured: asrConfigured,
            asr_backend: asrConfigured ? "seed_asr" : "",
            local_infer_active: false,
            local_infer_online: false,
            llm_configured: false,
            correction_enabled: false,
            embedding_configured: false,
            voiceprint_enabled: true,
            budget: budgetTripped
              ? {
                  daily_cost_limit_usd: 1,
                  daily_cloud_asr_minutes: 60,
                  today_paid_cost_usd: 1.2,
                  today_cloud_asr_ms: 0,
                  today_cloud_asr_minutes: 0,
                  cost_ratio: 1.2,
                  asr_ratio: 0,
                  tripped: true,
                  message: "今日云端费用已达到每日预算上限，已自动熔断。",
                  override_active: false,
                  local_date: "2027-01-02",
                  resumes_at: "2027-01-03T00:00:00+08:00",
                }
              : undefined,
          }),
          { status: 200 },
        );
      }
      if (url === "/api/v1/web/audio-session" && init?.method === "POST") {
        return new Response(
          JSON.stringify({ ok: true, session_id: "as-test", expires_in_seconds: 3600 }),
          { status: 200 },
        );
      }
      if (url.startsWith("/api/v1/drafts/count")) {
        return new Response(
          JSON.stringify({ count: pendingDraftsCount, status: "pending_review" }),
          { status: 200 },
        );
      }
      if (url.startsWith("/api/v1/sessions")) {
        return new Response(JSON.stringify({ sessions: [], has_more: false }), { status: 200 });
      }
      if (url === "/api/v1/speakers") {
        return new Response(JSON.stringify({ speakers: [] }), { status: 200 });
      }
      if (url === "/api/v1/voiceprint/clusters") {
        return new Response(
          JSON.stringify({ enabled: true, threshold: 0.72, total_unmatched: 2, clusters: [{}, {}] }),
          { status: 200 },
        );
      }
      if (url === "/api/v1/hotwords") {
        return new Response(
          JSON.stringify({ hotwords: [{ term: "Silero VAD", created_at: "2027-01-01T00:00:00Z" }] }),
          { status: 200 },
        );
      }
      return new Response(JSON.stringify({}), { status: 200 });
    }),
  );
}

describe("Phase 0 AuthScreen, AppShell, routing, banners, shortcuts & guards", () => {
  beforeEach(() => {
    localStorage.clear();
    sessionStorage.clear();
    clearStoredToken();
    onUnauthorized(null);
    window.location.hash = "#/sessions";
    initHeardAgentBridge();
    notify.dismiss();
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    notify.dismiss();
  });

  it("isolates navigation before login, localizes 401 errors, and enters AppShell on valid token", async () => {
    installFetchMock();
    const user = userEvent.setup();
    render(<App />);

    // Unauthenticated: navigation rail is completely absent.
    expect(screen.queryByLabelText("主导航侧栏")).not.toBeInTheDocument();
    expect(screen.getByText("连接个人语音记忆库")).toBeInTheDocument();

    const input = screen.getByLabelText("访问令牌");
    expect(input).toHaveAttribute("type", "password");

    // Toggle password visibility
    await user.click(screen.getByLabelText("显示令牌"));
    expect(input).toHaveAttribute("type", "text");

    // Toggle remember checkbox and verify localStorage vs sessionStorage guidance updates
    const rememberBox = screen.getByRole("checkbox");
    await user.click(rememberBox);
    expect(screen.getByText(/sessionStorage/)).toBeInTheDocument();
    await user.click(rememberBox);
    expect(screen.getByText(/localStorage/)).toBeInTheDocument();

    // Invalid token -> clear Chinese error, never bare "unauthorized"
    await user.type(input, "wrong-token");
    await user.click(screen.getByRole("button", { name: /验证并进入控制台/ }));

    const alert = await screen.findByTestId("auth-error-banner");
    expect(alert.textContent).toContain("访问令牌无效或已过期");
    expect(alert.textContent).not.toMatch(/\bunauthorized\b/i);

    // Valid token -> lands in AppShell
    await user.clear(input);
    await user.type(input, "heard-phase0-test-token");
    await user.click(screen.getByRole("button", { name: /验证并进入控制台/ }));

    await waitFor(() => {
      expect(screen.getByLabelText("主导航侧栏")).toBeInTheDocument();
    });
    expect(localStorage.getItem(TOKEN_STORAGE_KEY)).toBe("heard-phase0-test-token");
    expect(window.__HEARD_AGENT__?.getState().authenticated).toBe(true);
  });

  it("hides ASR unconfigured banner on #/settings, shows 4-item settings subnav, and opens Upload drawer", async () => {
    installFetchMock({ asrConfigured: false, pendingDraftsCount: 3 });
    saveStoredToken("heard-phase0-test-token", true);
    const user = userEvent.setup();
    render(<App />);

    // ASR banner visible on #/sessions
    await waitFor(() => {
      expect(screen.getByTestId("asr-unconfigured-banner")).toBeInTheDocument();
    });
    expect(await screen.findByTestId("rail-drafts-badge")).toHaveTextContent("3");

    // Navigate to #/settings via banner link -> ASR banner auto-hides, 4-tab settings nav appears
    await user.click(screen.getByRole("button", { name: "前往方案配置 →" }));
    await waitFor(() => {
      expect(window.location.hash).toBe("#/settings");
    });
    expect(screen.queryByTestId("asr-unconfigured-banner")).not.toBeInTheDocument();

    const subnav = screen.getByLabelText("系统设置与运维二级导航");
    expect(subnav).toHaveTextContent("方案配置");
    expect(subnav).toHaveTextContent("费用与用量");
    expect(subnav).toHaveTextContent("运维中心");
    expect(subnav).toHaveTextContent("热词表");

    // Open global upload drawer from rail without leaving #/settings
    const uploadButtons = screen.getAllByRole("button", { name: "上传" });
    await user.click(uploadButtons[0]);
    expect(await screen.findByText("上传音频到收件箱")).toBeInTheDocument();
    expect(window.location.hash).toBe("#/settings");
  });

  it("shows daily budget tripped banner and disconnects cleanly back to AuthScreen", async () => {
    installFetchMock({ asrConfigured: true, budgetTripped: true });
    saveStoredToken("heard-phase0-test-token", true);
    const user = userEvent.setup();
    render(<App />);

    const budgetBanner = await screen.findByTestId("budget-tripped-banner");
    expect(budgetBanner).toHaveTextContent("每日预算上限");
    await user.click(screen.getByRole("button", { name: "前往费用与用量 →" }));
    await waitFor(() => {
      expect(window.location.hash).toBe("#/usage");
    });
    expect(screen.getByText("已在「费用与用量」预算控制区")).toBeInTheDocument();

    // Disconnect clears both storages and returns to standalone AuthScreen
    await user.click(screen.getByRole("button", { name: "已连接，点击断开" }));
    await waitFor(() => {
      expect(screen.getByText("连接个人语音记忆库")).toBeInTheDocument();
    });
    expect(localStorage.getItem(TOKEN_STORAGE_KEY)).toBeNull();
    expect(screen.queryByLabelText("主导航侧栏")).not.toBeInTheDocument();
  });

  it("opens ⌘K command menu, jumps across routes, and supports Toast Undo action", async () => {
    installFetchMock({ asrConfigured: true });
    saveStoredToken("heard-phase0-test-token", false);
    const user = userEvent.setup();
    render(<App />);

    await waitFor(() => {
      expect(screen.getByLabelText("主导航侧栏")).toBeInTheDocument();
    });

    // Open ⌘K Command Menu
    fireEvent.keyDown(window, { key: "k", metaKey: true });
    const cmdInput = await screen.findByPlaceholderText("输入模块名或路由快速跳转…");
    expect(cmdInput).toBeInTheDocument();

    // Jump to #/ops/queue
    await user.click(screen.getByText("运维中心"));
    await waitFor(() => {
      expect(window.location.hash).toBe("#/ops/queue");
    });

    // Floating Toast with Undo action
    const undoSpy = vi.fn();
    act(() => {
      notify.success({ title: "已删除热词「Silero VAD」", onUndo: undoSpy });
    });
    expect(await screen.findByText("已删除热词「Silero VAD」")).toBeInTheDocument();
    await user.click(screen.getByText("撤销"));
    expect(undoSpy).toHaveBeenCalledTimes(1);
  });

  it("intercepts route leave with ConfirmDialog when useUnsavedChangesGuard is dirty", async () => {
    const user = userEvent.setup();
    window.location.hash = "#/settings";

    function DirtyProbe() {
      const { state, navigate } = useRouter();
      const [dirty, setDirty] = useState(true);
      const { pendingPrompt, confirmLeave, cancelLeave } = useUnsavedChangesContext();
      useUnsavedChangesGuard(dirty, {
        title: "配置尚未保存",
        description: "确定要放弃未保存的修改吗？",
      });
      return (
        <div>
          <span data-testid="current-hash">{state.hash}</span>
          <button type="button" onClick={() => void navigate({ route: "sessions" })}>
            去会话页
          </button>
          <button type="button" onClick={() => setDirty(false)}>
            标记已保存
          </button>
          <ConfirmDialog
            open={Boolean(pendingPrompt)}
            title={pendingPrompt?.title ?? ""}
            description={pendingPrompt?.description}
            confirmLabel={pendingPrompt?.confirmLabel}
            cancelLabel={pendingPrompt?.cancelLabel}
            onConfirm={confirmLeave}
            onCancel={cancelLeave}
          />
        </div>
      );
    }

    render(
      <RouterProvider>
        <UnsavedChangesProvider>
          <DirtyProbe />
          <Toaster />
        </UnsavedChangesProvider>
      </RouterProvider>,
    );

    await user.click(screen.getByRole("button", { name: "去会话页" }));
    expect(await screen.findByText("配置尚未保存")).toBeInTheDocument();

    // Cancel keeps current route
    await user.click(screen.getByText("留在此页"));
    expect(screen.getByTestId("current-hash")).toHaveTextContent("#/settings");

    // Confirm completes route change
    await user.click(screen.getByRole("button", { name: "去会话页" }));
    await user.click(await screen.findByText("放弃更改并离开"));
    await waitFor(() => {
      expect(screen.getByTestId("current-hash")).toHaveTextContent("#/sessions");
    });
  });

  it("exposes useHideMobileBottomNav hook for mobile session detail mini-player coordination", async () => {
    installFetchMock({ asrConfigured: true });
    saveStoredToken("heard-phase0-test-token", false);

    // Quick verification that MobileChromeProvider toggles data-hidden on dock cleanly
    function ToggleHarness() {
      const [hide, setHide] = useState(false);
      useHideMobileBottomNav(hide);
      return (
        <button type="button" onClick={() => setHide((v) => !v)}>
          toggle-dock
        </button>
      );
    }

    const { MobileChromeProvider, useMobileChrome } = await import("@/app/shell-context");
    function Observer() {
      const { bottomNavHidden } = useMobileChrome();
      return <span data-testid="dock-hidden">{String(bottomNavHidden)}</span>;
    }

    const user = userEvent.setup();
    render(
      <MobileChromeProvider>
        <ToggleHarness />
        <Observer />
      </MobileChromeProvider>,
    );

    expect(screen.getByTestId("dock-hidden")).toHaveTextContent("false");
    await user.click(screen.getByRole("button", { name: "toggle-dock" }));
    expect(screen.getByTestId("dock-hidden")).toHaveTextContent("true");
    await user.click(screen.getByRole("button", { name: "toggle-dock" }));
    expect(screen.getByTestId("dock-hidden")).toHaveTextContent("false");
  });

  it("allows inline JSX in useRegisterRailSlot without infinite re-renders", async () => {
    const { RailSlotProvider, useRailSlots, useRegisterRailSlot } = await import(
      "@/app/shell-context"
    );
    let registrarRenders = 0;

    function InlineRegistrar() {
      registrarRenders += 1;
      useRegisterRailSlot("memories", <div data-testid="inline-rail-slot">自定义记忆侧栏</div>);
      return <div>main-body</div>;
    }

    function RailReader() {
      const slots = useRailSlots();
      return <aside>{slots.memories ?? "default"}</aside>;
    }

    render(
      <RailSlotProvider>
        <RailReader />
        <InlineRegistrar />
      </RailSlotProvider>,
    );

    expect(await screen.findByTestId("inline-rail-slot")).toHaveTextContent("自定义记忆侧栏");
    expect(registrarRenders).toBeLessThanOrEqual(2);
  });

  it("keeps URL hash and router state synchronized across overlapping back navigations with unsaved guard", async () => {
    const user = userEvent.setup();
    window.location.hash = "#/settings";

    function DirtyOverlapProbe() {
      const { state } = useRouter();
      const { pendingPrompt, confirmLeave, cancelLeave } = useUnsavedChangesContext();
      useUnsavedChangesGuard(true, {
        title: "配置尚未保存",
        description: "确定放弃修改吗？",
      });
      return (
        <div>
          <span data-testid="overlap-state-hash">{state.hash}</span>
          <ConfirmDialog
            open={Boolean(pendingPrompt)}
            title={pendingPrompt?.title ?? ""}
            description={pendingPrompt?.description}
            confirmLabel={pendingPrompt?.confirmLabel}
            cancelLabel={pendingPrompt?.cancelLabel}
            onConfirm={confirmLeave}
            onCancel={cancelLeave}
          />
        </div>
      );
    }

    render(
      <RouterProvider>
        <UnsavedChangesProvider>
          <DirtyOverlapProbe />
        </UnsavedChangesProvider>
      </RouterProvider>,
    );

    // First browser back to #/digests triggers guard prompt #1.
    act(() => {
      window.history.replaceState(null, "", "#/digests");
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });
    expect(await screen.findByText("配置尚未保存")).toBeInTheDocument();

    // Second browser back to #/sessions before answering prompt #1 supersedes guard #1.
    act(() => {
      window.history.replaceState(null, "", "#/sessions");
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });

    // Confirming the active prompt must leave BOTH router state and URL hash at #/sessions.
    await user.click(await screen.findByText("放弃更改并离开"));
    await waitFor(() => {
      expect(screen.getByTestId("overlap-state-hash")).toHaveTextContent("#/sessions");
    });
    expect(window.location.hash).toBe("#/sessions");
  });

  it("restores committed URL hash when browser back is superseded by in-app navigate and then cancelled", async () => {
    const user = userEvent.setup();
    window.location.hash = "#/settings";

    function BackThenInAppProbe() {
      const { state, navigate } = useRouter();
      const { pendingPrompt, confirmLeave, cancelLeave } = useUnsavedChangesContext();
      useUnsavedChangesGuard(true, {
        title: "配置尚未保存",
        description: "确定放弃修改吗？",
      });
      return (
        <div>
          <span data-testid="cancel-sync-state-hash">{state.hash}</span>
          <button type="button" onClick={() => void navigate({ route: "speakers" })}>
            站内跳说话人
          </button>
          <ConfirmDialog
            open={Boolean(pendingPrompt)}
            title={pendingPrompt?.title ?? ""}
            description={pendingPrompt?.description}
            confirmLabel={pendingPrompt?.confirmLabel}
            cancelLabel={pendingPrompt?.cancelLabel}
            onConfirm={confirmLeave}
            onCancel={cancelLeave}
          />
        </div>
      );
    }

    render(
      <RouterProvider>
        <UnsavedChangesProvider>
          <BackThenInAppProbe />
        </UnsavedChangesProvider>
      </RouterProvider>,
    );

    // 1. Browser back changes URL to #/digests and opens unsaved confirm dialog.
    act(() => {
      window.history.replaceState(null, "", "#/digests");
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });
    expect(await screen.findByText("配置尚未保存")).toBeInTheDocument();

    // 2. In-app navigation supersedes the pending back guard while URL is still #/digests.
    await user.click(screen.getByText("站内跳说话人"));
    expect(await screen.findByText("配置尚未保存")).toBeInTheDocument();

    // 3. User clicks "留在此页" -> BOTH router state AND URL hash must return to #/settings.
    await user.click(await screen.findByText("留在此页"));
    await waitFor(() => {
      expect(window.location.hash).toBe("#/settings");
    });
    expect(screen.getByTestId("cancel-sync-state-hash")).toHaveTextContent("#/settings");
  });

  it("provides mobile disconnect control inside Settings workspace", async () => {
    installFetchMock({ asrConfigured: true });
    saveStoredToken("heard-phase0-test-token", true);
    window.location.hash = "#/settings";
    const user = userEvent.setup();
    render(<App />);

    const mobDisconnect = await screen.findByTestId("mobile-disconnect-btn");
    await user.click(mobDisconnect);

    await waitFor(() => {
      expect(screen.getByText("连接个人语音记忆库")).toBeInTheDocument();
    });
    expect(localStorage.getItem(TOKEN_STORAGE_KEY)).toBeNull();
  });

  it("switches desktop rail 3-segment tabs, rail icons, and mobile dock active states without conflicting bg-transparent classes", async () => {
    installFetchMock({ asrConfigured: true, pendingDraftsCount: 2 });
    saveStoredToken("heard-phase0-test-token", true);
    const user = userEvent.setup();
    render(<App />);

    const tabMemories = await screen.findByRole("tab", { name: "记忆" });
    const tabDigests = screen.getByRole("tab", { name: "简报" });
    const tabPeople = screen.getByRole("tab", { name: "人物" });

    // Initial: 记忆 selected, zero conflicting Tailwind bg-transparent / border-0 on segmented tabs
    expect(tabMemories).toHaveAttribute("aria-selected", "true");
    expect(tabDigests).toHaveAttribute("aria-selected", "false");
    expect(tabPeople).toHaveAttribute("aria-selected", "false");
    expect(tabMemories.className).toContain("heard-segmented-tab");
    expect(tabMemories.className).not.toContain("bg-transparent");
    expect(tabMemories.className).not.toContain("border-0");

    // Switch to 简报
    await user.click(tabDigests);
    await waitFor(() => {
      expect(tabDigests).toHaveAttribute("aria-selected", "true");
    });
    expect(tabMemories).toHaveAttribute("aria-selected", "false");
    expect(window.location.hash).toBe("#/digests");
    const dailyBtn = screen.getByRole("button", { name: /每日记忆简报/ });
    expect(dailyBtn).toHaveAttribute("data-active", "true");
    expect(dailyBtn.className).toContain("heard-rail-item");
    expect(dailyBtn.className).not.toContain("bg-transparent");

    // Switch to 人物
    await user.click(tabPeople);
    await waitFor(() => {
      expect(tabPeople).toHaveAttribute("aria-selected", "true");
    });
    expect(tabDigests).toHaveAttribute("aria-selected", "false");
    expect(window.location.hash).toBe("#/speakers");
    const clustersBtn = screen.getByRole("button", { name: /未归属声纹簇/ });
    expect(clustersBtn).toHaveAttribute("data-active", "true");

    // Switch to Settings -> top-right settings icon active without conflicting bg-transparent
    const settingsBtns = screen.getAllByRole("button", { name: "系统设置与运维" });
    await user.click(settingsBtns[0]);
    await waitFor(() => {
      expect(window.location.hash).toBe("#/settings");
    });
    expect(settingsBtns[0]).toHaveAttribute("data-active", "true");
    expect(settingsBtns[0].className).toContain("heard-rail-icon-btn");
    expect(settingsBtns[0].className).not.toContain("bg-transparent");
    expect(settingsBtns[1]).toHaveAttribute("data-active", "true");
    expect(settingsBtns[1].className).not.toContain("bg-transparent");
  });
});
