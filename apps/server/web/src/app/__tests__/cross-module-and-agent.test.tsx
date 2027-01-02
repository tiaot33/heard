import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { registerTools } from "@ui-sdk/react/agent";
import { App } from "@/app/App";
import { initHeardAgentBridge, uiSdkAgent } from "@/lib/agent";
import { clearStoredToken, onUnauthorized, saveStoredToken } from "@/lib/api";
import { notify } from "@/lib/toast";
import { resetUploadStore } from "@/features/upload/upload-store";

interface RecordedFetch {
  method: string;
  url: string;
}

const VALID_TOKEN = "heard-e2e-bridge-token";

function installFullAppMock() {
  const requests: RecordedFetch[] = [];

  const sessions = [
    {
      session_id: "sess-alpha",
      title: "架构与跨模块评审",
      kind: "meeting",
      self_participated: true,
      started_at: "2027-01-02T09:00:00+08:00",
      ended_at: "2027-01-02T09:45:00+08:00",
      duration_ms: 2_700_000,
      source_type: "desktop_macos",
      source_app: "feishu",
      status: "done",
      tags: ["架构评审"],
      summary_preview: "对齐全部 6 条跨模块链路。",
    },
    {
      session_id: "sess-unknown-app",
      title: "录音豆随记",
      kind: "voice_note",
      self_participated: true,
      started_at: "2027-01-01T15:00:00+08:00",
      ended_at: "2027-01-01T15:10:00+08:00",
      duration_ms: 600_000,
      source_type: "offline_bean",
      source_app: "",
      status: "done",
      tags: ["灵感"],
      summary_preview: "未标注来源应用的录音豆内容。",
    },
  ];

  const drafts = [
    {
      draft_id: "draft-other",
      session_id: "sess-unknown-app",
      session_title: "录音豆随记",
      edit_type: "update_title",
      status: "pending_review",
      source: "llm",
      reason: "建议优化标题",
      payload_json: JSON.stringify({ title: "产品灵感随记" }),
      base_snapshot_json: JSON.stringify({ title: "录音豆随记" }),
      created_at: "2027-01-01T15:15:00+08:00",
    },
    {
      draft_id: "draft-alpha-1",
      session_id: "sess-alpha",
      session_title: "架构与跨模块评审",
      edit_type: "rename_speaker",
      status: "pending_review",
      source: "voiceprint",
      reason: "声纹匹配到林致远",
      payload_json: JSON.stringify({ speaker_label: "spk_1", display_name: "林致远" }),
      base_snapshot_json: JSON.stringify({ speaker_label: "spk_1", display_name: "" }),
      created_at: "2027-01-02T09:50:00+08:00",
    },
  ];

  const speakers = [
    {
      speaker_id: "spk-lin",
      display_name: "林致远",
      is_self: false,
      notes: "平台架构师",
      session_count: 3,
      verified_embedding_count: 4,
      embeddings_by_source_type: { desktop_macos: 4 },
    },
  ];

  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method ?? "GET").toUpperCase();
      requests.push({ method, url });

      if (url === "/api/v1/web/audio-session" && method === "DELETE") {
        return new Response(JSON.stringify({ ok: true }), { status: 200 });
      }
      const auth = new Headers(init?.headers).get("Authorization");
      if (auth !== `Bearer ${VALID_TOKEN}`) {
        return new Response(JSON.stringify({ error: "unauthorized" }), { status: 401 });
      }

      if (url === "/api/v1/capabilities") {
        return new Response(
          JSON.stringify({
            version: "0.2.0",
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
          }),
          { status: 200 },
        );
      }
      if (url === "/api/v1/web/audio-session" && method === "POST") {
        return new Response(
          JSON.stringify({ ok: true, session_id: "as-1", expires_in_seconds: 3600 }),
          { status: 200 },
        );
      }
      if (url.startsWith("/api/v1/drafts/count")) {
        return new Response(
          JSON.stringify({ count: drafts.length, status: "pending_review" }),
          { status: 200 },
        );
      }
      if (url.startsWith("/api/v1/drafts")) {
        const qs = new URLSearchParams(url.split("?")[1] || "");
        const status = qs.get("status");
        const sessionId = qs.get("session_id");
        const matched = drafts.filter(
          (d) =>
            (!status || d.status === status) && (!sessionId || d.session_id === sessionId),
        );
        return new Response(
          JSON.stringify({ drafts: matched, total: matched.length }),
          { status: 200 },
        );
      }
      if (url.startsWith("/api/v1/stats")) {
        return new Response(
          JSON.stringify({
            period: "7d",
            from: "2026-12-26T00:00:00+08:00",
            to: "2027-01-02T20:00:00+08:00",
            total_duration_ms: 3_300_000,
            session_count: 2,
            self_talk_duration_ms: 1_500_000,
            self_talk_ratio: 0.45,
            remote_talk_duration_ms: 1_800_000,
            total_turns: 42,
            by_source_type: {
              desktop_macos: { session_count: 1, duration_ms: 2_700_000, ratio: 0.82 },
              offline_bean: { session_count: 1, duration_ms: 600_000, ratio: 0.18 },
            },
            by_source_app: {
              feishu: { session_count: 1, duration_ms: 2_700_000, ratio: 0.82 },
              unknown: { session_count: 1, duration_ms: 600_000, ratio: 0.18 },
            },
            by_kind: {
              meeting: { session_count: 1, duration_ms: 2_700_000, ratio: 0.82 },
              voice_note: { session_count: 1, duration_ms: 600_000, ratio: 0.18 },
            },
            top_tags: [{ tag: "架构评审", count: 1 }],
          }),
          { status: 200 },
        );
      }
      if (url.startsWith("/api/v1/digests")) {
        return new Response(
          JSON.stringify({
            period_type: "daily",
            period_key: "2027-01-02",
            date: "2027-01-02",
            from: "2027-01-02T00:00:00+08:00",
            to: "2027-01-03T00:00:00+08:00",
            timezone: "Asia/Shanghai",
            cached: true,
            from_cache: true,
            stale: false,
            eligible_session_count: 1,
            session_count: 1,
            digest: {
              overview: "今日完成了跨模块收口评审。",
              main_conclusions: [
                {
                  headline: "跨模块收口",
                  text: "确认所有 6 条路径完整打通。",
                  session_ids: ["sess-alpha"],
                },
              ],
              follow_ups: [],
              voice_notes: [],
              top_speakers: [
                {
                  speaker_label: "spk_1",
                  speaker_id: "spk-lin",
                  display_name: "林致远",
                  is_self: false,
                  session_count: 1,
                  talk_duration_ms: 900_000,
                  ratio: 0.5,
                  session_ids: ["sess-alpha"],
                },
              ],
              sessions: [
                {
                  session_id: "sess-alpha",
                  title: "架构与跨模块评审",
                  kind: "meeting",
                  started_at: "2027-01-02T09:00:00+08:00",
                  duration_ms: 2_700_000,
                },
              ],
            },
          }),
          { status: 200 },
        );
      }
      if (url.startsWith("/api/v1/sessions/") && url.includes("/transcript")) {
        const sid = url.split("/api/v1/sessions/")[1]?.split("/")[0] || "sess-alpha";
        return new Response(
          JSON.stringify({
            session_id: sid,
            started_at: "2027-01-02T09:00:00+08:00",
            entries: [
              {
                seq: 0,
                speaker_label: "spk_1",
                speaker: "林致远",
                start_ms: 0,
                end_ms: 5000,
                text: "跨模块跳转全部闭环了。",
              },
            ],
            page: 1,
            total_pages: 1,
            has_more: false,
          }),
          { status: 200 },
        );
      }
      if (url.startsWith("/api/v1/sessions/")) {
        const sid = decodeURIComponent(url.split("/api/v1/sessions/")[1]?.split("?")[0] || "");
        const base = sessions.find((s) => s.session_id === sid) ?? sessions[0];
        return new Response(
          JSON.stringify({
            ...base,
            summary: base.summary_preview,
            key_conclusions: ["完成跨模块跳转验证"],
            speakers: [
              {
                speaker_label: "spk_1",
                speaker_id: "spk-lin",
                display_name: "林致远",
                talk_duration_ms: 900_000,
                turn_count: 8,
                talk_ratio: 0.5,
              },
            ],
            transcript_total_pages: 1,
            pending_drafts:
              base.session_id === "sess-alpha"
                ? [{ draft_id: "draft-alpha-1", edit_type: "rename_speaker", status: "pending_review" }]
                : [],
            pending_drafts_count: base.session_id === "sess-alpha" ? 1 : 0,
            audio_assets: [],
          }),
          { status: 200 },
        );
      }
      if (url.startsWith("/api/v1/sessions")) {
        const qs = new URLSearchParams(url.split("?")[1] || "");
        const app = qs.get("source_app");
        const speaker = qs.get("speaker");
        let list = [...sessions];
        if (app === "unknown") {
          list = list.filter((s) => !s.source_app || s.source_app === "unknown");
        } else if (app) {
          list = list.filter((s) => s.source_app === app);
        }
        if (speaker === "林致远" || speaker === "spk-lin") {
          list = list.filter((s) => s.session_id === "sess-alpha");
        }
        return new Response(
          JSON.stringify({
            sessions: list,
            has_more: false,
            hidden_noise_count: 0,
            hidden_duplicate_count: 0,
            hidden_not_participated_count: 0,
          }),
          { status: 200 },
        );
      }
      if (url === "/api/v1/speakers") {
        return new Response(JSON.stringify({ speakers }), { status: 200 });
      }
      if (url.startsWith("/api/v1/speakers/") && url.endsWith("/embeddings")) {
        return new Response(JSON.stringify({ embeddings: [] }), { status: 200 });
      }
      if (url === "/api/v1/voiceprint/clusters") {
        return new Response(
          JSON.stringify({ enabled: true, threshold: 0.72, total_unmatched: 0, clusters: [] }),
          { status: 200 },
        );
      }
      if (url === "/api/v1/voiceprint/status") {
        return new Response(
          JSON.stringify({ enabled: true, model_id: "wespeaker-cnceleb-resnet34-lm-v1" }),
          { status: 200 },
        );
      }
      if (url === "/api/v1/hotwords") {
        return new Response(JSON.stringify({ hotwords: [] }), { status: 200 });
      }
      if (url === "/api/v1/settings/pipeline" && (method === "GET" || method === "PUT")) {
        return new Response(
          JSON.stringify({
            asr_mode: "seed_asr",
            asr_mode_source: "db",
            seed_asr: {
              api_key_configured: true,
              api_key_masked: "••••9999",
              api_key_source: "db",
              resource_id: "volc.bigasr.auc",
              resource_id_source: "default",
              base_url: "https://openspeech.bytedance.com/api/v3/auc/bigmodel",
              base_url_source: "default",
            },
            local_infer: {
              url: "http://127.0.0.1:8090",
              url_source: "default",
              api_key_configured: false,
              api_key_masked: "",
              api_key_source: "default",
            },
            llm: {
              provider: "openai_compat",
              provider_source: "default",
              base_url: "https://api.openai.com/v1",
              base_url_source: "db",
              api_key_configured: true,
              api_key_masked: "••••1234",
              api_key_source: "db",
              model: "gpt-4o-mini",
              model_source: "db",
              reasoning_effort: "",
              reasoning_effort_source: "default",
            },
            correction: {
              enabled: true,
              enabled_source: "db",
              audio_grounded: false,
              audio_grounded_source: "default",
              audio_mode: "auto",
              audio_mode_source: "default",
              provider: "",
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
          }),
          { status: 200 },
        );
      }
      if (url.startsWith("/api/v1/ops/usage")) {
        return new Response(
          JSON.stringify({
            range: "7d",
            currency: "CNY",
            usd_to_cny: 7.2,
            cloud_kpi: {
              range_cost_usd: 0.42,
              today_cost_usd: 0.12,
              month_cost_usd: 1.5,
              total_tokens: 12000,
              input_tokens: 9000,
              audio_input_tokens: 0,
              cached_tokens: 0,
              output_tokens: 3000,
              calls: 2,
              error_calls: 0,
              success_rate: 1,
              avg_latency_ms: 820,
            },
            local_kpi: { calls: 0, audio_duration_ms: 0, avg_latency_ms: 0 },
            budget: {
              daily_cost_limit_usd: 5,
              daily_cloud_asr_minutes: 60,
              today_paid_cost_usd: 0.12,
              today_cloud_asr_ms: 0,
              today_cloud_asr_minutes: 0,
              cost_ratio: 0.024,
              asr_ratio: 0,
              tripped: false,
              override_active: false,
            },
            daily: [],
            by_model: [],
            by_stage: [],
            recent_cloud_calls: [
              {
                id: 101,
                created_at: "2027-01-02T09:46:00+08:00",
                session_id: "sess-alpha",
                stage: "summarize",
                provider: "openai_compat",
                model: "gpt-4o-mini",
                input_tokens: 4500,
                audio_input_tokens: 0,
                output_tokens: 1200,
                reasoning_tokens: 0,
                audio_duration_ms: 0,
                latency_ms: 780,
                estimated_cost_usd: 0.05,
                status: "ok",
              },
            ],
            recent_failures: [],
            slowest_calls: [],
            cloud_slowest_calls: [],
            unpriced_models: [],
            pricing_rules: [],
          }),
          { status: 200 },
        );
      }
      if (url === "/api/v1/ops/status") {
        return new Response(
          JSON.stringify({
            jobs: { queued: 0, processing: 0, failed: 0, done: 2 },
            sessions: { total: 2, done: 2 },
          }),
          { status: 200 },
        );
      }
      if (url.startsWith("/api/v1/jobs")) {
        return new Response(
          JSON.stringify({
            jobs: [
              {
                job_id: "job-1",
                session_id: "sess-alpha",
                session_title: "架构与跨模块评审",
                job_type: "transcribe",
                status: "done",
                stage: "done",
                attempts: 1,
                max_attempts: 3,
                updated_at: "2027-01-02T09:46:00+08:00",
              },
            ],
          }),
          { status: 200 },
        );
      }
      if (url === "/api/v1/ops/inbox-failed") {
        return new Response(JSON.stringify({ files: [] }), { status: 200 });
      }
      if (url === "/api/v1/raw-recordings") {
        return new Response(JSON.stringify({ raw_recordings: [] }), { status: 200 });
      }
      if (url === "/api/v1/ingest/upload" && method === "POST") {
        return new Response(
          JSON.stringify({
            job_id: "job-upload-1",
            session_id: "sess-alpha",
            asset_id: "asset-new",
            status: "queued",
          }),
          { status: 201 },
        );
      }

      return new Response(JSON.stringify({}), { status: 200 });
    }),
  );

  return { requests };
}

describe("Cross-module drilldowns, placeholder cleanup & UI SDK Agent Bridge / WebMCP", () => {
  beforeEach(() => {
    localStorage.clear();
    sessionStorage.clear();
    clearStoredToken();
    onUnauthorized(null);
    resetUploadStore();
    saveStoredToken(VALID_TOKEN, true);
    window.location.hash = "#/sessions";
    initHeardAgentBridge();
    notify.dismiss();
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "play").mockImplementation(() => Promise.resolve());
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockImplementation(() => null);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    notify.dismiss();
    resetUploadStore();
  });

  it("closes all 6 cross-module paths and removes Phase 0 filter toast placeholder", async () => {
    const { requests } = installFullAppMock();
    const user = userEvent.setup();
    window.location.hash = "#/stats?granularity=7d";
    render(<App />);

    // Path 1: Stats unknown source_app drilldown -> #/sessions with from/to/granularity/source_app=unknown
    const unknownAppBtn = await screen.findByRole("button", { name: /未标注应用/ });
    await user.click(unknownAppBtn);

    await waitFor(() => {
      expect(window.location.hash).toContain("source_app=unknown");
      expect(window.location.hash).toContain("granularity=7d");
      expect(window.location.hash).toContain("from=");
      expect(window.location.hash).toContain("to=");
    });

    // Verify SessionsPage sent real from/to/source_app=unknown to GET /api/v1/sessions
    await waitFor(() => {
      const hit = requests.find(
        (r) =>
          r.url.startsWith("/api/v1/sessions?") &&
          r.url.includes("source_app=unknown") &&
          r.url.includes("from=") &&
          r.url.includes("to="),
      );
      expect(hit).toBeDefined();
    });
    const chips = await screen.findByTestId("rail-active-chips");
    expect(chips).toHaveTextContent("未标注应用");
    expect(chips).toHaveTextContent("近 7 天");

    // Path 7: Clicking sidebar filter icon opens real FilterPanel with ZERO Phase 0 placeholder toast
    const filterButtons = screen.getAllByRole("button", { name: "筛选条件" });
    await user.click(filterButtons[0]);
    expect(await screen.findByTestId("desktop-filter-popover")).toBeInTheDocument();
    expect(screen.queryByText(/Phase 1/)).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "关闭筛选" }));

    // Path 2a: Digests citation chip -> direct jump to session detail with active highlight
    await act(async () => {
      await window.__HEARD_AGENT__?.navigate({ route: "digests", query: { period: "daily", date: "2027-01-02" } });
    });
    const citationChip = await screen.findByRole("button", { name: /架构与跨模块评审/ });
    await user.click(citationChip);
    await waitFor(() => {
      expect(window.location.hash).toBe("#/sessions/sess-alpha");
    });
    expect(await screen.findByTestId("session-detail-header")).toHaveTextContent(
      "架构与跨模块评审",
    );

    // Path 2b: Digests participant -> speaker list filter without q
    await act(async () => {
      await window.__HEARD_AGENT__?.navigate({ route: "digests", query: { period: "daily", date: "2027-01-02" } });
    });
    const speakerRow = await screen.findByRole("button", { name: /林致远/ });
    await user.click(speakerRow);
    await waitFor(() => {
      expect(window.location.hash).toBe("#/sessions?speaker=spk-lin");
    });
    await waitFor(() => {
      const hit = requests.find(
        (r) => r.url.startsWith("/api/v1/sessions?") && r.url.includes("speaker=spk-lin"),
      );
      expect(hit).toBeDefined();
    });
    expect(await screen.findByTestId("rail-active-chips")).toHaveTextContent("说话人: 林致远");

    // Path 3: Speakers "查看 3 场会话" -> #/sessions?speaker=林致远
    await act(async () => {
      await window.__HEARD_AGENT__?.navigate({ route: "speakers" });
    });
    const viewSessionsBtn = await screen.findByRole("button", { name: /查看 3 场会话/ });
    await user.click(viewSessionsBtn);
    await waitFor(() => {
      expect(window.location.hash).toBe("#/sessions?speaker=%E6%9E%97%E8%87%B4%E8%BF%9C");
    });

    // Path 4: Session detail "待审草稿" badge -> #/drafts?session_id=sess-alpha focusing draft-alpha-1
    const pendingChip = await screen.findByTestId("pending-drafts-chip");
    await user.click(pendingChip);
    await waitFor(() => {
      expect(window.location.hash).toBe("#/drafts?session_id=sess-alpha");
    });
    await waitFor(() => {
      expect(screen.getByTestId("drafts-session-focus-banner")).toHaveTextContent(
        "已定位关联会话草稿（1 条）",
      );
    });
    expect(screen.getByText("声纹匹配到林致远")).toBeInTheDocument();

    // Path 5a: Usage ledger linked session -> #/sessions/sess-alpha
    await act(async () => {
      await window.__HEARD_AGENT__?.navigate({ route: "usage" });
    });
    const usageSessionBtn = await screen.findByRole("button", { name: "sess-alpha" });
    await user.click(usageSessionBtn);
    await waitFor(() => {
      expect(window.location.hash).toBe("#/sessions/sess-alpha");
    });

    // Path 5b: Ops queue linked session -> #/sessions/sess-alpha
    await act(async () => {
      await window.__HEARD_AGENT__?.navigate({ route: "ops", opsSubtab: "queue" });
    });
    const queueSessionBtn = await screen.findByRole("button", { name: "架构与跨模块评审" });
    await user.click(queueSessionBtn);
    await waitFor(() => {
      expect(window.location.hash).toBe("#/sessions/sess-alpha");
    });

    // Path 6: Global Upload drawer from arbitrary route (#/usage) -> upload -> direct jump to session
    await act(async () => {
      await window.__HEARD_AGENT__?.navigate({ route: "usage" });
    });
    const uploadTriggers = screen.getAllByRole("button", { name: "上传" });
    await user.click(uploadTriggers[0]);
    expect(await screen.findByText("上传音频到收件箱")).toBeInTheDocument();

    const fileInput = screen.getByLabelText("选择要批量上传的音频文件") as HTMLInputElement;
    const sampleFile = new File([new Uint8Array([0x4f, 0x67, 0x67, 0x53])], "demo.ogg", {
      type: "audio/ogg",
    });
    await user.upload(fileInput, sampleFile);
    await user.click(await screen.findByRole("button", { name: /开始上传/ }));

    const jumpBtn = await screen.findByRole("button", { name: "直达会话" });
    await user.click(jumpBtn);
    await waitFor(() => {
      expect(window.location.hash).toBe("#/sessions/sess-alpha");
    });
  });

  it("exposes structured UI SDK Agent Bridge & WebMCP tools across routes without leaking secrets", async () => {
    installFullAppMock();
    window.location.hash = "#/drafts";
    render(<App />);

    expect(await screen.findByTestId("drafts-workbench")).toBeInTheDocument();

    // Verify structured bridge state snapshot (waits for async pendingDraftsCount)
    const bridge = window.__HEARD_AGENT__;
    expect(bridge).toBeDefined();
    await waitFor(() => {
      expect(bridge?.getState()).toMatchObject({
        authenticated: true,
        route: "drafts",
        hash: "#/drafts",
        pendingDraftsCount: 2,
      });
    });

    // Verify UI SDK agent.snapshot() and agent.act() work cleanly on mounted @ui-sdk/react Checkbox
    const snap = uiSdkAgent.snapshot();
    expect(Array.isArray(snap)).toBe(true);
    expect(snap.length).toBeGreaterThan(0);

    const checkboxComp = snap.find((c) => c.component === "checkbox");
    expect(checkboxComp).toBeDefined();
    if (checkboxComp) {
      const actRes = await act(async () =>
        uiSdkAgent.act({
          steps: [{ ref: checkboxComp.ref, action: "toggle" }],
        }),
      );
      expect(actRes.ok).toBe(true);
    }

    // Verify Agent Bridge state reflects session filter query params cleanly
    await act(async () => {
      const ok = await bridge!.navigate({
        route: "sessions",
        query: { speaker: "林致远", source_app: "unknown" },
      });
      expect(ok).toBe(true);
    });
    await waitFor(() => {
      expect(bridge?.getState()).toMatchObject({
        authenticated: true,
        route: "sessions",
        query: { speaker: "林致远", source_app: "unknown" },
      });
    });

    // Navigate via Agent Bridge to Settings, verify secret inputs have data-agent-secret,
    // edit model & save via UI SDK Button action without leaking any secret in snapshot
    await act(async () => {
      const ok = await bridge!.navigate({ route: "settings" });
      expect(ok).toBe(true);
    });
    expect(await screen.findByTestId("settings-page")).toBeInTheDocument();
    expect(bridge?.getState().route).toBe("settings");

    const seedKeyInput = screen.getByTestId("input-seed-api-key");
    const llmKeyInput = screen.getByTestId("input-llm-api-key");
    expect(seedKeyInput).toHaveAttribute("data-agent-secret");
    expect(llmKeyInput).toHaveAttribute("data-agent-secret");

    const user = userEvent.setup();
    const llmModelInput = screen.getByLabelText(/模型名称/);
    await user.clear(llmModelInput);
    await user.type(llmModelInput, "gpt-4.1-mini");
    const saveSnap = uiSdkAgent.snapshot();
    const saveBtn = saveSnap.find(
      (c) => c.component === "button" && c.label?.includes("保存并立即生效"),
    );
    expect(saveBtn).toBeDefined();
    if (saveBtn) {
      const saveRes = await act(async () =>
        uiSdkAgent.act({ steps: [{ ref: saveBtn.ref, action: "press" }] }),
      );
      expect(saveRes.ok).toBe(true);
    }

    // Verify WebMCP registerTools registers snapshot, query, act on document.modelContext
    const registered = new Map<string, { execute: (args: Record<string, unknown>) => Promise<unknown> }>();
    const fakeModelContext = {
      registerTool: vi.fn(async (tool: { name: string; execute: (args: Record<string, unknown>) => Promise<unknown> }) => {
        registered.set(tool.name, tool);
      }),
      unregisterTool: vi.fn(async (name: string) => {
        registered.delete(name);
      }),
    };
    Object.defineProperty(document, "modelContext", {
      value: fakeModelContext,
      configurable: true,
      writable: true,
    });

    const unregister = registerTools(uiSdkAgent, {
      allow: (step) => !step.confirm,
    });
    try {
      expect(fakeModelContext.registerTool).toHaveBeenCalled();
      const toolNames = Array.from(registered.keys());
      expect(toolNames.some((n) => n.includes("snapshot"))).toBe(true);
      expect(toolNames.some((n) => n.includes("query"))).toBe(true);
      expect(toolNames.some((n) => n.includes("act"))).toBe(true);

      const snapshotTool = Array.from(registered.entries()).find(([n]) => n.includes("snapshot"))?.[1];
      expect(snapshotTool).toBeDefined();
      const snapResult = await snapshotTool!.execute({});
      expect(JSON.stringify(snapResult)).not.toContain(VALID_TOKEN);
    } finally {
      unregister();
      delete (document as unknown as Record<string, unknown>).modelContext;
    }
  });
});
