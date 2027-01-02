import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ShellProvider, type ShellContextValue } from "@/app/shell-context";
import { ConfirmDialog, Toaster } from "@/components/ui";
import { clearStoredToken, saveStoredToken } from "@/lib/api";
import { RouterProvider, useRouter } from "@/lib/router";
import { notify } from "@/lib/toast";
import { UnsavedChangesProvider, useUnsavedChangesContext } from "@/lib/unsaved";
import { SettingsPage } from "../SettingsPage";
import type { PipelineSettingsResponse } from "../types";

function makeSnapshot(
  overrides: Partial<PipelineSettingsResponse> = {},
): PipelineSettingsResponse {
  return {
    asr_mode: "seed_asr",
    asr_mode_source: "db",
    seed_asr: {
      api_key_configured: true,
      api_key_masked: "••••8f2a",
      api_key_source: "db",
      resource_id: "volc.seedasr.auc",
      resource_id_source: "default",
      base_url: "https://openspeech.bytedance.com",
      base_url_source: "default",
    },
    local_infer: {
      url: "http://127.0.0.1:8090",
      url_source: "default",
      api_key_configured: false,
      api_key_masked: "",
      api_key_source: "default",
      node: {
        configured: true,
        discovered: false,
        active: false,
        online: true,
        url: "http://127.0.0.1:8090",
        device: "Apple M1 Max",
        asr_backend: "VibeVoice-ASR-8bit",
        aligner_backend: "Qwen3-ForcedAligner-0.6B",
        models_loaded: true,
        active_jobs: 0,
        queued_jobs: 0,
        max_queue_size: 4,
        queue_depth: 0,
        paused: false,
        runtime: {
          threads: 4,
          preload: false,
          idle_unload_sec: 600,
          max_upload_bytes: 500_000_000,
          upload_timeout_sec: 300,
          auto_download: false,
        },
      },
    },
    llm: {
      provider: "gemini",
      provider_source: "db",
      base_url: "",
      base_url_source: "default",
      api_key_configured: true,
      api_key_masked: "••••c91e",
      api_key_source: "db",
      model: "gemini-2.5-flash",
      model_source: "db",
      reasoning_effort: "low",
      reasoning_effort_source: "db",
    },
    correction: {
      enabled: true,
      enabled_source: "db",
      audio_grounded: false,
      audio_grounded_source: "default",
      audio_mode: "manual",
      audio_mode_source: "default",
      provider: "",
      provider_effective: "gemini",
      provider_source: "default",
      base_url: "",
      base_url_effective: "",
      base_url_source: "default",
      api_key_configured: false,
      api_key_effective_configured: true,
      api_key_masked: "",
      api_key_source: "default",
      model: "",
      model_effective: "gemini-2.5-flash",
      model_source: "default",
      reasoning_effort: "",
      reasoning_effort_effective: "low",
      reasoning_effort_source: "default",
    },
    readiness: {
      asr_configured: true,
      asr_backend: "seed_asr",
      seed_asr_ready: true,
      local_infer_ready: true,
      llm_ready: true,
      correction_ready: true,
      audio_grounded_ready: false,
    },
    ...overrides,
  };
}

function TestHarness({
  shellOverrides,
}: {
  shellOverrides?: Partial<ShellContextValue>;
}) {
  const { state, navigate } = useRouter();
  const { pendingPrompt, confirmLeave, cancelLeave } = useUnsavedChangesContext();

  const shellValue: ShellContextValue = {
    capabilities: null,
    refreshCapabilities: vi.fn(async () => {}),
    pendingDraftsCount: 0,
    refreshPendingDraftsCount: vi.fn(async () => {}),
    railTab: "memories",
    setRailTab: vi.fn(),
    railCollapsed: false,
    setRailCollapsed: vi.fn(),
    toggleRail: vi.fn(),
    railSearch: "",
    setRailSearch: vi.fn(),
    railFilterOpen: false,
    setRailFilterOpen: vi.fn(),
    uploadOpen: false,
    openUploadDrawer: vi.fn(),
    closeUploadDrawer: vi.fn(),
    disconnect: vi.fn(async () => {}),
    ...shellOverrides,
  };

  return (
    <ShellProvider value={shellValue}>
      <div>
        <button
          type="button"
          data-testid="nav-to-usage"
          onClick={() => void navigate({ route: "usage" })}
        >
          切到费用页
        </button>
        <div data-testid="current-route">{state.route}</div>
        {state.route === "settings" ? <SettingsPage /> : <div>已离开设置页</div>}
      </div>
      <ConfirmDialog
        open={Boolean(pendingPrompt)}
        title={pendingPrompt?.title ?? ""}
        description={pendingPrompt?.description}
        confirmLabel={pendingPrompt?.confirmLabel}
        cancelLabel={pendingPrompt?.cancelLabel}
        tone="danger"
        onConfirm={() => confirmLeave()}
        onCancel={() => cancelLeave()}
      />
      <Toaster />
    </ShellProvider>
  );
}

function renderSettings(shellOverrides?: Partial<ShellContextValue>) {
  window.location.hash = "#/settings";
  return render(
    <RouterProvider>
      <UnsavedChangesProvider>
        <TestHarness shellOverrides={shellOverrides} />
      </UnsavedChangesProvider>
    </RouterProvider>,
  );
}

describe("SettingsPage (Option B)", () => {
  beforeEach(() => {
    localStorage.clear();
    sessionStorage.clear();
    clearStoredToken();
    saveStoredToken("test-token-130", true);
    notify.dismiss();
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    notify.dismiss();
  });

  it("renders unified 3-way ASR radiogroup, orders Step 02 LLM before Step 03 Correction, and reverts expanded UI cleanly", async () => {
    const snap = makeSnapshot();
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        if (String(input) === "/api/v1/settings/pipeline") {
          return new Response(JSON.stringify(snap), { status: 200 });
        }
        return new Response(JSON.stringify({}), { status: 200 });
      }),
    );

    const user = userEvent.setup();
    renderSettings();

    const asrGroup = await screen.findByTestId("asr-mode-radiogroup");
    const radios = within(asrGroup).getAllByRole("radio");
    expect(radios).toHaveLength(3);
    expect(screen.getByTestId("asr-radio-seed_asr")).toHaveAttribute("aria-checked", "true");
    expect(screen.getByTestId("asr-panel-seed_asr")).toBeInTheDocument();

    // Verify Step 02 LLM precedes Step 03 Correction in DOM order.
    const step2 = screen.getByRole("heading", { name: "基础 LLM 配置" });
    const step3 = screen.getByRole("heading", {
      name: "可选增强 · 逐字稿校对与多模态音频精校",
    });
    expect(
      step2.compareDocumentPosition(step3) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();

    // Switch ASR radio to local_infer -> mutually exclusive panel swap
    await user.click(screen.getByTestId("asr-radio-local_infer"));
    expect(screen.getByTestId("asr-radio-local_infer")).toHaveAttribute("aria-checked", "true");
    expect(screen.getByTestId("asr-radio-seed_asr")).toHaveAttribute("aria-checked", "false");
    expect(screen.queryByTestId("asr-panel-seed_asr")).not.toBeInTheDocument();
    expect(screen.getByTestId("asr-panel-local_infer")).toBeInTheDocument();

    // Switch ASR radio to disabled
    await user.click(screen.getByTestId("asr-radio-disabled"));
    expect(screen.getByTestId("asr-radio-disabled")).toHaveAttribute("aria-checked", "true");
    expect(screen.getByTestId("asr-panel-disabled")).toBeInTheDocument();

    // Switch Correction mode to audio_grounded & expand advanced override panel
    await user.click(screen.getByTestId("corr-radio-audio_grounded"));
    expect(screen.getByTestId("audio-trigger-mode-panel")).toBeInTheDocument();
    await user.click(screen.getByTestId("audio-mode-auto"));
    expect(screen.getByTestId("audio-mode-auto")).toHaveAttribute("aria-checked", "true");

    expect(screen.queryByTestId("correction-override-body")).not.toBeInTheDocument();
    await user.click(screen.getByTestId("correction-override-toggle"));
    expect(screen.getByTestId("correction-override-body")).toBeInTheDocument();

    // Click Revert while expanded/switched -> restores both values and collapses advanced panel
    await user.click(screen.getByTestId("settings-revert-btn"));
    expect(screen.getByTestId("asr-radio-seed_asr")).toHaveAttribute("aria-checked", "true");
    expect(screen.getByTestId("corr-radio-text_sparse")).toHaveAttribute("aria-checked", "true");
    expect(screen.queryByTestId("audio-trigger-mode-panel")).not.toBeInTheDocument();
    expect(screen.queryByTestId("correction-override-body")).not.toBeInTheDocument();
    expect(screen.getByTestId("settings-save-btn")).toBeDisabled();
  });

  it("guards dirty form navigation with ConfirmDialog and clears guard after save", async () => {
    const snap = makeSnapshot();
    const putPayloads: unknown[] = [];

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        if (String(input) === "/api/v1/settings/pipeline" && init?.method === "PUT") {
          const parsed = JSON.parse(String(init.body));
          putPayloads.push(parsed);
          return new Response(
            JSON.stringify(
              makeSnapshot({
                correction: {
                  ...snap.correction,
                  enabled: true,
                  audio_grounded: true,
                  audio_mode: "auto",
                },
              }),
            ),
            { status: 200 },
          );
        }
        return new Response(JSON.stringify(snap), { status: 200 });
      }),
    );

    const refreshCaps = vi.fn(async () => {});
    const user = userEvent.setup();
    renderSettings({ refreshCapabilities: refreshCaps });

    await screen.findByTestId("asr-mode-radiogroup");

    // Edit correction mode -> dirty
    await user.click(screen.getByTestId("corr-radio-audio_grounded"));
    await user.click(screen.getByTestId("audio-mode-auto"));
    expect(screen.getByTestId("settings-diff-list")).toHaveTextContent("多模态音频精校");

    // Attempt route navigation -> ConfirmDialog intercepts
    await user.click(screen.getByTestId("nav-to-usage"));
    expect(await screen.findByText("有未保存的方案配置更改")).toBeInTheDocument();
    await user.click(await screen.findByText("留在此页"));
    expect(screen.getByTestId("current-route")).toHaveTextContent("settings");

    // Save -> sends exact flags, calls refreshCapabilities, clears dirty guard
    await user.click(screen.getByTestId("settings-save-btn"));
    await waitFor(() => {
      expect(putPayloads).toHaveLength(1);
    });
    expect(putPayloads[0]).toEqual({
      correction: {
        audio_grounded: true,
        audio_mode: "auto",
      },
    });
    expect(refreshCaps).toHaveBeenCalledTimes(1);

    // Navigating after save proceeds immediately without prompt
    await user.click(screen.getByTestId("nav-to-usage"));
    await waitFor(() => {
      expect(screen.getByTestId("current-route")).toHaveTextContent("usage");
    });
  });

  it("enforces env_locked read-only controls and never echoes plaintext API keys in DOM or input values", async () => {
    const fakeSecret = "sk-heard-super-secret-99887766";
    let savedSnap = makeSnapshot({
      asr_mode_source: "env_locked",
      seed_asr: {
        api_key_configured: true,
        api_key_masked: "••••8f2a",
        api_key_source: "env_locked",
        resource_id: "volc.seedasr.auc",
        resource_id_source: "default",
        base_url: "https://openspeech.bytedance.com",
        base_url_source: "default",
      },
    });

    const putPayloads: unknown[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        if (String(input) === "/api/v1/settings/pipeline" && init?.method === "PUT") {
          const parsed = JSON.parse(String(init.body));
          putPayloads.push(parsed);
          savedSnap = {
            ...savedSnap,
            llm: {
              ...savedSnap.llm,
              api_key_configured: true,
              api_key_masked: "••••7766",
            },
          };
          return new Response(JSON.stringify(savedSnap), { status: 200 });
        }
        return new Response(JSON.stringify(savedSnap), { status: 200 });
      }),
    );

    const user = userEvent.setup();
    renderSettings();

    // Env-locked notice & disabled controls
    expect(await screen.findByTestId("env-locked-notice")).toBeInTheDocument();
    expect(screen.getByTestId("asr-radio-seed_asr")).toBeDisabled();
    expect(screen.getByTestId("asr-radio-local_infer")).toBeDisabled();
    expect(screen.getByTestId("input-seed-api-key")).toBeDisabled();

    // All password inputs start empty
    const llmKeyInput = screen.getByTestId("input-llm-api-key") as HTMLInputElement;
    expect(llmKeyInput.value).toBe("");
    expect(llmKeyInput).toHaveAttribute("type", "password");

    // Type fake secret -> diff preview must NOT leak plaintext key!
    await user.type(llmKeyInput, fakeSecret);
    expect(screen.getByTestId("settings-diff-list").textContent).toContain("将更新密钥");
    expect(screen.getByTestId("settings-diff-list").textContent).not.toContain(fakeSecret);

    // Save -> server returns masked only, input clears to "", zero plaintext anywhere in DOM
    await user.click(screen.getByTestId("settings-save-btn"));
    await waitFor(() => {
      expect(putPayloads).toHaveLength(1);
    });
    expect(putPayloads[0]).toEqual({
      llm: { api_key: fakeSecret },
    });

    await waitFor(() => {
      expect((screen.getByTestId("input-llm-api-key") as HTMLInputElement).value).toBe("");
    });
    expect(document.body.innerHTML).not.toContain(fakeSecret);
    for (const inp of Array.from(document.querySelectorAll("input"))) {
      expect(inp.value).not.toContain(fakeSecret);
    }
    expect(screen.getByText(/••••7766/)).toBeInTheDocument();
  });

  it("preserves legacy ASR mode on unrelated edits and sends explicit asr_mode=disabled when user disables it (Codex P1 #1)", async () => {
    let currentSnap = makeSnapshot({
      asr_mode: "deepgram",
      asr_mode_source: "yaml",
    });
    const putPayloads: unknown[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        if (String(input) === "/api/v1/settings/pipeline" && init?.method === "PUT") {
          const parsed = JSON.parse(String(init.body));
          putPayloads.push(parsed);
          if (parsed.asr_mode) {
            currentSnap = { ...currentSnap, asr_mode: parsed.asr_mode, asr_mode_source: "db" };
          }
          if (parsed.llm?.model) {
            currentSnap = {
              ...currentSnap,
              llm: { ...currentSnap.llm, model: parsed.llm.model },
            };
          }
          return new Response(JSON.stringify(currentSnap), { status: 200 });
        }
        return new Response(JSON.stringify(currentSnap), { status: 200 });
      }),
    );

    const user = userEvent.setup();
    renderSettings();

    // Legacy notice shown; none of the 3 new radios is falsely checked
    expect(await screen.findByTestId("legacy-asr-notice")).toHaveTextContent("deepgram");
    expect(screen.getByTestId("asr-radio-disabled")).toHaveAttribute("aria-checked", "false");
    expect(screen.getByTestId("asr-radio-seed_asr")).toHaveAttribute("aria-checked", "false");
    expect(screen.getByTestId("asr-radio-local_infer")).toHaveAttribute("aria-checked", "false");

    // Edit unrelated LLM model -> save must NOT overwrite asr_mode
    const modelInput = screen.getByLabelText("模型名称");
    await user.clear(modelInput);
    await user.type(modelInput, "gemini-2.5-pro");
    await user.click(screen.getByTestId("settings-save-btn"));
    await waitFor(() => expect(putPayloads).toHaveLength(1));
    expect(putPayloads[0]).toEqual({ llm: { model: "gemini-2.5-pro" } });

    // Explicitly click disabled -> produces diff and sends asr_mode: "disabled"
    await user.click(screen.getByTestId("asr-radio-disabled"));
    expect(screen.getByTestId("settings-diff-list")).toHaveTextContent("暂不启用转写（仅归档）");
    await user.click(screen.getByTestId("settings-save-btn"));
    await waitFor(() => expect(putPayloads).toHaveLength(2));
    expect(putPayloads[1]).toEqual({ asr_mode: "disabled" });
  });

  it("clears stale audio_grounded=true when switching legacy off config to text_sparse (Codex P1 #2)", async () => {
    const legacySnap = makeSnapshot({
      correction: {
        ...makeSnapshot().correction,
        enabled: false,
        enabled_source: "yaml",
        audio_grounded: true,
        audio_grounded_source: "yaml",
      },
    });
    const putPayloads: unknown[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        if (String(input) === "/api/v1/settings/pipeline" && init?.method === "PUT") {
          const parsed = JSON.parse(String(init.body));
          putPayloads.push(parsed);
          return new Response(
            JSON.stringify({
              ...legacySnap,
              correction: { ...legacySnap.correction, enabled: true, audio_grounded: false },
            }),
            { status: 200 },
          );
        }
        return new Response(JSON.stringify(legacySnap), { status: 200 });
      }),
    );

    const user = userEvent.setup();
    renderSettings();

    expect(await screen.findByTestId("corr-radio-off")).toHaveAttribute("aria-checked", "true");
    // Form starts clean despite legacy enabled=false + audio_grounded=true
    expect(screen.getByTestId("settings-save-btn")).toBeDisabled();

    await user.click(screen.getByTestId("corr-radio-text_sparse"));
    await user.click(screen.getByTestId("settings-save-btn"));
    await waitFor(() => expect(putPayloads).toHaveLength(1));
    expect(putPayloads[0]).toEqual({
      correction: {
        enabled: true,
        audio_grounded: false,
      },
    });
  });

  it("explicitly sends correction.enabled=false on first LLM setup and freezes form while saving (Codex P2 #3 & #4)", async () => {
    const freshSnap = makeSnapshot({
      llm: {
        provider: "gemini",
        provider_source: "default",
        base_url: "",
        base_url_source: "default",
        api_key_configured: false,
        api_key_masked: "",
        api_key_source: "default",
        model: "",
        model_source: "default",
        reasoning_effort: "",
        reasoning_effort_source: "default",
      },
      correction: {
        ...makeSnapshot().correction,
        enabled: false,
        enabled_source: "default",
        audio_grounded: false,
        audio_grounded_source: "default",
      },
    });

    const putPayloads: unknown[] = [];
    let resolvePut!: (res: Response) => void;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        if (String(input) === "/api/v1/settings/pipeline" && init?.method === "PUT") {
          putPayloads.push(JSON.parse(String(init.body)));
          return new Promise<Response>((resolve) => {
            resolvePut = resolve;
          });
        }
        return new Response(JSON.stringify(freshSnap), { status: 200 });
      }),
    );

    const user = userEvent.setup();
    renderSettings();

    expect(await screen.findByTestId("corr-radio-off")).toHaveAttribute("aria-checked", "true");
    await user.type(screen.getByLabelText("模型名称"), "gemini-2.5-flash");
    await user.type(screen.getByTestId("input-llm-api-key"), "sk-first-setup-123456");
    await user.click(screen.getByTestId("settings-save-btn"));

    // While PUT is in flight, form fieldset is frozen (disabled) so edits cannot be lost
    expect(screen.getByTestId("settings-form-fieldset")).toBeDisabled();
    expect(putPayloads).toHaveLength(1);
    expect(putPayloads[0]).toEqual({
      llm: {
        api_key: "sk-first-setup-123456",
        model: "gemini-2.5-flash",
      },
      correction: {
        enabled: false,
      },
    });

    resolvePut(
      new Response(
        JSON.stringify({
          ...freshSnap,
          llm: { ...freshSnap.llm, model: "gemini-2.5-flash", api_key_configured: true, api_key_masked: "••••3456" },
          correction: { ...freshSnap.correction, enabled: false, enabled_source: "db" },
        }),
        { status: 200 },
      ),
    );
    await waitFor(() => {
      expect(screen.getByTestId("settings-form-fieldset")).not.toBeDisabled();
    });
  });

  it("scopes selected radio dot styles so nested audio trigger options do not inherit parent card selection", async () => {
    const snap = makeSnapshot({
      correction: {
        ...makeSnapshot().correction,
        enabled: true,
        audio_grounded: true,
        audio_mode: "auto",
      },
    });
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(JSON.stringify(snap), { status: 200 })),
    );

    const user = userEvent.setup();
    renderSettings();

    const outerRadio = await screen.findByTestId("corr-radio-audio_grounded");
    const autoOpt = screen.getByTestId("audio-mode-auto");
    const manualOpt = screen.getByTestId("audio-mode-manual");

    const outerInner = outerRadio.querySelector(".settings-radio-dot-inner") as HTMLElement;
    const autoInner = autoOpt.querySelector(".settings-radio-dot-inner") as HTMLElement;
    const manualInner = manualOpt.querySelector(".settings-radio-dot-inner") as HTMLElement;

    expect(getComputedStyle(outerInner).opacity).toBe("1");
    expect(getComputedStyle(autoInner).opacity).toBe("1");
    expect(getComputedStyle(manualInner).opacity).toBe("0");

    await user.click(manualOpt);
    expect(getComputedStyle(outerInner).opacity).toBe("1");
    expect(getComputedStyle(autoInner).opacity).toBe("0");
    expect(getComputedStyle(manualInner).opacity).toBe("1");
  });
});
