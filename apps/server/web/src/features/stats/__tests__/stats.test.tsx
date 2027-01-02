import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  RailSlotProvider,
  ShellProvider,
  type ShellContextValue,
} from "@/app/shell-context";
import { Toaster } from "@/components/ui";
import { clearStoredToken, saveStoredToken } from "@/lib/api";
import { RouterProvider, buildHash, useRouter } from "@/lib/router";
import { notify } from "@/lib/toast";
import type { Capabilities, SessionSummary, VoiceStatsOutput } from "@/lib/types";
import { StatsPage } from "../StatsPage";
import { buildDrilldownTarget, buildTrendBuckets, parseGranularity } from "../helpers";

const SAMPLE_STATS: VoiceStatsOutput = {
  period: "7d",
  from: "2026-12-26T00:00:00+08:00",
  to: "2027-01-02T20:00:00+08:00",
  total_duration_ms: 52_920_000,
  session_count: 28,
  hidden_noise_count: 4,
  hidden_duplicate_count: 2,
  self_talk_duration_ms: 20_321_280,
  self_talk_ratio: 0.384,
  remote_talk_duration_ms: 32_598_720,
  total_turns: 1284,
  by_source_type: {
    desktop_macos: { session_count: 16, duration_ms: 33_127_920, ratio: 0.626 },
    offline_bean: { session_count: 6, duration_ms: 12_171_600, ratio: 0.23 },
    phone_memo: { session_count: 4, duration_ms: 4_656_960, ratio: 0.088 },
  },
  by_source_app: {
    腾讯会议: { session_count: 8, duration_ms: 17_146_080, ratio: 0.324 },
    飞书会议: { session_count: 6, duration_ms: 12_224_520, ratio: 0.231 },
    unknown: { session_count: 2, duration_ms: 1_200_000, ratio: 0.023 },
  },
  by_kind: {
    meeting: { session_count: 15, duration_ms: 32_016_600, ratio: 0.605 },
    conversation: { session_count: 7, duration_ms: 14_182_560, ratio: 0.268 },
    voice_note: { session_count: 6, duration_ms: 6_720_840, ratio: 0.127 },
  },
  top_tags: [
    { tag: "架构评审", count: 9 },
    { tag: "声纹校准", count: 5 },
  ],
};

const EMPTY_STATS: VoiceStatsOutput = {
  period: "24h",
  from: "2027-01-01T12:00:00+08:00",
  to: "2027-01-02T12:00:00+08:00",
  total_duration_ms: 0,
  session_count: 0,
  self_talk_duration_ms: 0,
  self_talk_ratio: 0,
  remote_talk_duration_ms: 0,
  total_turns: 0,
  by_kind: {},
  by_source_type: {},
  by_source_app: {},
  top_tags: [],
};

const SAMPLE_SESSIONS: SessionSummary[] = [
  {
    session_id: "s1",
    title: "架构评审会",
    kind: "meeting",
    self_participated: true,
    started_at: "2027-01-02T10:00:00+08:00",
    ended_at: "2027-01-02T11:00:00+08:00",
    duration_ms: 3_600_000,
    source_type: "desktop_macos",
    source_app: "腾讯会议",
    status: "done",
    tags: ["架构评审"],
    summary_preview: "",
  },
];

function renderStatsHarness(opts: {
  initialHash?: string;
  statsByGranularity?: Partial<Record<string, VoiceStatsOutput>>;
  sessions?: SessionSummary[];
  pendingDraftsCount?: number;
}) {
  window.location.hash = opts.initialHash ?? "#/stats";
  const openUploadDrawer = vi.fn();
  const fetchSpy = vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url.startsWith("/api/v1/stats")) {
      const qs = new URLSearchParams(url.split("?")[1] || "");
      const g = qs.get("granularity") || "7d";
      const payload = opts.statsByGranularity?.[g] ?? SAMPLE_STATS;
      return new Response(JSON.stringify({ ...payload, period: g }), { status: 200 });
    }
    if (url.startsWith("/api/v1/sessions")) {
      return new Response(
        JSON.stringify({ sessions: opts.sessions ?? SAMPLE_SESSIONS, has_more: false }),
        { status: 200 },
      );
    }
    return new Response(JSON.stringify({}), { status: 200 });
  });
  vi.stubGlobal("fetch", fetchSpy);

  const capabilities: Capabilities = {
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
  };

  const shellValue: ShellContextValue = {
    capabilities,
    refreshCapabilities: vi.fn(async () => {}),
    pendingDraftsCount: opts.pendingDraftsCount ?? 3,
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
    openUploadDrawer,
    closeUploadDrawer: vi.fn(),
    disconnect: vi.fn(async () => {}),
  };

  function RouteEcho() {
    const { state } = useRouter();
    return <div data-testid="route-hash">{state.hash}</div>;
  }

  const result = render(
    <RouterProvider>
      <ShellProvider value={shellValue}>
        <RailSlotProvider>
          <RouteEcho />
          <StatsPage />
          <Toaster />
        </RailSlotProvider>
      </ShellProvider>
    </RouterProvider>,
  );

  return { ...result, fetchSpy, openUploadDrawer };
}

describe("Stats helpers (granularity, drilldown routes, trend buckets)", () => {
  it("parses granularity safely and builds exact drilldown URLs", () => {
    expect(parseGranularity("24h")).toBe("24h");
    expect(parseGranularity("30d")).toBe("30d");
    expect(parseGranularity("invalid")).toBe("7d");

    expect(
      buildHash(
        buildDrilldownTarget("source_app", "腾讯会议", "7d", {
          from: "2026-12-26T00:00:00+08:00",
          to: "2027-01-02T20:00:00+08:00",
        }),
      ),
    ).toBe(
      "#/sessions?from=2026-12-26T00%3A00%3A00%2B08%3A00&granularity=7d&source_app=%E8%85%BE%E8%AE%AF%E4%BC%9A%E8%AE%AE&to=2027-01-02T20%3A00%3A00%2B08%3A00",
    );
    expect(buildHash(buildDrilldownTarget("source_app", "", "7d"))).toBe(
      "#/sessions?granularity=7d&source_app=unknown",
    );
    expect(buildHash(buildDrilldownTarget("source_type", "desktop_macos", "30d"))).toBe(
      "#/sessions?granularity=30d&source_type=desktop_macos",
    );
    expect(buildHash(buildDrilldownTarget("kind", "voice_note", "7d"))).toBe(
      "#/sessions?granularity=7d&kind=voice_note",
    );
    expect(buildHash(buildDrilldownTarget("tag", "架构评审", "7d"))).toBe(
      "#/sessions?granularity=7d&tag=%E6%9E%B6%E6%9E%84%E8%AF%84%E5%AE%A1",
    );
    expect(buildHash(buildDrilldownTarget("date", "2027-01-02"))).toBe(
      "#/sessions?date=2027-01-02",
    );
  });

  it("buckets only done sessions and attributes cross-left-boundary sessions to the first bucket (P2-5, P2-6)", () => {
    const mixedSessions: SessionSummary[] = [
      ...SAMPLE_SESSIONS,
      {
        ...SAMPLE_SESSIONS[0],
        session_id: "s-failed",
        status: "failed",
        started_at: "2027-01-02T11:30:00+08:00",
        duration_ms: 1_800_000,
      },
      {
        ...SAMPLE_SESSIONS[0],
        session_id: "s-cross-boundary",
        status: "done",
        started_at: "2026-12-26T23:30:00+08:00",
        ended_at: "2026-12-27T00:30:00+08:00",
        duration_ms: 3_600_000,
      },
    ];
    const buckets = buildTrendBuckets(
      "7d",
      "2026-12-27T00:00:00+08:00",
      "2027-01-02T20:00:00+08:00",
      mixedSessions,
    );
    expect(buckets).toHaveLength(7);
    const jan2 = buckets.find((b) => b.dateKey === "2027-01-02");
    // Only s1 (60m) counted; s-failed (30m) ignored
    expect(jan2?.mins).toBe(60);
    expect(jan2?.sessions).toBe(1);
    // Cross-left-boundary session attributed to first bucket (12-27) with 30m clamped overlap
    expect(buckets[0].dateKey).toBe("2026-12-27");
    expect(buckets[0].mins).toBe(30);
    expect(buckets[0].sessions).toBe(1);
  });
});

describe("StatsPage (Option B trend chart, URL persistence, full drilldowns, & guided empty state)", () => {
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

  it("persists granularity in URL query params and reloads matching period", async () => {
    const user = userEvent.setup();
    const { fetchSpy } = renderStatsHarness({ initialHash: "#/stats?granularity=30d" });

    await waitFor(() => {
      expect(screen.getByRole("button", { name: "近 30 天" })).toHaveAttribute(
        "aria-pressed",
        "true",
      );
    });
    expect(fetchSpy).toHaveBeenCalledWith(
      expect.stringContaining("/api/v1/stats?granularity=30d"),
      expect.anything(),
    );

    await user.click(screen.getByRole("button", { name: "近 24 小时" }));
    await waitFor(() => {
      expect(screen.getByTestId("route-hash")).toHaveTextContent("#/stats?granularity=24h");
    });
    expect(screen.getByTestId("stats-timezone").textContent).not.toMatch(/\bLocal\b/i);
  });

  it("never exposes raw English enums and drills down accurately across all dimensions", async () => {
    const user = userEvent.setup();
    renderStatsHarness({ initialHash: "#/stats?granularity=7d" });

    expect(await screen.findByText("腾讯会议")).toBeInTheDocument();
    expect(screen.getByText("未标注应用")).toBeInTheDocument();
    expect(screen.queryByText("unknown")).not.toBeInTheDocument();

    // Unknown app row is now drillable to source_app=unknown with full rolling window params
    await user.click(screen.getByRole("button", { name: /未标注应用/ }));
    await waitFor(() => {
      const hash = screen.getByTestId("route-hash").textContent ?? "";
      expect(hash).toContain("source_app=unknown");
      expect(hash).toContain("granularity=7d");
      expect(hash).toContain("from=2026-12-26T00%3A00%3A00%2B08%3A00");
      expect(hash).toContain("to=2027-01-02T20%3A00%3A00%2B08%3A00");
    });

    // Switch to 来源类型 tab -> must show localized Chinese labels, never desktop_macos/offline_bean
    await user.click(screen.getByRole("tab", { name: "来源类型" }));
    expect(await screen.findByText("macOS 电脑内录")).toBeInTheDocument();
    expect(screen.getByText("离线录音豆")).toBeInTheDocument();
    expect(screen.queryByText("desktop_macos")).not.toBeInTheDocument();
    expect(screen.queryByText("offline_bean")).not.toBeInTheDocument();

    // Click source_type row -> drills down with source_type=desktop_macos and stats window
    await user.click(screen.getByRole("button", { name: /macOS 电脑内录/ }));
    await waitFor(() => {
      const hash = screen.getByTestId("route-hash").textContent ?? "";
      expect(hash).toContain("source_type=desktop_macos");
      expect(hash).toContain("granularity=7d");
      expect(hash).toContain("from=");
      expect(hash).toContain("to=");
    });

    // Click kind quick card -> drills down with kind=meeting
    await user.click(screen.getByRole("button", { name: /会议.*60\.5%/ }));
    await waitFor(() => {
      const hash = screen.getByTestId("route-hash").textContent ?? "";
      expect(hash).toContain("kind=meeting");
      expect(hash).toContain("granularity=7d");
    });

    // Click tag cloud pill -> drills down with tag=架构评审
    await user.click(screen.getByRole("button", { name: /#架构评审/ }));
    await waitFor(() => {
      const hash = screen.getByTestId("route-hash").textContent ?? "";
      expect(hash).toContain("tag=%E6%9E%B6%E6%9E%84%E8%AF%84%E5%AE%A1");
      expect(hash).toContain("granularity=7d");
    });

    // Click pending drafts card -> navigates to #/drafts
    await user.click(screen.getByTestId("stats-drafts-card"));
    await waitFor(() => {
      expect(screen.getByTestId("route-hash")).toHaveTextContent("#/drafts");
    });
  });

  it("renders single focused empty guidance with actionable drafts card, 30d switch, upload drawer, and settings link", async () => {
    const user = userEvent.setup();
    const { openUploadDrawer } = renderStatsHarness({
      initialHash: "#/stats?granularity=24h",
      statsByGranularity: {
        "24h": EMPTY_STATS,
        "30d": SAMPLE_STATS,
      },
      pendingDraftsCount: 3,
    });

    const emptyRoot = await screen.findByTestId("stats-empty-state");
    expect(emptyRoot).toHaveTextContent("近 24 小时暂无已完成的语音记忆");
    expect(emptyRoot).toHaveTextContent("待审草稿");
    expect(emptyRoot).toHaveTextContent("3 条");

    await user.click(screen.getByRole("button", { name: "上传本地音频" }));
    expect(openUploadDrawer).toHaveBeenCalledTimes(1);

    await user.click(screen.getByRole("button", { name: "切换至近 30 天查看历史" }));
    await waitFor(() => {
      expect(screen.getByTestId("route-hash")).toHaveTextContent("#/stats?granularity=30d");
    });
    expect(await screen.findByText("腾讯会议")).toBeInTheDocument();
  });

  it("paginates sessions with cursor and shows explicit trend error without hiding KPIs when trend fetch fails (P2-4, P2-11)", async () => {
    window.location.hash = "#/stats?granularity=7d";
    let sessionCall = 0;
    const fetchSpy = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith("/api/v1/stats")) {
        return new Response(JSON.stringify(SAMPLE_STATS), { status: 200 });
      }
      if (url.startsWith("/api/v1/sessions")) {
        sessionCall += 1;
        if (sessionCall === 1) {
          return new Response(
            JSON.stringify({
              sessions: [SAMPLE_SESSIONS[0]],
              has_more: true,
              next_cursor: "cur_2",
            }),
            { status: 200 },
          );
        }
        return new Response(
          JSON.stringify({
            sessions: [
              {
                ...SAMPLE_SESSIONS[0],
                session_id: "s2",
                started_at: "2027-01-01T10:00:00+08:00",
                ended_at: "2027-01-01T10:45:00+08:00",
                duration_ms: 2_700_000,
              },
            ],
            has_more: false,
          }),
          { status: 200 },
        );
      }
      return new Response(JSON.stringify({}), { status: 200 });
    });
    vi.stubGlobal("fetch", fetchSpy);

    const shellValue: ShellContextValue = {
      capabilities: {
        version: "0.1.7",
        max_upload_bytes: 500_000_000,
        timezone: "UTC",
        asr_configured: true,
        asr_backend: "seed_asr",
        local_infer_active: false,
        local_infer_online: false,
        llm_configured: true,
        correction_enabled: true,
        embedding_configured: false,
        voiceprint_enabled: true,
      },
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

    const { unmount } = render(
      <RouterProvider>
        <ShellProvider value={shellValue}>
          <RailSlotProvider>
            <StatsPage />
            <Toaster />
          </RailSlotProvider>
        </ShellProvider>
      </RouterProvider>,
    );

    expect(await screen.findByText("60m")).toBeInTheDocument();
    expect(await screen.findByText("45m")).toBeInTheDocument();
    expect(fetchSpy).toHaveBeenCalledWith(
      expect.stringContaining("include_not_participated=true"),
      expect.anything(),
    );
    expect(fetchSpy).toHaveBeenCalledWith(
      expect.stringContaining("cursor=cur_2"),
      expect.anything(),
    );
    unmount();

    // Now simulate sessions failure -> trend error card shown while KPI stays visible
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url.startsWith("/api/v1/stats")) {
          return new Response(JSON.stringify(SAMPLE_STATS), { status: 200 });
        }
        if (url.startsWith("/api/v1/sessions")) {
          return new Response(JSON.stringify({ error: "db busy" }), { status: 500 });
        }
        return new Response(JSON.stringify({}), { status: 200 });
      }),
    );

    render(
      <RouterProvider>
        <ShellProvider value={shellValue}>
          <RailSlotProvider>
            <StatsPage />
            <Toaster />
          </RailSlotProvider>
        </ShellProvider>
      </RouterProvider>,
    );

    expect(await screen.findByTestId("stats-trend-error")).toHaveTextContent("趋势明细加载失败");
    expect(screen.getByRole("button", { name: "重试趋势" })).toBeInTheDocument();
    expect(screen.getByText("28 场")).toBeInTheDocument();
  });

  it("keeps drilldown granularity aligned with loaded stats response during period switch and respects server capabilities timezone (Codex P2-4 & Note 1)", async () => {
    window.location.hash = "#/stats?granularity=7d";
    let resolve30d!: (resp: Response) => void;
    const statsUrls: string[] = [];

    vi.stubGlobal(
      "fetch",
      vi.fn((input: RequestInfo | URL) => {
        const url = String(input);
        if (url.startsWith("/api/v1/stats")) {
          statsUrls.push(url);
          const qs = new URLSearchParams(url.split("?")[1] || "");
          if (qs.get("granularity") === "30d") {
            return new Promise<Response>((resolve) => {
              resolve30d = resolve;
            });
          }
          return Promise.resolve(new Response(JSON.stringify(SAMPLE_STATS), { status: 200 }));
        }
        if (url.startsWith("/api/v1/sessions")) {
          return Promise.resolve(
            new Response(JSON.stringify({ sessions: SAMPLE_SESSIONS, has_more: false }), {
              status: 200,
            }),
          );
        }
        return Promise.resolve(new Response(JSON.stringify({}), { status: 200 }));
      }),
    );

    const shellValue: ShellContextValue = {
      capabilities: {
        version: "0.1.7",
        max_upload_bytes: 500_000_000,
        timezone: "Asia/Shanghai",
        asr_configured: true,
        asr_backend: "seed_asr",
        local_infer_active: false,
        local_infer_online: false,
        llm_configured: true,
        correction_enabled: true,
        embedding_configured: false,
        voiceprint_enabled: true,
      },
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

    function RouteEcho() {
      const { state } = useRouter();
      return <div data-testid="route-hash">{state.hash}</div>;
    }

    const user = userEvent.setup();
    render(
      <RouterProvider>
        <ShellProvider value={shellValue}>
          <RailSlotProvider>
            <RouteEcho />
            <StatsPage />
            <Toaster />
          </RailSlotProvider>
        </ShellProvider>
      </RouterProvider>,
    );

    // Wait for initial 7d stats & verify server capabilities timezone (Asia/Shanghai) is honored
    expect(await screen.findByText("腾讯会议")).toBeInTheDocument();
    expect(screen.getByTestId("stats-timezone")).toHaveTextContent("Asia/Shanghai (UTC+8)");
    expect(statsUrls[0]).toContain("timezone=Asia%2FShanghai");

    // Click 近 30 天 (response intentionally delayed), then immediately drill down on loaded 7d row
    await user.click(screen.getByRole("button", { name: "近 30 天" }));
    await waitFor(() => {
      expect(typeof resolve30d).toBe("function");
    });

    await user.click(screen.getByRole("button", { name: /腾讯会议/ }));
    await waitFor(() => {
      const hash = screen.getByTestId("route-hash").textContent ?? "";
      expect(hash).toContain("granularity=7d");
      expect(hash).toContain("from=2026-12-26T00%3A00%3A00%2B08%3A00");
      expect(hash).not.toContain("granularity=30d");
    });

    resolve30d(
      new Response(JSON.stringify({ ...SAMPLE_STATS, period: "30d" }), { status: 200 }),
    );
  });
});
