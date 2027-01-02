import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { RailSlotProvider, ShellProvider, type ShellContextValue } from "@/app/shell-context";
import { Toaster } from "@/components/ui";
import { clearStoredToken, saveStoredToken } from "@/lib/api";
import { RouterProvider } from "@/lib/router";
import { notify } from "@/lib/toast";
import { DraftsPage } from "../DraftsPage";
import type { DraftRecord } from "../draftsApi";

function makeShellValue(overrides: Partial<ShellContextValue> = {}): ShellContextValue {
  return {
    capabilities: null,
    refreshCapabilities: vi.fn(async () => {}),
    pendingDraftsCount: 5,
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
    ...overrides,
  };
}

function createFixtureDrafts(): DraftRecord[] {
  return [
    {
      draft_id: "draft-001",
      session_id: "sess-001",
      session_title: "Q1 端云语音流水线评审",
      edit_type: "rename_speaker",
      source: "hybrid",
      status: "pending_review",
      created_at: "2027-01-02T06:30:00Z",
      diff_preview: "spk_2: spk_2 -> 赵明远",
      reason: "跨场声纹匹配命中已建档人物「赵明远」。",
      payload_json: JSON.stringify({
        speaker_label: "spk_2",
        display_name: "赵明远",
        speaker_id: "spk-zmy",
        confidence: 0.91,
      }),
      voiceprint: {
        speaker_label: "spk_2",
        display_name: "赵明远",
        speaker_id: "spk-zmy",
        confidence: 0.91,
        speech_ms: 14200,
        sample_start_ms: 74000,
        sample_end_ms: 79000,
        conflict: false,
        candidates: [
          { speaker_id: "spk-zmy", display_name: "赵明远", score: 0.91, same_device: true },
          { speaker_id: "spk-cjx", display_name: "陈景行", score: 0.61, same_device: false },
        ],
      },
    },
    {
      draft_id: "draft-002",
      session_id: "sess-002",
      session_title: "客户端蓝牙断流 Watchdog 复盘会",
      edit_type: "rename_speaker",
      source: "voiceprint",
      status: "pending_review",
      created_at: "2027-01-02T05:30:00Z",
      diff_preview: "spk_1: spk_1 -> 赵明远",
      reason: "历史会话自动追认命中「赵明远」。",
      payload_json: JSON.stringify({
        speaker_label: "spk_1",
        display_name: "赵明远",
      }),
      voiceprint: {
        speaker_label: "spk_1",
        display_name: "赵明远",
        confidence: 0.86,
        speech_ms: 9800,
        sample_start_ms: 262000,
        sample_end_ms: 267000,
        conflict: true,
        conflict_reason: "声纹匹配为「赵明远」，但上下文称呼出现「老陈」。",
      },
    },
    {
      draft_id: "draft-003",
      session_id: "sess-003",
      session_title: "桌面端 nsh 托盘内存优化讨论",
      edit_type: "update_tags",
      source: "pipeline",
      status: "pending_review",
      created_at: "2027-01-02T04:10:00Z",
      diff_preview: "tags: [桌面端, 未分类] -> [桌面端, 内存优化, 发布清单]",
      reason: "补全技术模块标签并移除占位标签。",
      payload_json: JSON.stringify({
        tags: ["桌面端", "内存优化", "发布清单"],
      }),
    },
    {
      draft_id: "draft-004",
      session_id: "sess-004",
      session_title: "2027-01-02 09:30 录音",
      edit_type: "update_title",
      source: "external",
      status: "pending_review",
      created_at: "2027-01-02T03:00:00Z",
      diff_preview: "2027-01-02 09:30 录音 -> 声纹跨场追认阈值对齐",
      reason: "外部 Agent 提议将默认时间戳替换为具体议题。",
      payload_json: JSON.stringify({
        title: "声纹跨场追认阈值对齐",
      }),
    },
    {
      draft_id: "draft-005",
      session_id: "sess-005",
      session_title: "周末产品方向闲聊",
      edit_type: "update_kind",
      source: "llm",
      status: "pending_review",
      created_at: "2027-01-02T02:00:00Z",
      diff_preview: "kind: conversation -> meeting",
      reason: "包含明确议程与分工，建议归类为会议。",
      payload_json: JSON.stringify({ kind: "meeting" }),
    },
    {
      draft_id: "draft-006",
      session_id: "sess-006",
      session_title: "热词召回率评测记录",
      edit_type: "update_summary",
      source: "external_agent",
      status: "approved",
      created_at: "2027-01-01T10:00:00Z",
      reviewed_at: "2027-01-01T11:00:00Z",
      diff_preview: "summary: 讨论热词召回 -> 确认热词召回率达到 96%",
      reason: "补充评测结论。",
      payload_json: JSON.stringify({ summary: "确认热词召回率达到 96%" }),
    },
  ];
}

function renderDrafts(shellValue: ShellContextValue) {
  return render(
    <RouterProvider>
      <ShellProvider value={shellValue}>
        <RailSlotProvider>
          <DraftsPage />
          <Toaster />
        </RailSlotProvider>
      </ShellProvider>
    </RouterProvider>,
  );
}

describe("DraftsPage (Option B Master-Detail Workbench)", () => {
  beforeEach(() => {
    window.location.hash = "#/drafts";
    saveStoredToken("test-token", false);
    notify.dismiss();
  });

  afterEach(() => {
    vi.restoreAllMocks();
    clearStoredToken();
    notify.dismiss();
  });

  it("renders Chinese labels with zero raw enums, displays real session_title, and collapses tech details by default", async () => {
    const fixtures = createFixtureDrafts();
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url.startsWith("/api/v1/drafts")) {
          return new Response(JSON.stringify({ drafts: fixtures, total: fixtures.length }), {
            status: 200,
          });
        }
        return new Response(JSON.stringify({}), { status: 200 });
      }),
    );

    const user = userEvent.setup();
    renderDrafts(makeShellValue());

    await waitFor(() => {
      expect(screen.getByRole("heading", { name: "Q1 端云语音流水线评审" })).toBeInTheDocument();
    });

    // Zero raw enum leakage in visible text
    const bodyText = document.body.textContent ?? "";
    expect(bodyText).not.toContain("rename_speaker");
    expect(bodyText).not.toContain("update_tags");
    expect(bodyText).not.toContain("voiceprint");
    expect(bodyText).not.toContain("hybrid");
    expect(bodyText).not.toContain("external");
    expect(bodyText).not.toContain("Approve");
    expect(bodyText).not.toContain("Reject");
    expect(bodyText).not.toContain("sess-004");

    // Chinese type + source labels + candidate similarity progress bars
    const inspector = screen.getByRole("region", { name: "草稿检视台" });
    expect(within(inspector).getByText("重命名说话人")).toBeInTheDocument();
    expect(within(inspector).getByText("声纹 + AI 联合")).toBeInTheDocument();
    expect(within(inspector).getByRole("progressbar", { name: /赵明远/ })).toHaveAttribute(
      "value",
      "91",
    );

    // Tech details collapsed by default, expands on click
    expect(screen.queryByTestId("draft-tech-panel")).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: /技术详情/ }));
    expect(screen.getByTestId("draft-tech-panel")).toBeInTheDocument();
    expect(screen.getByTestId("draft-tech-panel").textContent).toContain("draft-001");
    expect(screen.getByTestId("draft-tech-panel").textContent).toContain("sess-001");

    // Switch to update_tags draft and verify keep / +add / -remove structured diff
    await user.click(screen.getByText("桌面端 nsh 托盘内存优化讨论"));
    expect(within(inspector).getByText("更新标签")).toBeInTheDocument();
    expect(within(inspector).getByText("AI 推断")).toBeInTheDocument();
    expect(within(inspector).getByText("#桌面端")).toBeInTheDocument();
    expect(within(inspector).getByText("+ #内存优化")).toBeInTheDocument();
    expect(within(inspector).getByText("- #未分类")).toBeInTheDocument();

    // Switch to update_kind draft and verify Chinese kind diff
    await user.click(screen.getByText("周末产品方向闲聊"));
    expect(within(inspector).getByText("更新类型")).toBeInTheDocument();
    expect(within(inspector).getByText("对话")).toBeInTheDocument();
    expect(within(inspector).getByText("会议")).toBeInTheDocument();

    // Clicking 打开会话 navigates to #/sessions/sess-005
    await user.click(within(inspector).getByRole("button", { name: /打开会话/ }));
    expect(window.location.hash).toBe("#/sessions/sess-005");
  });

  it("supports approve-and-next continuous flow and quick-group batch review", async () => {
    let drafts = createFixtureDrafts();
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.startsWith("/api/v1/drafts/draft-001/approve") && init?.method === "POST") {
        drafts = drafts.map((d) =>
          d.draft_id === "draft-001" ? { ...d, status: "approved" } : d,
        );
        return new Response(
          JSON.stringify({ ...drafts[0], status: "approved" }),
          { status: 200 },
        );
      }
      if (url === "/api/v1/drafts/batch-review" && init?.method === "POST") {
        const body = JSON.parse(String(init.body)) as { draft_ids: string[]; action: string };
        const idSet = new Set(body.draft_ids);
        drafts = drafts.map((d) =>
          idSet.has(d.draft_id)
            ? { ...d, status: body.action === "approve" ? "approved" : "rejected" }
            : d,
        );
        return new Response(
          JSON.stringify({ action: body.action, processed: body.draft_ids.length, drafts: [] }),
          { status: 200 },
        );
      }
      if (url.startsWith("/api/v1/drafts")) {
        const qs = new URL(url, "http://localhost").searchParams;
        const st = qs.get("status");
        const filtered = st ? drafts.filter((d) => d.status === st) : drafts;
        return new Response(JSON.stringify({ drafts: filtered, total: filtered.length }), {
          status: 200,
        });
      }
      return new Response(JSON.stringify({}), { status: 200 });
    });
    vi.stubGlobal("fetch", fetchMock);

    const refreshPendingDraftsCount = vi.fn(async () => {});
    const user = userEvent.setup();
    renderDrafts(makeShellValue({ refreshPendingDraftsCount }));

    await waitFor(() => {
      expect(screen.getByRole("heading", { name: "Q1 端云语音流水线评审" })).toBeInTheDocument();
    });

    // Quick-group button for 赵明远 (2 pending rename drafts)
    await user.click(screen.getByRole("button", { name: /选「赵明远」\(2\)/ }));
    expect(screen.getByText("已选 2 条")).toBeInTheDocument();

    // Clear selection and test single "批准并下一条"
    await user.click(screen.getByRole("button", { name: "取消" }));
    await user.click(screen.getByRole("button", { name: /批准并下一条/ }));

    await waitFor(() => {
      expect(
        screen.getByRole("heading", { name: "客户端蓝牙断流 Watchdog 复盘会" }),
      ).toBeInTheDocument();
    });
    expect(refreshPendingDraftsCount).toHaveBeenCalled();

    // Select all remaining pending drafts and batch reject
    await user.click(screen.getByRole("button", { name: "全选待审" }));
    expect(screen.getByText("已选 4 条")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "批量拒绝" }));

    await waitFor(() => {
      expect(screen.getByText("队列已清空，暂无待审草稿。")).toBeInTheDocument();
    });
    expect(
      fetchMock.mock.calls.some(
        ([u, init]) => String(u) === "/api/v1/drafts/batch-review" && init?.method === "POST",
      ),
    ).toBe(true);
  });

  it("queries pending drafts independently from reviewed history, warns on empty key_conclusions, and ignores stale refresh/audio loads", async () => {
    const requestedUrls: string[] = [];
    const clearingDraft: DraftRecord = {
      draft_id: "draft-clear",
      session_id: "sess-clear",
      session_title: "季度复盘摘要调整",
      edit_type: "update_summary",
      source: "external",
      status: "pending_review",
      created_at: "2027-01-02T07:00:00Z",
      diff_preview: "summary: 旧摘要 -> 精简新摘要 (key_conclusions: 0)",
      reason: "合并重复结论并清空旧结论列表。",
      payload_json: JSON.stringify({ summary: "精简新摘要", key_conclusions: [] }),
    };
    const audioDraft: DraftRecord = createFixtureDrafts()[0];

    let pendingList: DraftRecord[] = [audioDraft, clearingDraft];
    let resolveStaleAudio!: (resp: Response) => void;
    let resolveStaleRefresh!: (resp: Response) => void;
    let pendingListCalls = 0;

    const audioPlaySpy = vi.fn(async () => {});
    vi.stubGlobal(
      "Audio",
      vi.fn(() => ({
        play: audioPlaySpy,
        pause: vi.fn(),
        load: vi.fn(),
        removeAttribute: vi.fn(),
      })),
    );
    const origCreateObjectURL = URL.createObjectURL;
    URL.createObjectURL = vi.fn(() => "blob:mock-audio");

    vi.stubGlobal(
      "fetch",
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        requestedUrls.push(url);

        if (url.includes("/audio-preview")) {
          return new Promise<Response>((resolve) => {
            resolveStaleAudio = resolve;
          });
        }
        if (url.startsWith("/api/v1/drafts/draft-001/approve") && init?.method === "POST") {
          pendingList = pendingList.filter((d) => d.draft_id !== "draft-001");
          return Promise.resolve(
            new Response(JSON.stringify({ ...audioDraft, status: "approved" }), { status: 200 }),
          );
        }
        if (url.startsWith("/api/v1/drafts/draft-clear/approve") && init?.method === "POST") {
          pendingList = pendingList.filter((d) => d.draft_id !== "draft-clear");
          return Promise.resolve(
            new Response(JSON.stringify({ ...clearingDraft, status: "approved" }), { status: 200 }),
          );
        }
        if (url.startsWith("/api/v1/drafts?")) {
          const qs = new URL(url, "http://localhost").searchParams;
          const status = qs.get("status");
          if (status === "pending_review") {
            pendingListCalls += 1;
            if (pendingListCalls === 2) {
              // Simulate a slow refresh from approving draft-001 that resolves AFTER draft-clear is also approved.
              const snapshot = [clearingDraft];
              return new Promise<Response>((resolve) => {
                resolveStaleRefresh = resolve;
                void snapshot;
              });
            }
            const total = pendingListCalls === 1 ? 125 : pendingList.length;
            return Promise.resolve(
              new Response(JSON.stringify({ drafts: pendingList, total }), { status: 200 }),
            );
          }
          if (status === "approved") {
            return Promise.resolve(new Response(JSON.stringify({ drafts: [], total: 110 }), { status: 200 }));
          }
          if (status === "rejected") {
            return Promise.resolve(new Response(JSON.stringify({ drafts: [], total: 30 }), { status: 200 }));
          }
        }
        return Promise.resolve(new Response(JSON.stringify({}), { status: 200 }));
      }),
    );

    const user = userEvent.setup();
    try {
      renderDrafts(makeShellValue());

      await waitFor(() => {
        expect(screen.getByRole("tab", { name: "待审 125" })).toBeInTheDocument();
      });
      expect(screen.getByRole("tab", { name: "已处理 140" })).toBeInTheDocument();
      expect(screen.getByText(/共 125 条待审/)).toBeInTheDocument();
      expect(requestedUrls.some((u) => u.includes("status=pending_review"))).toBe(true);

      // Start loading audio for draft-001, then immediately approve-and-next before audio finishes loading.
      await user.click(screen.getByRole("button", { name: /试听原声片段/ }));
      await user.click(screen.getByRole("button", { name: /批准并下一条/ }));

      // Now inspecting clearingDraft: verify empty key_conclusions clearing warning is shown!
      await waitFor(() => {
        expect(screen.getByText(/同步清空核心结论/)).toBeInTheDocument();
      });

      // Late audio blob from draft-001 arrives -> must be ignored and NOT play!
      resolveStaleAudio(
        new Response(new Blob(["RIFF"], { type: "audio/wav" }), {
          status: 200,
          headers: { "content-type": "audio/wav" },
        }),
      );
      await Promise.resolve();
      expect(audioPlaySpy).not.toHaveBeenCalled();

      // Approve clearingDraft while refresh from draft-001 is still in flight
      await user.click(screen.getByRole("button", { name: /批准并下一条/ }));
      await waitFor(() => {
        expect(screen.getByText("队列已清空，暂无待审草稿。")).toBeInTheDocument();
      });

      // Now resolve the stale refresh from draft-001 that still contained clearingDraft -> must be ignored!
      resolveStaleRefresh(
        new Response(JSON.stringify({ drafts: [clearingDraft], total: 1 }), { status: 200 }),
      );
      await new Promise((r) => setTimeout(r, 20));
      expect(screen.getByText("队列已清空，暂无待审草稿。")).toBeInTheDocument();
    } finally {
      URL.createObjectURL = origCreateObjectURL;
    }
  });

  it("ignores stale targeted session failure and focuses switched off-page session after response arrives (Codex P2-1 & P2-2)", async () => {
    const baseDraft: DraftRecord = {
      draft_id: "draft-other",
      session_id: "s-other",
      session_title: "会话 s-other",
      edit_type: "update_title",
      payload_json: JSON.stringify({ title: "新标题" }),
      diff_preview: "旧标题 -> 新标题",
      reason: "默认首屏草稿",
      status: "pending_review",
      source: "llm",
      created_at: "2027-01-02T09:00:00+08:00",
    };
    const draftA: DraftRecord = {
      ...baseDraft,
      draft_id: "draft-a",
      session_id: "s-a",
      session_title: "会话 s-a",
      reason: "定位会话 A 的草稿",
    };
    const draftB: DraftRecord = {
      ...baseDraft,
      draft_id: "draft-b",
      session_id: "s-b",
      session_title: "会话 s-b",
      reason: "定位会话 B 的草稿",
    };

    let rejectOldTargetedA!: (err: Error) => void;
    let resolveTargetedB!: (resp: Response) => void;
    let targetedACalls = 0;

    vi.stubGlobal(
      "fetch",
      vi.fn((input: RequestInfo | URL) => {
        const url = String(input);
        if (url.startsWith("/api/v1/drafts?")) {
          const qs = new URL(url, "http://localhost").searchParams;
          const status = qs.get("status");
          const sid = qs.get("session_id");
          if (status === "pending_review" && sid === "s-a") {
            targetedACalls += 1;
            if (targetedACalls === 1) {
              return new Promise<Response>((_, reject) => {
                rejectOldTargetedA = reject;
              });
            }
            return Promise.resolve(
              new Response(JSON.stringify({ drafts: [draftA], total: 1 }), { status: 200 }),
            );
          }
          if (status === "pending_review" && sid === "s-b") {
            return new Promise<Response>((resolve) => {
              resolveTargetedB = resolve;
            });
          }
          if (status === "pending_review") {
            return Promise.resolve(
              new Response(JSON.stringify({ drafts: [baseDraft], total: 101 }), { status: 200 }),
            );
          }
          return Promise.resolve(
            new Response(JSON.stringify({ drafts: [], total: 0 }), { status: 200 }),
          );
        }
        return Promise.resolve(new Response(JSON.stringify({}), { status: 200 }));
      }),
    );

    window.location.hash = "#/drafts?session_id=s-a";
    renderDrafts(makeShellValue());

    await waitFor(() => {
      expect(typeof rejectOldTargetedA).toBe("function");
    });

    // Switch to s-b inside the same DraftsPage instance while s-a's targeted fetch is still pending.
    act(() => {
      window.location.hash = "#/drafts?session_id=s-b";
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });

    await waitFor(() => {
      expect(typeof resolveTargetedB).toBe("function");
    });

    expect(screen.getByTestId("drafts-session-focus-banner")).toHaveTextContent(
      "正在定位关联会话草稿…",
    );

    // Resolve s-b first -> inspector must focus draft-b!
    resolveTargetedB(new Response(JSON.stringify({ drafts: [draftB], total: 1 }), { status: 200 }));
    await waitFor(() => {
      expect(screen.getByText("定位会话 B 的草稿")).toBeInTheDocument();
    });
    expect(screen.getByTestId("drafts-session-focus-banner")).toHaveTextContent(
      "已定位关联会话草稿（1 条）",
    );

    // Now the stale targeted request for s-a fails -> must NOT overwrite s-b with stale baseDraft!
    rejectOldTargetedA(new Error("stale network failure"));
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.getByText("定位会话 B 的草稿")).toBeInTheDocument();
  });
});
