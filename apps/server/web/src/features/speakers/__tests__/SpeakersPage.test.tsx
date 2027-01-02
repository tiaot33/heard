import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  RailSlotProvider,
  ShellProvider,
  useRailSlots,
  type ShellContextValue,
} from "@/app/shell-context";
import { Toaster } from "@/components/ui";
import { clearStoredToken, saveStoredToken } from "@/lib/api";
import { RouterProvider } from "@/lib/router";
import { notify } from "@/lib/toast";
import type { SpeakerDirectoryItem } from "@/lib/types";
import { SpeakersPage } from "../SpeakersPage";
import type { SpeakerEmbeddingRecord, VoiceprintClustersResponse } from "../speakersApi";

function makeShellValue(overrides: Partial<ShellContextValue> = {}): ShellContextValue {
  return {
    capabilities: null,
    refreshCapabilities: vi.fn(async () => {}),
    pendingDraftsCount: 0,
    refreshPendingDraftsCount: vi.fn(async () => {}),
    railTab: "people",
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

function RailSlotPreview() {
  const slots = useRailSlots();
  return <aside aria-label="侧栏人物槽位">{slots.people}</aside>;
}

function createSpeakersFixture(): SpeakerDirectoryItem[] {
  return [
    {
      speaker_id: "spk-self",
      display_name: "我（杜然）",
      is_self: true,
      notes: "主理人账号，默认绑定本机麦克风左声道与个人离线录音豆。",
      session_count: 42,
      verified_embedding_count: 12,
      embeddings_by_source_type: { desktop_macos: 8, offline_bean: 4 },
      created_at: "2026-12-01T00:00:00Z",
      updated_at: "2027-01-01T00:00:00Z",
    },
    {
      speaker_id: "spk-zmy",
      display_name: "赵明远",
      is_self: false,
      notes: "系统架构师，负责服务端转写流水线与声纹自闭环。",
      session_count: 18,
      verified_embedding_count: 2,
      embeddings_by_source_type: { desktop_macos: 2 },
      created_at: "2026-12-02T00:00:00Z",
      updated_at: "2027-01-01T00:00:00Z",
    },
    {
      speaker_id: "spk-zmy-dup",
      display_name: "赵明远（录音豆）",
      is_self: false,
      notes: "早期线下会议手动建档的重复人物。",
      session_count: 3,
      verified_embedding_count: 1,
      embeddings_by_source_type: { offline_bean: 1 },
      created_at: "2026-12-05T00:00:00Z",
      updated_at: "2027-01-01T00:00:00Z",
    },
  ];
}

function createEmbeddingsFixture(): Record<string, SpeakerEmbeddingRecord[]> {
  return {
    "spk-self": [
      {
        id: "emb-self-1",
        speaker_id: "spk-self",
        session_id: "sess-001",
        session_title: "Q1 端云语音流水线评审",
        speaker_label: "[我]",
        source_type: "desktop_macos",
        model_id: "wespeaker-cnceleb-resnet34-lm-v1",
        speech_ms: 22400,
        quality_score: 0.96,
        verified: true,
        sample_start_ms: 18000,
        sample_end_ms: 24000,
        created_at: "2027-01-02T06:00:00Z",
      },
    ],
    "spk-zmy": [
      {
        id: "emb-zmy-1",
        speaker_id: "spk-zmy",
        session_id: "sess-001",
        session_title: "Q1 端云语音流水线评审",
        speaker_label: "spk_2",
        source_type: "desktop_macos",
        model_id: "wespeaker-cnceleb-resnet34-lm-v1",
        speech_ms: 14200,
        quality_score: 0.94,
        verified: true,
        sample_start_ms: 74000,
        sample_end_ms: 79000,
        created_at: "2027-01-02T06:00:00Z",
      },
      {
        id: "emb-zmy-2",
        speaker_id: "spk-zmy",
        session_id: "sess-002",
        session_title: "SeedASR 并发限流排查记录",
        speaker_label: "spk_1",
        source_type: "offline_bean",
        model_id: "wespeaker-cnceleb-resnet34-lm-v1",
        speech_ms: 9600,
        quality_score: 0.87,
        verified: true,
        sample_start_ms: 340000,
        sample_end_ms: 346000,
        created_at: "2027-01-01T06:00:00Z",
      },
    ],
  };
}

function createClustersFixture(): VoiceprintClustersResponse {
  return {
    enabled: true,
    model_id: "wespeaker-cnceleb-resnet34-lm-v1",
    threshold: 0.72,
    total_unmatched: 4,
    pending_draft_samples: 0,
    multi_session_clusters: 1,
    singleton_clusters: 0,
    clusters: [
      {
        cluster_id: "cluster-01",
        session_count: 3,
        total_speech_ms: 38600,
        source_types: { desktop_macos: 2, offline_bean: 1 },
        suggested_name: {
          display_name: "周叙言",
          hit_sessions: 2,
          avg_confidence: 0.89,
        },
        representative: {
          embedding_id: "emb-cl-1",
          session_id: "sess-001",
          session_title: "Q1 端云语音流水线评审",
          session_started_at: "2027-01-02T06:00:00Z",
          speaker_label: "spk_5",
          source_type: "desktop_macos",
          speech_ms: 16400,
          quality_score: 0.93,
          sample_start_ms: 724000,
          sample_end_ms: 730000,
          similarity: 1.0,
        },
        members: [
          {
            embedding_id: "emb-cl-1",
            session_id: "sess-001",
            session_title: "Q1 端云语音流水线评审",
            session_started_at: "2027-01-02T06:00:00Z",
            speaker_label: "spk_5",
            source_type: "desktop_macos",
            speech_ms: 16400,
            quality_score: 0.93,
            sample_start_ms: 724000,
            sample_end_ms: 730000,
            similarity: 1.0,
          },
          {
            embedding_id: "emb-cl-2",
            session_id: "sess-009",
            session_title: "MCP 工具契约评审",
            session_started_at: "2027-01-01T06:00:00Z",
            speaker_label: "spk_3",
            source_type: "offline_bean",
            speech_ms: 12200,
            quality_score: 0.9,
            sample_start_ms: 120000,
            sample_end_ms: 126000,
            similarity: 0.89,
          },
        ],
      },
    ],
  };
}

function renderSpeakers(shellValue: ShellContextValue) {
  return render(
    <RouterProvider>
      <ShellProvider value={shellValue}>
        <RailSlotProvider>
          <RailSlotPreview />
          <SpeakersPage />
          <Toaster />
        </RailSlotProvider>
      </ShellProvider>
    </RouterProvider>,
  );
}

describe("SpeakersPage (Option B Master-Detail Workbench)", () => {
  beforeEach(() => {
    window.location.hash = "#/speakers";
    saveStoredToken("test-token", false);
    notify.dismiss();
  });

  afterEach(() => {
    vi.restoreAllMocks();
    clearStoredToken();
    notify.dismiss();
  });

  it("filters speakers live, avoids (is_self) noise, registers non-duplicate rail slot, and drills down to #/sessions?speaker=...", async () => {
    const speakers = createSpeakersFixture();
    const embeddings = createEmbeddingsFixture();
    const clusters = createClustersFixture();

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/api/v1/speakers") {
          return new Response(JSON.stringify({ speakers }), { status: 200 });
        }
        if (url === "/api/v1/voiceprint/clusters") {
          return new Response(JSON.stringify(clusters), { status: 200 });
        }
        if (url === "/api/v1/voiceprint/status") {
          return new Response(
            JSON.stringify({ enabled: true, mode: "onnx", model_id: clusters.model_id }),
            { status: 200 },
          );
        }
        if (url === "/api/v1/hotwords") {
          return new Response(JSON.stringify({ hotwords: [{ term: "heard", created_at: "" }] }), {
            status: 200,
          });
        }
        const embMatch = url.match(/^\/api\/v1\/speakers\/([^/]+)\/embeddings$/);
        if (embMatch) {
          const id = decodeURIComponent(embMatch[1]);
          return new Response(JSON.stringify({ embeddings: embeddings[id] ?? [] }), { status: 200 });
        }
        return new Response(JSON.stringify({}), { status: 200 });
      }),
    );

    const user = userEvent.setup();
    renderSpeakers(makeShellValue());

    await waitFor(() => {
      expect(screen.getByRole("heading", { name: "我（杜然）" })).toBeInTheDocument();
    });

    // Clean 本人 badge, never (is_self)
    expect(document.body.textContent).not.toContain("is_self");
    expect(screen.getAllByText("本人").length).toBeGreaterThan(0);

    // Rail slot summary registered without duplicating speaker rows
    const rail = screen.getByRole("complementary", { name: "侧栏人物槽位" });
    expect(within(rail).getByTestId("speakers-rail-summary")).toBeInTheDocument();
    expect(within(rail).queryByText("赵明远")).not.toBeInTheDocument();

    // Live search by note keyword
    const searchInput = screen.getByRole("textbox", { name: "搜索说话人" });
    await user.type(searchInput, "系统架构师");
    await waitFor(() => {
      expect(screen.getByRole("heading", { name: "赵明远" })).toBeInTheDocument();
    });
    expect(screen.getByText("系统架构师，负责服务端转写流水线与声纹自闭环。")).toBeInTheDocument();

    // Drill down to #/sessions?speaker=赵明远
    await user.click(screen.getByRole("button", { name: /查看 18 场会话/ }));
    expect(window.location.hash).toBe("#/sessions?speaker=%E8%B5%B5%E6%98%8E%E8%BF%9C");
  });

  it("supports Edit Dialog, Merge Dialog, ConfirmDialog sample deletion, and cluster claim", async () => {
    let speakers = createSpeakersFixture();
    const embeddings = createEmbeddingsFixture();
    let clusters = createClustersFixture();
    const calls: Array<{ method: string; url: string; body?: unknown }> = [];

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? "GET";
        if (method !== "GET") {
          calls.push({
            method,
            url,
            body: init?.body ? JSON.parse(String(init.body)) : undefined,
          });
        }
        if (url === "/api/v1/speakers" && method === "GET") {
          return new Response(JSON.stringify({ speakers }), { status: 200 });
        }
        if (url === "/api/v1/speakers/spk-zmy" && method === "PATCH") {
          const patch = JSON.parse(String(init?.body)) as { display_name: string; notes: string };
          speakers = speakers.map((s) =>
            s.speaker_id === "spk-zmy"
              ? { ...s, display_name: patch.display_name, notes: patch.notes }
              : s,
          );
          return new Response(JSON.stringify(speakers[1]), { status: 200 });
        }
        if (url === "/api/v1/speakers/spk-zmy/merge" && method === "POST") {
          speakers = speakers.filter((s) => s.speaker_id !== "spk-zmy-dup");
          return new Response(
            JSON.stringify({
              target_speaker_id: "spk-zmy",
              source_speaker_id: "spk-zmy-dup",
              display_name: "赵明远",
              rebound_sessions: 3,
              rebound_embeddings: 1,
            }),
            { status: 200 },
          );
        }
        if (url === "/api/v1/voiceprint/embeddings/emb-zmy-2" && method === "DELETE") {
          embeddings["spk-zmy"] = embeddings["spk-zmy"].filter((e) => e.id !== "emb-zmy-2");
          return new Response(JSON.stringify({ embedding_id: "emb-zmy-2", deleted: true }), {
            status: 200,
          });
        }
        if (url === "/api/v1/sessions/sess-001/speakers/spk_5" && method === "PUT") {
          clusters = { ...clusters, clusters: [], multi_session_clusters: 0 };
          return new Response(
            JSON.stringify({
              session_id: "sess-001",
              speaker_label: "spk_5",
              display_name: "周叙言",
              retroactive_drafts_created: 2,
            }),
            { status: 200 },
          );
        }
        if (url === "/api/v1/voiceprint/clusters") {
          return new Response(JSON.stringify(clusters), { status: 200 });
        }
        if (url === "/api/v1/voiceprint/status") {
          return new Response(JSON.stringify({ enabled: true, mode: "onnx" }), { status: 200 });
        }
        if (url === "/api/v1/hotwords") {
          return new Response(JSON.stringify({ hotwords: [] }), { status: 200 });
        }
        const embMatch = url.match(/^\/api\/v1\/speakers\/([^/]+)\/embeddings$/);
        if (embMatch) {
          const id = decodeURIComponent(embMatch[1]);
          return new Response(JSON.stringify({ embeddings: embeddings[id] ?? [] }), { status: 200 });
        }
        return new Response(JSON.stringify({}), { status: 200 });
      }),
    );

    const user = userEvent.setup();
    renderSpeakers(makeShellValue());

    await waitFor(() => {
      expect(screen.getByText("赵明远")).toBeInTheDocument();
    });

    // Select 赵明远
    await user.click(screen.getByRole("button", { name: /赵明远\s*18 场会话/ }));
    await waitFor(() => {
      expect(screen.getAllByText("SeedASR 并发限流排查记录").length).toBeGreaterThan(0);
    });

    // 1. Edit speaker via Dialog
    await user.click(screen.getByRole("button", { name: "编辑" }));
    const notesBox = await screen.findByLabelText(/备注信息/);
    fireEvent.change(notesBox, { target: { value: "负责核心语音流水线与声纹底座" } });
    fireEvent.click(screen.getByText("保存修改"));

    await waitFor(() => {
      expect(
        calls.some(
          (c) => c.method === "PATCH" && c.url === "/api/v1/speakers/spk-zmy",
        ),
      ).toBe(true);
    });

    // 2. Delete voiceprint sample with ConfirmDialog confirmation
    const deleteButtons = screen.getAllByRole("button", { name: "删除" });
    await user.click(deleteButtons[1]);
    expect(await screen.findByText("确认删除该声纹样本？")).toBeInTheDocument();
    fireEvent.click(screen.getByText("确认删除"));

    await waitFor(() => {
      expect(
        calls.some(
          (c) => c.method === "DELETE" && c.url === "/api/v1/voiceprint/embeddings/emb-zmy-2",
        ),
      ).toBe(true);
    });

    // 3. Merge duplicate speaker via Dialog
    await user.click(screen.getByRole("button", { name: "合并重复" }));
    expect(await screen.findByText("合并重复人物")).toBeInTheDocument();
    expect(screen.getByText(/合并预览/)).toBeInTheDocument();
    fireEvent.click(screen.getByText("确认合并"));

    await waitFor(() => {
      expect(
        calls.some(
          (c) =>
            c.method === "POST" &&
            c.url === "/api/v1/speakers/spk-zmy/merge" &&
            (c.body as { source_speaker_id?: string })?.source_speaker_id === "spk-zmy-dup",
        ),
      ).toBe(true);
    });

    // 4. Switch to unmatched clusters tab and adopt semantic recommendation
    await user.click(screen.getByRole("tab", { name: /未归属簇/ }));
    await waitFor(() => {
      expect(screen.getByText("未归属声纹簇认领工作台")).toBeInTheDocument();
    });
    await user.click(screen.getByRole("button", { name: "一键沿用「周叙言」" }));

    await waitFor(() => {
      expect(
        calls.some(
          (c) =>
            c.method === "PUT" &&
            c.url === "/api/v1/sessions/sess-001/speakers/spk_5",
        ),
      ).toBe(true);
    });
  });

  it("allows merging duplicates into self speaker and invalidates cached speaker embeddings on cluster bind", async () => {
    const speakers = createSpeakersFixture();
    const embeddings = createEmbeddingsFixture();
    let clusters = createClustersFixture();
    let zmyEmbFetches = 0;

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? "GET";
        if (url === "/api/v1/speakers") {
          return new Response(JSON.stringify({ speakers }), { status: 200 });
        }
        if (url === "/api/v1/voiceprint/clusters") {
          return new Response(JSON.stringify(clusters), { status: 200 });
        }
        if (url === "/api/v1/voiceprint/status") {
          return new Response(JSON.stringify({ enabled: true, mode: "onnx" }), { status: 200 });
        }
        if (url === "/api/v1/hotwords") {
          return new Response(JSON.stringify({ hotwords: [] }), { status: 200 });
        }
        if (url === "/api/v1/sessions/sess-001/speakers/spk_5" && method === "PUT") {
          embeddings["spk-zmy"] = [
            ...embeddings["spk-zmy"],
            {
              id: "emb-zmy-new",
              speaker_id: "spk-zmy",
              session_id: "sess-009",
              session_title: "新归属的声纹样本会话",
              speaker_label: "spk_5",
              source_type: "desktop_macos",
              model_id: "wespeaker-cnceleb-resnet34-lm-v1",
              speech_ms: 16400,
              quality_score: 0.93,
              verified: true,
              sample_start_ms: 724000,
              sample_end_ms: 730000,
              created_at: "2027-01-02T07:00:00Z",
            },
          ];
          clusters = { ...clusters, clusters: [], multi_session_clusters: 0 };
          return new Response(
            JSON.stringify({
              session_id: "sess-001",
              speaker_label: "spk_5",
              speaker_id: "spk-zmy",
              display_name: "赵明远",
            }),
            { status: 200 },
          );
        }
        const embMatch = url.match(/^\/api\/v1\/speakers\/([^/]+)\/embeddings$/);
        if (embMatch) {
          const id = decodeURIComponent(embMatch[1]);
          if (id === "spk-zmy") zmyEmbFetches += 1;
          return new Response(JSON.stringify({ embeddings: embeddings[id] ?? [] }), { status: 200 });
        }
        return new Response(JSON.stringify({}), { status: 200 });
      }),
    );

    const user = userEvent.setup();
    renderSpeakers(makeShellValue());

    // 1. Self speaker ("我（杜然）") is selected initially and MUST have "合并重复" button!
    await waitFor(() => {
      expect(screen.getByRole("heading", { name: "我（杜然）" })).toBeInTheDocument();
    });
    expect(screen.getByRole("button", { name: "合并重复" })).toBeInTheDocument();

    // 2. View 赵明远 first (caches embeddings), then switch to clusters & bind cluster to 赵明远
    await user.click(screen.getByRole("button", { name: /赵明远\s*18 场会话/ }));
    await waitFor(() => {
      expect(zmyEmbFetches).toBe(1);
    });

    await user.click(screen.getByRole("tab", { name: /未归属簇/ }));
    const selectExisting = await screen.findByLabelText("绑定已有说话人");
    fireEvent.change(selectExisting, { target: { value: "spk-zmy" } });
    await user.click(screen.getByRole("button", { name: /确认归属/ }));

    // 3. Switch back to 已建档人物 -> 赵明远's embeddings cache was invalidated and reloaded!
    await user.click(screen.getByRole("tab", { name: /已建档人物/ }));
    await waitFor(() => {
      expect(zmyEmbFetches).toBeGreaterThanOrEqual(2);
      expect(screen.getAllByText("新归属的声纹样本会话").length).toBeGreaterThan(0);
    });
  });

  it("exposes all unmatched clusters and manual rename/bind controls alongside semantic suggestions on mobile", async () => {
    const origMatchMedia = window.matchMedia;
    window.matchMedia = vi.fn().mockImplementation((query: string) => ({
      matches: false,
      media: query,
      onchange: null,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      addListener: vi.fn(),
      removeListener: vi.fn(),
      dispatchEvent: vi.fn(),
    }));

    const speakers = createSpeakersFixture();
    const baseClusters = createClustersFixture();
    const twoClusters: VoiceprintClustersResponse = {
      ...baseClusters,
      multi_session_clusters: 2,
      clusters: [
        baseClusters.clusters[0],
        {
          cluster_id: "cluster-02",
          session_count: 2,
          total_speech_ms: 21000,
          source_types: { offline_bean: 2 },
          representative: {
            embedding_id: "emb-cl-2b",
            session_id: "sess-010",
            session_title: "第二个未归属声音会话",
            speaker_label: "spk_4",
            source_type: "offline_bean",
            speech_ms: 12000,
            quality_score: 0.88,
            sample_start_ms: 10000,
            sample_end_ms: 16000,
            similarity: 1.0,
          },
          members: [
            {
              embedding_id: "emb-cl-2b",
              session_id: "sess-010",
              session_title: "第二个未归属声音会话",
              speaker_label: "spk_4",
              source_type: "offline_bean",
              speech_ms: 12000,
              quality_score: 0.88,
              sample_start_ms: 10000,
              sample_end_ms: 16000,
              similarity: 1.0,
            },
          ],
        },
      ],
    };

    const putCalls: Array<{ url: string; body: unknown }> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (init?.method === "PUT") {
          putCalls.push({ url, body: JSON.parse(String(init.body)) });
          return new Response(JSON.stringify({ session_id: "sess-001", speaker_label: "spk_5" }), {
            status: 200,
          });
        }
        if (url === "/api/v1/speakers") {
          return new Response(JSON.stringify({ speakers }), { status: 200 });
        }
        if (url === "/api/v1/voiceprint/clusters") {
          return new Response(JSON.stringify(twoClusters), { status: 200 });
        }
        if (url === "/api/v1/voiceprint/status") {
          return new Response(JSON.stringify({ enabled: true, mode: "onnx" }), { status: 200 });
        }
        if (url === "/api/v1/hotwords") {
          return new Response(JSON.stringify({ hotwords: [] }), { status: 200 });
        }
        return new Response(JSON.stringify({}), { status: 200 });
      }),
    );

    const user = userEvent.setup();
    try {
      renderSpeakers(makeShellValue());
      await waitFor(() => {
        expect(screen.getByRole("tab", { name: "未归属簇 (2)" })).toBeInTheDocument();
      });
      await user.click(screen.getByRole("tab", { name: "未归属簇 (2)" }));

      // Both clusters are rendered on mobile
      expect(screen.getByText("常出现未命名声音 #1")).toBeInTheDocument();
      expect(screen.getByText("常出现未命名声音 #2")).toBeInTheDocument();

      // Cluster #1 has semantic suggestion ("周叙言") AND manual correction input simultaneously
      expect(screen.getByText(/语义推荐：周叙言/)).toBeInTheDocument();
      const manualInput = screen.getByLabelText("未归属声音 #1 姓名");
      await user.type(manualInput, "手改姓名");
      await user.click(screen.getAllByRole("button", { name: "归属" })[0]);

      await waitFor(() => {
        expect(
          putCalls.some(
            (c) =>
              c.url === "/api/v1/sessions/sess-001/speakers/spk_5" &&
              (c.body as { display_name?: string }).display_name === "手改姓名",
          ),
        ).toBe(true);
      });
    } finally {
      window.matchMedia = origMatchMedia;
    }
  });
});
