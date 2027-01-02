import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  RailSlotProvider,
  ShellProvider,
  type ShellContextValue,
  useRailSlots,
} from "@/app/shell-context";
import { Toaster } from "@/components/ui";
import { clearStoredToken, saveStoredToken } from "@/lib/api";
import { RouterProvider, useRouter } from "@/lib/router";
import { notify } from "@/lib/toast";
import type { Capabilities, DigestResponse } from "@/lib/types";
import { DigestsPage } from "../DigestsPage";
import {
  buildDigestMarkdown,
  buildFollowupKey,
  formatMastheadTitle,
  formatSessionClock,
  formatTimezoneReadable,
  normalizeDigestResponse,
} from "../format";

const SAMPLE_DIGEST: DigestResponse = {
  period_type: "daily",
  period_key: "2027-01-02",
  date: "2027-01-02",
  from: "2027-01-02T00:00:00+08:00",
  to: "2027-01-03T00:00:00+08:00",
  timezone: "Local",
  cached: true,
  from_cache: true,
  stale: false,
  eligible_session_count: 3,
  session_count: 3,
  generated_at: "2027-01-02T19:24:00+08:00",
  digest: {
    overview: "今日围绕记忆简报与统计看板完成了 3 场核心沟通，敲定 URL 契约与预算熔断边界。",
    main_conclusions: [
      {
        text: "统计周期 24h / 7d / 30d 与所有下钻参数统一写入 Hash 查询参数。",
        session_ids: ["sess_01", "sess_02"],
      },
      {
        text: "声纹自动合并阈值固定在 0.84，灰区进入待审草稿队列。",
        session_ids: ["sess_02"],
      },
    ],
    follow_ups: [
      {
        text: "补齐 LLM 未配置与预算熔断引导态单测。",
        session_ids: ["sess_01"],
      },
    ],
    voice_notes: [
      {
        text: "导出 Markdown 附带 #/sessions/:id 深链，粘贴到 Obsidian 后可直接回跳原音。",
        session_ids: ["sess_03"],
      },
    ],
    top_speakers: [
      {
        speaker_label: "self",
        speaker_id: "spk_self",
        display_name: "我",
        is_self: true,
        session_count: 3,
        talk_duration_ms: 3_600_000,
        session_ids: ["sess_01", "sess_02", "sess_03"],
      },
      {
        speaker_label: "spk_1",
        speaker_id: "spk_lin",
        display_name: "林致远",
        is_self: false,
        session_count: 2,
        talk_duration_ms: 2_400_000,
        session_ids: ["sess_01", "sess_02"],
      },
    ],
    sessions: [
      {
        session_id: "sess_01",
        title: "Web 控制台 Phase 1 架构与接口对齐",
        kind: "meeting",
        started_at: "2027-01-02T10:00:00+08:00",
        duration_ms: 2_900_000,
      },
      {
        session_id: "sess_02",
        title: "跨场声纹聚类阈值与误合并排查",
        kind: "meeting",
        started_at: "2027-01-02T14:30:00+08:00",
        duration_ms: 2_100_000,
      },
      {
        session_id: "sess_03",
        title: "散步随记：Obsidian 导出构想",
        kind: "voice_note",
        started_at: "2027-01-02T16:40:00+08:00",
        duration_ms: 400_000,
      },
    ],
  },
};

function makeCapabilities(overrides: Partial<Capabilities> = {}): Capabilities {
  return {
    version: "0.1.7",
    max_upload_bytes: 500_000_000,
    timezone: "Local",
    asr_configured: true,
    asr_backend: "seed_asr",
    local_infer_active: false,
    local_infer_online: false,
    llm_configured: true,
    correction_enabled: true,
    embedding_configured: false,
    voiceprint_enabled: true,
    ...overrides,
  };
}

function renderDigestsHarness(opts: {
  capabilities?: Capabilities;
  initialHash?: string;
  digestResponse?: DigestResponse;
}) {
  window.location.hash = opts.initialHash ?? "#/digests?period=daily&date=2027-01-02";
  const digestPayload = opts.digestResponse ?? SAMPLE_DIGEST;

  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith("/api/v1/digests?")) {
        return new Response(JSON.stringify(digestPayload), { status: 200 });
      }
      return new Response(JSON.stringify({}), { status: 200 });
    }),
  );

  const shellValue: ShellContextValue = {
    capabilities: opts.capabilities ?? makeCapabilities(),
    refreshCapabilities: vi.fn(async () => {}),
    pendingDraftsCount: 3,
    refreshPendingDraftsCount: vi.fn(async () => {}),
    railTab: "digests",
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
  };

  function RouteEcho() {
    const { state } = useRouter();
    return <div data-testid="route-hash">{state.hash}</div>;
  }

  function RailProbe() {
    const slots = useRailSlots();
    return <aside aria-label="测试侧栏">{slots.digests}</aside>;
  }

  return render(
    <RouterProvider>
      <ShellProvider value={shellValue}>
        <RailSlotProvider>
          <RailProbe />
          <RouteEcho />
          <DigestsPage />
          <Toaster />
        </RailSlotProvider>
      </ShellProvider>
    </RouterProvider>,
  );
}

describe("Digests helpers (timezone & Markdown export)", () => {
  it("formats timezones cleanly without ever exposing literal Local", () => {
    const localFormatted = formatTimezoneReadable("Local");
    expect(localFormatted).not.toMatch(/\bLocal\b/i);
    expect(localFormatted).toMatch(/UTC[+-]\d+/);

    expect(formatTimezoneReadable("Asia/Shanghai")).toBe("Asia/Shanghai (UTC+8)");
    expect(formatTimezoneReadable("UTC")).toBe("UTC (UTC+0)");
    expect(formatTimezoneReadable("+08:00")).toBe("固定时区 (UTC+8)");
  });

  it("formats masthead titles, uses digest timezone for clocks, and builds absolute Markdown links with content-key checkboxes", () => {
    expect(formatMastheadTitle("daily", "2027-01-02")).toBe(
      "2027 · 01月02日 星期六 · 个人记忆日报",
    );
    expect(formatMastheadTitle("weekly", "2026-12-28", "2026-W53")).toBe(
      "2026 第 53 周 · 个人记忆周刊",
    );
    // P2-10: timezone-accurate formatting (UTC vs +08:00)
    expect(formatSessionClock("2027-01-02T10:00:00+08:00", "UTC")).toBe("02:00");
    expect(formatSessionClock("2027-01-02T10:00:00+08:00", "Asia/Shanghai")).toBe("10:00");

    const normalized = normalizeDigestResponse(
      { ...SAMPLE_DIGEST, timezone: "Asia/Shanghai" },
      "daily",
      "2027-01-02",
    );
    const followupKey = buildFollowupKey("2027-01-02", normalized.digest!.follow_ups[0]);
    const md = buildDigestMarkdown(
      normalized,
      { [followupKey]: true },
      "http://127.0.0.1:4327/",
    );
    expect(md).toContain("# 每日记忆简报 · 2027-01-02");
    expect(md).not.toMatch(/\bLocal\b/);
    expect(md).toContain("## 本周期总览");
    expect(md).toContain("## 主线结论");
    // P2-9: full absolute deep link usable from Obsidian/Feishu
    expect(md).toContain("http://127.0.0.1:4327/#/sessions/sess_01");
    expect(md).toContain("- [x] 补齐 LLM 未配置与预算熔断引导态单测。");
    expect(md).toContain("## 语音闪念");
    expect(md).toContain("| 我（本人） | 3 场 |");
    expect(md).toContain("| 林致远 | 2 场 |");

    // P2-3: prepending a new follow-up does NOT transfer [x] to index 0
    const reordered = normalizeDigestResponse(
      {
        ...SAMPLE_DIGEST,
        digest: {
          ...SAMPLE_DIGEST.digest!,
          follow_ups: [
            { text: "新增的第一条待办", session_ids: ["sess_02"] },
            ...SAMPLE_DIGEST.digest!.follow_ups!,
          ],
        },
      },
      "daily",
      "2027-01-02",
    );
    const mdReordered = buildDigestMarkdown(reordered, { [followupKey]: true }, "http://127.0.0.1:4327/");
    expect(mdReordered).toContain("- [ ] 新增的第一条待办");
    expect(mdReordered).toContain("- [x] 补齐 LLM 未配置与预算熔断引导态单测。");
  });
});

describe("DigestsPage (Option D broadsheet, Markdown copy, & non-dead-end guidance)", () => {
  beforeEach(() => {
    localStorage.clear();
    sessionStorage.clear();
    clearStoredToken();
    saveStoredToken("test-token", true);
    notify.dismiss();
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    notify.dismiss();
  });

  it("renders broadsheet masthead, copies Markdown with toast feedback, checks follow-ups, and drills down to sessions/speakers", async () => {
    const user = userEvent.setup();
    const writeText = vi.fn(async (_text: string) => {});
    Object.defineProperty(navigator, "clipboard", {
      value: { writeText },
      configurable: true,
    });
    renderDigestsHarness({});

    expect(await screen.findByText("2027 · 01月02日 星期六 · 个人记忆日报")).toBeInTheDocument();
    expect(screen.getByTestId("digest-timezone").textContent).not.toMatch(/\bLocal\b/i);
    expect(screen.getByText("头条导语")).toBeInTheDocument();
    expect(screen.getByText("跨场主线专栏")).toBeInTheDocument();
    expect(screen.getByText("语音闪念 · 拾遗卡片")).toBeInTheDocument();

    // Copy Markdown -> writes structured markdown & triggers floating Toast
    await user.click(screen.getByRole("button", { name: "复制 Markdown" }));
    await waitFor(() => {
      expect(writeText).toHaveBeenCalledTimes(1);
    });
    expect(writeText.mock.calls[0][0]).toContain("# 每日记忆简报 · 2027-01-02");
    expect(await screen.findByText("已复制 Markdown 日报全文")).toBeInTheDocument();

    // Toggle follow-up checkbox and verify count updates
    const todoBox = screen.getByRole("checkbox", { name: /标记承诺完成/ });
    expect(todoBox).toHaveAttribute("aria-checked", "false");
    await user.click(todoBox);
    expect(todoBox).toHaveAttribute("aria-checked", "true");
    expect(screen.getByText("1/1")).toBeInTheDocument();

    // Click speaker row -> navigates to #/sessions?speaker=spk_lin
    await user.click(screen.getByRole("button", { name: /林致远/ }));
    await waitFor(() => {
      expect(screen.getByTestId("route-hash")).toHaveTextContent("#/sessions?speaker=spk_lin");
    });
  });

  it("shows LLM unconfigured guidance CTA to #/settings while keeping stale cached digest readable & exportable", async () => {
    const user = userEvent.setup();
    renderDigestsHarness({
      capabilities: makeCapabilities({ llm_configured: false }),
      digestResponse: { ...SAMPLE_DIGEST, stale: true },
    });

    const guidance = await screen.findByTestId("digest-nollm-guidance");
    expect(guidance).toHaveTextContent("尚未配置大语言模型（LLM）");
    expect(screen.getByText("内容有更新，建议刷新")).toBeInTheDocument();

    // Cached content remains completely readable and export buttons remain enabled
    expect(screen.getByText(SAMPLE_DIGEST.digest!.overview!)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "复制 Markdown" })).not.toBeDisabled();
    expect(screen.getByRole("button", { name: "下载 .md" })).not.toBeDisabled();

    // CTA routes to #/settings
    await user.click(screen.getByRole("button", { name: "前往方案配置" }));
    await waitFor(() => {
      expect(screen.getByTestId("route-hash")).toHaveTextContent("#/settings");
    });
  });

  it("shows daily budget tripped guidance CTA to #/usage while keeping cached digest readable & exportable", async () => {
    const user = userEvent.setup();
    renderDigestsHarness({
      capabilities: makeCapabilities({
        llm_configured: true,
        budget: {
          daily_cost_limit_usd: 2.0,
          daily_cloud_asr_minutes: 60,
          today_paid_cost_usd: 2.04,
          today_cloud_asr_ms: 0,
          today_cloud_asr_minutes: 0,
          cost_ratio: 1.02,
          asr_ratio: 0,
          tripped: true,
          message: "今日云端费用已超出每日限额。",
          override_active: false,
          local_date: "2027-01-02",
          resumes_at: "2027-01-03T00:00:00+08:00",
        },
      }),
      digestResponse: { ...SAMPLE_DIGEST, stale: true },
    });

    const guidance = await screen.findByTestId("digest-budget-guidance");
    expect(guidance).toHaveTextContent("已触发每日云端预算熔断");
    expect(guidance).toHaveTextContent("$2.04");
    expect(screen.getByText(SAMPLE_DIGEST.digest!.overview!)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "复制 Markdown" })).not.toBeDisabled();

    await user.click(screen.getByRole("button", { name: "前往费用与用量" }));
    await waitFor(() => {
      expect(screen.getByTestId("route-hash")).toHaveTextContent("#/usage");
    });
  });

  it("does not block LLM digest generation when only daily_cloud_asr_limit is tripped (P2-2)", async () => {
    renderDigestsHarness({
      capabilities: makeCapabilities({
        llm_configured: true,
        budget: {
          daily_cost_limit_usd: 10.0,
          daily_cloud_asr_minutes: 30,
          today_paid_cost_usd: 0.5,
          today_cloud_asr_ms: 2_000_000,
          today_cloud_asr_minutes: 33.3,
          cost_ratio: 0.05,
          asr_ratio: 1.11,
          tripped: true,
          trip_reason: "daily_cloud_asr_limit",
          message: "今日云端转写时长已达软上限。",
          override_active: false,
          local_date: "2027-01-02",
          resumes_at: "2027-01-03T00:00:00+08:00",
        },
      }),
    });

    expect(await screen.findByText("2027 · 01月02日 星期六 · 个人记忆日报")).toBeInTheDocument();
    expect(screen.queryByTestId("digest-budget-guidance")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "重生成" })).not.toBeDisabled();
  });

  it("discards stale in-flight generate POST response when user switches date (P2-1)", async () => {
    const user = userEvent.setup();
    let resolveGenerate!: (resp: Response) => void;
    const generatePromise = new Promise<Response>((resolve) => {
      resolveGenerate = resolve;
    });

    window.location.hash = "#/digests?period=daily&date=2027-01-02";
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url === "/api/v1/digests/generate" && init?.method === "POST") {
          return generatePromise;
        }
        if (url.includes("date=2027-01-01")) {
          return new Response(
            JSON.stringify({
              ...SAMPLE_DIGEST,
              period_key: "2027-01-01",
              date: "2027-01-01",
              digest: { ...SAMPLE_DIGEST.digest!, overview: "一月一日专属总览" },
            }),
            { status: 200 },
          );
        }
        return new Response(JSON.stringify(SAMPLE_DIGEST), { status: 200 });
      }),
    );

    const shellValue: ShellContextValue = {
      capabilities: makeCapabilities(),
      refreshCapabilities: vi.fn(async () => {}),
      pendingDraftsCount: 0,
      refreshPendingDraftsCount: vi.fn(async () => {}),
      railTab: "digests",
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
    };

    render(
      <RouterProvider>
        <ShellProvider value={shellValue}>
          <RailSlotProvider>
            <DigestsPage />
            <Toaster />
          </RailSlotProvider>
        </ShellProvider>
      </RouterProvider>,
    );

    expect(await screen.findByText(SAMPLE_DIGEST.digest!.overview!)).toBeInTheDocument();
    // Trigger POST generate on 2027-01-02, then immediately switch to previous day 2027-01-01
    await user.click(screen.getByRole("button", { name: "重生成" }));
    await user.click(screen.getByRole("button", { name: "上一天" }));

    expect(await screen.findByText("一月一日专属总览")).toBeInTheDocument();

    // Now the stale POST from 2027-01-02 resolves — must NOT overwrite 2027-01-01!
    resolveGenerate(
      new Response(
        JSON.stringify({
          ...SAMPLE_DIGEST,
          digest: { ...SAMPLE_DIGEST.digest!, overview: "过期二日生成结果" },
        }),
        { status: 200 },
      ),
    );
    await new Promise((r) => setTimeout(r, 30));
    expect(screen.getByText("一月一日专属总览")).toBeInTheDocument();
    expect(screen.queryByText("过期二日生成结果")).not.toBeInTheDocument();
  });
});
