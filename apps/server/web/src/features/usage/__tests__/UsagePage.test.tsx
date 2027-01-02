import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ShellProvider, type ShellContextValue } from "@/app/shell-context";
import { Toaster } from "@/components/ui";
import { clearStoredToken, saveStoredToken } from "@/lib/api";
import { RouterProvider, useRouter } from "@/lib/router";
import { notify } from "@/lib/toast";
import type { OpsUsageReport, PipelineModelConfigSnapshot } from "../types";
import { UsagePage } from "../UsagePage";

function makeUsageReport(overrides: Partial<OpsUsageReport> = {}): OpsUsageReport {
  return {
    range: "7d",
    timezone: "Asia/Shanghai",
    currency: "CNY",
    usd_to_cny: 7.2,
    kpi: {
      today_cost_usd: 0.4,
      week_cost_usd: 2.56,
      month_cost_usd: 8.91,
      range_cost_usd: 2.56,
      total_calls: 167,
      ok_calls: 165,
      error_calls: 2,
      success_rate: 165 / 167,
      audio_duration_ms: 37_440_000,
      cloud_asr_duration_ms: 18_690_000,
      total_tokens: 2_840_000,
      input_tokens: 1_920_000,
      audio_input_tokens: 612_000,
      output_tokens: 260_000,
      reasoning_tokens: 48_000,
      cached_tokens: 418_000,
      avg_latency_ms: 3200,
    },
    cloud_kpi: {
      today_cost_usd: 0.4,
      week_cost_usd: 2.56,
      month_cost_usd: 8.91,
      range_cost_usd: 2.56,
      calls: 148,
      ok_calls: 146,
      error_calls: 2,
      success_rate: 146 / 148,
      avg_latency_ms: 2420,
      total_tokens: 2_840_000,
      input_tokens: 1_920_000,
      audio_input_tokens: 612_000,
      output_tokens: 260_000,
      reasoning_tokens: 48_000,
      cached_tokens: 418_000,
      cloud_asr_duration_ms: 18_690_000,
      audio_refine_duration_ms: 0,
      unpriced_calls: 4,
      unpriced_tokens: 60_000,
    },
    local_kpi: {
      calls: 19,
      ok_calls: 19,
      error_calls: 0,
      success_rate: 1,
      avg_latency_ms: 41_200,
      audio_duration_ms: 18_750_000,
    },
    by_model: [
      {
        provider: "gemini",
        model: "gemini-2.5-flash",
        pricing_status: "priced",
        pricing_source: "models.dev",
        calls: 94,
        ok_calls: 93,
        error_calls: 1,
        error_rate: 1 / 94,
        audio_duration_ms: 0,
        input_tokens: 1_480_000,
        audio_input_tokens: 612_000,
        output_tokens: 214_000,
        reasoning_tokens: 48_000,
        cached_tokens: 418_000,
        total_tokens: 2_354_000,
        avg_latency_ms: 2180,
        estimated_cost_usd: 1.48,
      },
      {
        provider: "seed_asr",
        model: "volc.seedasr.auc",
        pricing_status: "priced",
        pricing_source: "custom",
        calls: 31,
        ok_calls: 30,
        error_calls: 1,
        error_rate: 1 / 31,
        audio_duration_ms: 18_690_000,
        input_tokens: 0,
        audio_input_tokens: 0,
        output_tokens: 0,
        reasoning_tokens: 0,
        cached_tokens: 0,
        total_tokens: 0,
        avg_latency_ms: 6840,
        estimated_cost_usd: 0.58,
      },
      {
        provider: "openai_compat",
        model: "gpt-4o-mini",
        pricing_status: "priced",
        pricing_source: "models.dev",
        calls: 19,
        ok_calls: 19,
        error_calls: 0,
        error_rate: 0,
        audio_duration_ms: 0,
        input_tokens: 392_000,
        audio_input_tokens: 0,
        output_tokens: 82_000,
        reasoning_tokens: 0,
        cached_tokens: 0,
        total_tokens: 474_000,
        avg_latency_ms: 1760,
        estimated_cost_usd: 0.5,
      },
      {
        provider: "openai_compat",
        model: "deepseek-chat-v3",
        pricing_status: "unpriced",
        pricing_source: "",
        calls: 4,
        ok_calls: 4,
        error_calls: 0,
        error_rate: 0,
        audio_duration_ms: 0,
        input_tokens: 48_000,
        audio_input_tokens: 0,
        output_tokens: 12_000,
        reasoning_tokens: 0,
        cached_tokens: 0,
        total_tokens: 60_000,
        avg_latency_ms: 1940,
        estimated_cost_usd: 0,
      },
      {
        provider: "local_infer",
        model: "VibeVoice-ASR-8bit",
        is_local: true,
        pricing_status: "free",
        pricing_source: "local",
        calls: 19,
        ok_calls: 19,
        error_calls: 0,
        error_rate: 0,
        audio_duration_ms: 18_750_000,
        input_tokens: 0,
        audio_input_tokens: 0,
        output_tokens: 0,
        reasoning_tokens: 0,
        cached_tokens: 0,
        total_tokens: 0,
        avg_latency_ms: 41_200,
        estimated_cost_usd: 0,
      },
    ],
    by_stage: [
      {
        stage: "audio_refine",
        cloud_calls: 38,
        local_calls: 0,
        calls: 38,
        ok_calls: 37,
        error_calls: 1,
        error_rate: 1 / 38,
        audio_duration_ms: 0,
        input_tokens: 520_000,
        audio_input_tokens: 612_000,
        output_tokens: 86_000,
        reasoning_tokens: 24_000,
        cached_tokens: 194_000,
        total_tokens: 1_242_000,
        avg_latency_ms: 3420,
        estimated_cost_usd: 1.04,
      },
      {
        stage: "asr",
        cloud_calls: 31,
        local_calls: 19,
        calls: 50,
        ok_calls: 49,
        error_calls: 1,
        error_rate: 0.02,
        audio_duration_ms: 37_440_000,
        input_tokens: 0,
        audio_input_tokens: 0,
        output_tokens: 0,
        reasoning_tokens: 0,
        cached_tokens: 0,
        total_tokens: 0,
        avg_latency_ms: 19_880,
        estimated_cost_usd: 0.58,
      },
    ],
    unpriced_models: [
      {
        provider: "openai_compat",
        model: "deepseek-chat-v3",
        calls: 4,
        total_tokens: 60_000,
        audio_duration_ms: 0,
      },
    ],
    recalculable_zero_cost: { count: 4, estimated_usd: 0.03 },
    daily: [
      {
        date: "2027-01-01",
        calls: 25,
        ok_calls: 25,
        error_calls: 0,
        audio_duration_ms: 5_250_000,
        total_tokens: 423_000,
        estimated_cost_usd: 0.38,
        cloud_calls: 22,
        local_calls: 3,
        cloud_tokens: 423_000,
        cloud_cost_usd: 0.38,
        cloud_audio_ms: 2_760_000,
        local_audio_ms: 2_490_000,
      },
      {
        date: "2027-01-02",
        calls: 23,
        ok_calls: 23,
        error_calls: 0,
        audio_duration_ms: 4_710_000,
        total_tokens: 412_000,
        estimated_cost_usd: 0.4,
        cloud_calls: 21,
        local_calls: 2,
        cloud_tokens: 412_000,
        cloud_cost_usd: 0.4,
        cloud_audio_ms: 2_910_000,
        local_audio_ms: 1_800_000,
      },
    ],
    recent_cloud_calls: [
      {
        id: "ev-1",
        created_at: "2027-01-02T06:26:00Z",
        session_id: "sess_01j9k8m2",
        stage: "audio_refine",
        provider: "gemini",
        model: "gemini-2.5-flash",
        audio_duration_ms: 0,
        input_tokens: 48_200,
        audio_input_tokens: 0,
        output_tokens: 5_400,
        reasoning_tokens: 0,
        cached_tokens: 0,
        latency_ms: 3640,
        status: "ok",
        estimated_cost_usd: 0.074,
      },
    ],
    recent_failures: [
      {
        id: "ev-fail-1",
        created_at: "2027-01-01T08:15:00Z",
        session_id: "sess_01j9b8f3",
        stage: "asr",
        provider: "seed_asr",
        model: "volc.seedasr.auc",
        audio_duration_ms: 0,
        input_tokens: 0,
        audio_input_tokens: 0,
        output_tokens: 0,
        reasoning_tokens: 0,
        cached_tokens: 0,
        latency_ms: 1420,
        status: "rate_limited",
        error_code: "HTTP 429",
        estimated_cost_usd: 0,
      },
    ],
    slowest_calls: [
      {
        id: "ev-slow-local",
        created_at: "2027-01-01T07:00:00Z",
        session_id: "sess_01j9h4c1",
        stage: "asr",
        provider: "local_infer",
        model: "VibeVoice-ASR-8bit",
        audio_duration_ms: 3_072_000,
        input_tokens: 0,
        audio_input_tokens: 0,
        output_tokens: 0,
        reasoning_tokens: 0,
        cached_tokens: 0,
        latency_ms: 86_400,
        status: "ok",
        estimated_cost_usd: 0,
      },
    ],
    cloud_slowest_calls: [
      {
        id: "ev-slow-cloud",
        created_at: "2027-01-02T06:26:00Z",
        session_id: "sess_01j9k8m2",
        stage: "audio_refine",
        provider: "gemini",
        model: "gemini-2.5-flash",
        audio_duration_ms: 0,
        input_tokens: 48_200,
        audio_input_tokens: 0,
        output_tokens: 5_400,
        reasoning_tokens: 0,
        cached_tokens: 0,
        latency_ms: 3640,
        status: "ok",
        estimated_cost_usd: 0.074,
      },
    ],
    budget: {
      daily_cost_limit_usd: 2.0,
      daily_cloud_asr_minutes: 120,
      today_paid_cost_usd: 0.4,
      today_cloud_asr_ms: 2_910_000,
      today_cloud_asr_minutes: 48.5,
      cost_ratio: 0.2,
      asr_ratio: 48.5 / 120,
      tripped: false,
      override_active: false,
      local_date: "2027-01-02",
      resumes_at: "2027-01-03T00:00:00Z",
    },
    pricing: {
      usd_to_cny: 7.2,
      display_currency: "CNY",
      models: [
        {
          provider: "seed_asr",
          model: "*",
          display_name: "Seed-ASR 2.0",
          input_per_1m_usd: 0,
          cached_input_per_1m_usd: 0,
          audio_input_per_1m_usd: 0,
          output_per_1m_usd: 0,
          audio_per_hour_usd: 0.1111,
        },
      ],
      catalog: {
        source_url: "https://models.dev/api.json",
        synced: true,
        synced_at: "2027-01-02T01:14:00Z",
        model_count: 1842,
      },
    },
    ...overrides,
  };
}

const DEFAULT_PIPELINE: PipelineModelConfigSnapshot = {
  asr_mode: "seed_asr",
  seed_asr: { api_key_configured: true, resource_id: "volc.seedasr.auc" },
  llm: { provider: "gemini", model: "gemini-2.5-flash", api_key_configured: true },
  correction: {
    enabled: true,
    provider_effective: "gemini",
    model_effective: "gemini-2.5-flash",
    api_key_effective_configured: true,
  },
};

function UsageHarness({
  shellOverrides,
}: {
  shellOverrides?: Partial<ShellContextValue>;
}) {
  const { state } = useRouter();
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
      <div data-testid="current-hash">{state.hash}</div>
      {state.route === "usage" ? <UsagePage /> : <div>会话详情：{state.sessionId}</div>}
      <Toaster />
    </ShellProvider>
  );
}

function renderUsage(shellOverrides?: Partial<ShellContextValue>) {
  window.location.hash = "#/usage";
  return render(
    <RouterProvider>
      <UsageHarness shellOverrides={shellOverrides} />
    </RouterProvider>,
  );
}

describe("UsagePage (Refined Option B)", () => {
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

  it("checks only configured/used models (never shows 1,842 catalog total) and omits redundant pricing source labels in breakdown cost column", async () => {
    const report = makeUsageReport();
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url.startsWith("/api/v1/ops/usage")) {
          return new Response(JSON.stringify(report), { status: 200 });
        }
        if (url === "/api/v1/settings/pipeline") {
          return new Response(JSON.stringify(DEFAULT_PIPELINE), { status: 200 });
        }
        return new Response(JSON.stringify({}), { status: 200 });
      }),
    );

    renderUsage();

    const modelCard = await screen.findByTestId("configured-model-pricing-card");
    expect(within(modelCard).getByTestId("configured-model-summary")).toHaveTextContent(
      "3/4 · 1 待补填",
    );
    expect(modelCard).toHaveTextContent("gemini-2.5-flash");
    expect(modelCard).toHaveTextContent("deepseek-chat-v3");
    // Must NEVER display irrelevant global catalog model count
    expect(document.body.textContent).not.toContain("1842");
    expect(document.body.textContent).not.toContain("1,842");

    // Breakdown table must NOT show redundant pricing source labels under cost
    const breakdownCard = screen.getByTestId("usage-breakdown-card");
    expect(breakdownCard.textContent).not.toContain("models.dev");
    expect(breakdownCard.textContent).not.toContain("内置单价");
    expect(breakdownCard.textContent).not.toContain("自定义单价");
    expect(within(breakdownCard).getByRole("button", { name: "补填单价" })).toBeInTheDocument();
  });

  it("switches currency CNY/USD, toggles model vs stage breakdown, and navigates to session detail", async () => {
    const report = makeUsageReport();
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url.startsWith("/api/v1/ops/usage")) {
          return new Response(JSON.stringify(report), { status: 200 });
        }
        if (url === "/api/v1/settings/pipeline") {
          return new Response(JSON.stringify(DEFAULT_PIPELINE), { status: 200 });
        }
        return new Response(JSON.stringify({}), { status: 200 });
      }),
    );

    const user = userEvent.setup();
    renderUsage();

    // Default CNY: 2.56 * 7.2 = ¥18.43
    expect(await screen.findByTestId("kpi-cloud-cost")).toHaveTextContent("¥18.43");

    // Switch to USD -> $2.56
    await user.click(screen.getByRole("tab", { name: "USD $" }));
    expect(screen.getByTestId("kpi-cloud-cost")).toHaveTextContent("$2.56");

    // Switch breakdown to stage view
    await user.click(screen.getByRole("tab", { name: "按处理阶段拆解" }));
    const breakdownCard = screen.getByTestId("usage-breakdown-card");
    expect(breakdownCard).toHaveTextContent("多模态音频精校");
    expect(breakdownCard).toHaveTextContent("语音转写（ASR）");

    // Click session link in ledger -> navigates to #/sessions/sess_01j9k8m2
    const ledger = screen.getByTestId("usage-ledger-card");
    await user.click(within(ledger).getByRole("button", { name: "sess_01j9k8m2" }));
    await waitFor(() => {
      expect(screen.getByTestId("current-hash")).toHaveTextContent("#/sessions/sess_01j9k8m2");
    });
  });

  it("handles budget tripped resume and requires ConfirmDialog before recalculating all historical records", async () => {
    let tripped = true;
    const calledEndpoints: Array<{ url: string; method: string; body?: unknown }> = [];

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? "GET";
        const body = init?.body ? JSON.parse(String(init.body)) : undefined;
        calledEndpoints.push({ url, method, body });

        if (url === "/api/v1/ops/usage/budget/resume" && method === "POST") {
          tripped = false;
          return new Response(
            JSON.stringify({
              ...makeUsageReport().budget,
              tripped: false,
              override_active: true,
              woken_jobs: 2,
            }),
            { status: 200 },
          );
        }
        if (url === "/api/v1/ops/usage/recalculate" && method === "POST") {
          return new Response(
            JSON.stringify({
              scope: body?.scope ?? "unpriced",
              scanned: 167,
              updated: body?.scope === "all" ? 167 : 4,
              delta_usd: 0.03,
              total_usd: 2.59,
            }),
            { status: 200 },
          );
        }
        if (url.startsWith("/api/v1/ops/usage")) {
          const base = makeUsageReport();
          return new Response(
            JSON.stringify({
              ...base,
              budget: {
                ...base.budget,
                today_paid_cost_usd: 2.1,
                cost_ratio: 1.05,
                tripped,
                override_active: !tripped,
              },
            }),
            { status: 200 },
          );
        }
        if (url === "/api/v1/settings/pipeline") {
          return new Response(JSON.stringify(DEFAULT_PIPELINE), { status: 200 });
        }
        return new Response(JSON.stringify({}), { status: 200 });
      }),
    );

    const refreshCaps = vi.fn(async () => {});
    const user = userEvent.setup();
    renderUsage({ refreshCapabilities: refreshCaps });

    // Budget card shows tripped state and quick resume button
    const budgetCard = await screen.findByTestId("usage-budget-card");
    expect(budgetCard).toHaveTextContent("今日已熔断");
    await user.click(screen.getByTestId("aside-resume-budget-btn"));

    await waitFor(() => {
      expect(
        calledEndpoints.some(
          (c) => c.url === "/api/v1/ops/usage/budget/resume" && c.method === "POST",
        ),
      ).toBe(true);
    });
    expect(refreshCaps).toHaveBeenCalled();

    // Open pricing & budget drawer
    await user.click(screen.getByTestId("open-budget-drawer-btn"));
    expect(await screen.findByTestId("pricing-budget-drawer")).toBeInTheDocument();

    // 1) Recalculate unpriced executes directly with scope="unpriced"
    await user.click(screen.getByTestId("recalc-unpriced-btn"));
    await waitFor(() => {
      expect(
        calledEndpoints.some(
          (c) =>
            c.url === "/api/v1/ops/usage/recalculate" &&
            (c.body as { scope?: string })?.scope === "unpriced",
        ),
      ).toBe(true);
    });

    // 2) Recalculate all MUST open ConfirmDialog first (does NOT fire POST yet)
    await user.click(screen.getByTestId("recalc-all-trigger-btn"));
    expect(await screen.findByText("确认重算全部历史费用？")).toBeInTheDocument();
    expect(
      calledEndpoints.some(
        (c) =>
          c.url === "/api/v1/ops/usage/recalculate" &&
          (c.body as { scope?: string })?.scope === "all",
      ),
    ).toBe(false);

    // Confirming fires POST with scope="all"
    await user.click(await screen.findByText("确认重算全部历史"));
    await waitFor(() => {
      expect(
        calledEndpoints.some(
          (c) =>
            c.url === "/api/v1/ops/usage/recalculate" &&
            (c.body as { scope?: string })?.scope === "all",
        ),
      ).toBe(true);
    });
  });

  it("keeps focus while typing pricing rules, preserves cross-section unsaved edits, and rejects negative budgets (Codex P2 #5, #6 & #10)", async () => {
    const budgetPutBodies: unknown[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? "GET";
        if (url === "/api/v1/ops/usage/budget" && method === "PUT") {
          const parsed = JSON.parse(String(init?.body));
          budgetPutBodies.push(parsed);
          return new Response(
            JSON.stringify({
              ...makeUsageReport().budget,
              daily_cost_limit_usd: parsed.daily_cost_limit_usd,
              daily_cloud_asr_minutes: parsed.daily_cloud_asr_minutes,
            }),
            { status: 200 },
          );
        }
        if (url.startsWith("/api/v1/ops/usage")) {
          return new Response(JSON.stringify(makeUsageReport()), { status: 200 });
        }
        if (url === "/api/v1/settings/pipeline") {
          return new Response(JSON.stringify(DEFAULT_PIPELINE), { status: 200 });
        }
        return new Response(JSON.stringify({}), { status: 200 });
      }),
    );

    const user = userEvent.setup();
    renderUsage();

    await user.click(await screen.findByTestId("open-budget-drawer-btn"));
    await screen.findByTestId("pricing-budget-drawer");

    // #5: Typing into provider/model input retains focus on the exact same DOM node
    const modelCellInput = screen.getByLabelText("第 1 行模型") as HTMLInputElement;
    await user.clear(modelCellInput);
    await user.type(modelCellInput, "my-model-x");
    expect(document.activeElement).toBe(modelCellInput);
    expect(modelCellInput.value).toBe("my-model-x");

    // Also modify FX rate (unsaved pricing edit)
    const fxInput = screen.getByLabelText("汇率 (1 USD → CNY)") as HTMLInputElement;
    await user.clear(fxInput);
    await user.type(fxInput, "7.35");

    // #10: Negative budget value MUST be rejected client-side (never silently clamped to 0)
    const budgetCostInput = screen.getByLabelText("每日费用上限 (USD)") as HTMLInputElement;
    await user.clear(budgetCostInput);
    await user.type(budgetCostInput, "-1");
    await user.click(screen.getByTestId("drawer-save-budget-btn"));
    expect(await screen.findByTestId("budget-validation-error")).toBeInTheDocument();
    expect(budgetPutBodies).toHaveLength(0);

    // #6: Valid budget save succeeds and does NOT wipe the unsaved pricing FX/model edits
    await user.clear(budgetCostInput);
    await user.type(budgetCostInput, "5");
    await user.click(screen.getByTestId("drawer-save-budget-btn"));
    await waitFor(() => expect(budgetPutBodies).toHaveLength(1));
    expect(budgetPutBodies[0]).toEqual({
      daily_cost_limit_usd: 5,
      daily_cloud_asr_minutes: 120,
    });
    expect((screen.getByLabelText("汇率 (1 USD → CNY)") as HTMLInputElement).value).toBe("7.35");
    expect((screen.getByLabelText("第 1 行模型") as HTMLInputElement).value).toBe("my-model-x");
  });

  it("does not mark uncalled private models matched via catalogSynced and separates same model across providers (Codex P2 #7 & #8)", async () => {
    const report = makeUsageReport({
      by_model: [
        {
          provider: "gemini",
          model: "shared-model",
          pricing_status: "priced",
          calls: 5,
          ok_calls: 5,
          error_calls: 0,
          error_rate: 0,
          audio_duration_ms: 0,
          input_tokens: 1000,
          audio_input_tokens: 0,
          output_tokens: 500,
          reasoning_tokens: 0,
          cached_tokens: 0,
          total_tokens: 1500,
          avg_latency_ms: 500,
          estimated_cost_usd: 0.01,
        },
        {
          provider: "openai_compat",
          model: "shared-model",
          pricing_status: "unpriced",
          calls: 2,
          ok_calls: 2,
          error_calls: 0,
          error_rate: 0,
          audio_duration_ms: 0,
          input_tokens: 500,
          audio_input_tokens: 0,
          output_tokens: 200,
          reasoning_tokens: 0,
          cached_tokens: 0,
          total_tokens: 700,
          avg_latency_ms: 600,
          estimated_cost_usd: 0,
        },
      ],
      unpriced_models: [
        {
          provider: "openai_compat",
          model: "shared-model",
          calls: 2,
          total_tokens: 700,
          audio_duration_ms: 0,
        },
      ],
    });
    const customPipe: PipelineModelConfigSnapshot = {
      asr_mode: "disabled",
      llm: {
        provider: "openai_compat",
        model: "my-private-uncalled-v9",
        api_key_configured: true,
      },
    };

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url.startsWith("/api/v1/ops/usage")) {
          return new Response(JSON.stringify(report), { status: 200 });
        }
        if (url === "/api/v1/settings/pipeline") {
          return new Response(JSON.stringify(customPipe), { status: 200 });
        }
        return new Response(JSON.stringify({}), { status: 200 });
      }),
    );

    renderUsage();

    const card = await screen.findByTestId("configured-model-pricing-card");
    // 1 matched (gemini/shared-model), 1 unpriced (openai_compat/shared-model), 1 unverified (my-private-uncalled-v9)
    expect(within(card).getByTestId("configured-model-summary")).toHaveTextContent(
      "1/3 · 1 待补填 · 1 待核对",
    );
    expect(card).toHaveTextContent("shared-model (gemini)");
    expect(card).toHaveTextContent("shared-model (openai_compat)");
    expect(card).toHaveTextContent("my-private-uncalled-v9");
    expect(within(card).getByRole("button", { name: "待核对" })).toBeInTheDocument();
    expect(within(card).getByRole("button", { name: "待补填" })).toBeInTheDocument();
  });

  it("ignores stale out-of-order range responses when user switches range during refresh (Codex P2 #9)", async () => {
    let resolveSlow7d!: (res: Response) => void;
    let sevenDayCalls = 0;

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/api/v1/ops/usage/pricing/sync") {
          return new Response(
            JSON.stringify({
              catalog: makeUsageReport().pricing.catalog,
              recalculated_count: 0,
            }),
            { status: 200 },
          );
        }
        if (url === "/api/v1/ops/usage?range=7d") {
          sevenDayCalls += 1;
          if (sevenDayCalls === 1) {
            return new Response(JSON.stringify(makeUsageReport()), { status: 200 });
          }
          // Second 7d request (from sync) resolves slowly
          return new Promise<Response>((resolve) => {
            resolveSlow7d = resolve;
          });
        }
        if (url === "/api/v1/ops/usage?range=today") {
          return new Response(
            JSON.stringify(
              makeUsageReport({
                range: "today",
                cloud_kpi: { ...makeUsageReport().cloud_kpi, range_cost_usd: 0.1 },
              }),
            ),
            { status: 200 },
          );
        }
        if (url === "/api/v1/settings/pipeline") {
          return new Response(JSON.stringify(DEFAULT_PIPELINE), { status: 200 });
        }
        return new Response(JSON.stringify({}), { status: 200 });
      }),
    );

    const user = userEvent.setup();
    renderUsage();

    expect(await screen.findByTestId("kpi-cloud-cost")).toHaveTextContent("¥18.43");

    // Start sync (triggers slow 7d reload)
    await user.click(screen.getByTestId("aside-sync-models-btn"));
    await waitFor(() => expect(sevenDayCalls).toBe(2));

    // User switches to "今日" before slow 7d response returns
    await user.click(screen.getByRole("tab", { name: "今日" }));
    await waitFor(() => {
      expect(screen.getByTestId("kpi-cloud-cost")).toHaveTextContent("¥0.72");
    });

    // Late 7d response arrives -> MUST be ignored, keeping "今日" cost (¥0.72)
    resolveSlow7d(new Response(JSON.stringify(makeUsageReport()), { status: 200 }));
    await new Promise((r) => setTimeout(r, 50));
    expect(screen.getByTestId("kpi-cloud-cost")).toHaveTextContent("¥0.72");
  });
});
