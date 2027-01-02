import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Toaster } from "@/components/ui";
import { clearStoredToken, saveStoredToken } from "@/lib/api";
import { RouterProvider } from "@/lib/router";
import type { OpsSubtab } from "@/lib/types";
import { formatJobType } from "../ops-format";
import { OpsPage } from "../OpsPage";

interface FetchRecord {
  url: string;
  method: string;
  body: string | null;
}

function createOpsMockFetch() {
  const calls: FetchRecord[] = [];
  let failedItems = [
    {
      path: "broken_meeting.opus",
      name: "broken_meeting.opus",
      subdir: "",
      byte_size: 14_800_000,
      modified_at: "2026-12-20T14:12:00Z",
      has_sidecar: true,
      error_message: "Ogg Opus tail frame corrupted\nffmpeg exit status 1",
    },
  ];

  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    const method = (init?.method ?? "GET").toUpperCase();
    const body = typeof init?.body === "string" ? init.body : null;
    calls.push({ url, method, body });

    if (url.startsWith("/api/v1/ops/status")) {
      return new Response(
        JSON.stringify({
          asr_configured: true,
          asr_backend: "local_infer",
          voiceprint_enabled: true,
          local_infer: {
            configured: true,
            discovered: true,
            active: true,
            online: true,
            url: "http://127.0.0.1:8090",
            device: "Mac Studio (M2 Max)",
            asr_backend: "VibeVoice-ASR-8bit",
            aligner_backend: "Qwen3-ForcedAligner",
            models_loaded: true,
            active_jobs: 1,
            queued_jobs: 2,
            max_queue_size: 8,
            queue_depth: 3,
            paused: false,
            runtime: {
              threads: 4,
              preload: true,
              idle_unload_sec: 300,
              max_upload_bytes: 524288000,
              upload_timeout_sec: 600,
              auto_download: true,
            },
          },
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
              session_id: "sess-1",
              session_title: "Q2 产品路线图与本地算力评审",
              asset_id: "asset-1",
              job_type: "transcribe",
              status: "processing",
              stage: "asr",
              attempts: 1,
              max_attempts: 3,
              created_at: "2026-12-20T14:00:00Z",
              updated_at: "2026-12-20T14:15:00Z",
            },
            {
              job_id: "job-2",
              session_id: "sess-2",
              session_title: "客户访谈：法务团队离线归档需求",
              asset_id: "asset-2",
              job_type: "rerun_correct",
              status: "failed",
              stage: "failed",
              failed_stage: "correct",
              attempts: 3,
              max_attempts: 3,
              last_error: "上游 LLM 响应超时",
              created_at: "2026-12-20T13:00:00Z",
              updated_at: "2026-12-20T13:40:00Z",
            },
          ],
        }),
        { status: 200 },
      );
    }
    if (url === "/api/v1/inbox/failed" && method === "GET") {
      return new Response(JSON.stringify({ items: failedItems }), { status: 200 });
    }
    if (url === "/api/v1/inbox/failed/broken_meeting.opus/retry" && method === "POST") {
      failedItems = [];
      return new Response(
        JSON.stringify({ retried: true, filename: "broken_meeting.opus", dest_path: "broken_meeting.opus" }),
        { status: 200 },
      );
    }
    if (url === "/api/v1/inbox/failed/broken_meeting.opus" && method === "DELETE") {
      failedItems = [];
      return new Response(
        JSON.stringify({ deleted: true, filename: "broken_meeting.opus" }),
        { status: 200 },
      );
    }
    if (url.startsWith("/api/v1/raw-recordings")) {
      return new Response(
        JSON.stringify({
          raw_recordings: [
            {
              raw_recording_id: "raw-1",
              original_filename: "plaud_morning.mp3",
              source_type: "offline_bean",
              device_name: "plaud",
              codec: "mp3",
              duration_ms: 3600_000,
              byte_size: 40_000_000,
              started_at: "2026-12-20T09:00:00Z",
              ended_at: "2026-12-20T10:00:00Z",
              status: "done",
              effective_status: "done",
              episode_count: 3,
              archive_exists: true,
              created_at: "2026-12-20T10:05:00Z",
              updated_at: "2026-12-20T10:15:00Z",
            },
          ],
        }),
        { status: 200 },
      );
    }
    if (url === "/api/v1/ops/storage") {
      return new Response(
        JSON.stringify({
          total_files: 12,
          total_bytes: 500_000_000,
          pruned_sessions: 4,
          categories: {
            normal: { sessions: 10, files: 10, bytes: 420_000_000 },
            media_or_noise: { sessions: 2, files: 2, bytes: 80_000_000 },
            folded_duplicate: { sessions: 0, files: 0, bytes: 0 },
          },
        }),
        { status: 200 },
      );
    }
    if (url === "/api/v1/ops/backups") {
      return new Response(
        JSON.stringify({
          backups: [
            {
              filename: "heard-backup-20261220T030000.000Z.db",
              byte_size: 12_500_000,
              created_at: "2026-12-20T03:00:00Z",
            },
          ],
        }),
        { status: 200 },
      );
    }
    if (url === "/api/v1/ops/retention/rules") {
      return new Response(
        JSON.stringify({
          config: {
            enabled: true,
            cron_expr: "0 3 * * *",
            timezone: "Asia/Shanghai",
          },
          protected_tag: "keep",
          rules: [
            {
              id: "preset-noise",
              name: "清理 14 天前媒体与噪音录音",
              enabled: true,
              priority: 10,
              older_than_days: 14,
              kinds: ["media_or_noise"],
              source_types: [],
              only_self_not_participated: false,
              exclude_tags: ["keep"],
              is_preset: true,
              created_at: "2026-12-01T00:00:00Z",
              updated_at: "2026-12-01T00:00:00Z",
            },
          ],
        }),
        { status: 200 },
      );
    }
    if (url === "/api/v1/ops/embeddings/status") {
      return new Response(
        JSON.stringify({
          enabled: true,
          model: "text-embedding-3-small",
          total_done_sessions: 40,
          indexed_sessions: 37,
          missing_vector_sessions: 2,
          stale_model_sessions: 1,
          pending_backfill_sessions: 3,
          indexed_chunks: 610,
          total_chunks: 640,
          active_jobs: 0,
          failed_jobs: 0,
        }),
        { status: 200 },
      );
    }
    if (url === "/api/v1/voiceprint/status") {
      return new Response(
        JSON.stringify({
          enabled: true,
          mode: "subprocess",
          model_id: "wespeaker-cnceleb-resnet34-lm-v1",
          health: { ok: true, mode: "subprocess" },
          verified_embeddings: 24,
          unmatched_embeddings: 5,
          pending_backfill_sessions: 2,
          active_jobs: 0,
          failed_jobs: 0,
        }),
        { status: 200 },
      );
    }
    if (url === "/api/v1/pullsync/status") {
      return new Response(
        JSON.stringify({
          sources: [
            {
              source: "plaud",
              enabled: true,
              poll_interval: "15m0s",
              cursor: "2026-12-20T12:00:00Z",
              last_sync_at: "2026-12-20T14:00:00Z",
              running: false,
              consecutive_failures: 0,
              deleted_count: 1,
              failed_count: 0,
              token: {
                configured: true,
                valid: true,
                has_refresh_token: true,
                has_client_id: true,
                expires_at: "2027-01-20T00:00:00Z",
                expired: false,
              },
            },
            {
              source: "anker_lark",
              enabled: true,
              poll_interval: "15m0s",
              cursor: "cursor-anker-1",
              last_sync_at: "2026-12-20T13:50:00Z",
              running: false,
              consecutive_failures: 0,
              binary: {
                configured_bin: "lark-cli",
                resolved_path: "/usr/local/bin/lark-cli",
                available: true,
              },
            },
          ],
        }),
        { status: 200 },
      );
    }
    if (url === "/api/v1/pullsync/plaud/token" && method === "POST") {
      return new Response(
        JSON.stringify({
          configured: true,
          valid: true,
          has_refresh_token: true,
          has_client_id: true,
          expired: false,
        }),
        { status: 200 },
      );
    }

    return new Response(JSON.stringify({}), { status: 200 });
  });

  return { fetchMock, calls };
}

function renderOps(subtab: OpsSubtab) {
  window.history.replaceState(null, "", `#/ops/${subtab}`);
  return render(
    <RouterProvider>
      <OpsPage subtab={subtab} />
      <Toaster />
    </RouterProvider>,
  );
}

describe("OpsPage (#133)", () => {
  beforeEach(() => {
    saveStoredToken("test-token", true);
    vi.restoreAllMocks();
  });

  afterEach(() => {
    clearStoredToken();
    vi.unstubAllGlobals();
  });

  it("loads ONLY queue endpoints on demand (does not fire storage/engines/sync requests)", async () => {
    const { fetchMock, calls } = createOpsMockFetch();
    vi.stubGlobal("fetch", fetchMock);

    renderOps("queue");

    await screen.findAllByText("Q2 产品路线图与本地算力评审");

    const requestedUrls = calls.map((c) => c.url);
    expect(requestedUrls).toEqual(
      expect.arrayContaining([
        "/api/v1/ops/status",
        "/api/v1/jobs?limit=50",
        "/api/v1/inbox/failed",
        "/api/v1/raw-recordings?limit=30",
      ]),
    );
    expect(requestedUrls.some((u) => u.includes("/ops/storage"))).toBe(false);
    expect(requestedUrls.some((u) => u.includes("/ops/backups"))).toBe(false);
    expect(requestedUrls.some((u) => u.includes("/ops/retention"))).toBe(false);
    expect(requestedUrls.some((u) => u.includes("/ops/embeddings"))).toBe(false);
    expect(requestedUrls.some((u) => u.includes("/voiceprint/status"))).toBe(false);
    expect(requestedUrls.some((u) => u.includes("/pullsync"))).toBe(false);
  });

  it("completes .failed error trace inspection, retry, and confirmed deletion flows", async () => {
    const user = userEvent.setup();
    const { fetchMock, calls } = createOpsMockFetch();
    vi.stubGlobal("fetch", fetchMock);

    renderOps("queue");
    await screen.findByText("broken_meeting.opus");
    expect(screen.getByText(/Ogg Opus tail frame corrupted/)).toBeInTheDocument();

    // Expand full error details
    await user.click(screen.getByRole("button", { name: "报错详情" }));
    expect(screen.getByText(/ffmpeg exit status 1/)).toBeInTheDocument();

    // Retry failed file
    await user.click(screen.getByRole("button", { name: "重试入队" }));
    await waitFor(() => {
      expect(
        calls.some(
          (c) =>
            c.method === "POST" &&
            c.url === "/api/v1/inbox/failed/broken_meeting.opus/retry",
        ),
      ).toBe(true);
    });
    await screen.findByText(/收件箱 \.failed 目录当前为空/);
  });

  it("confirms before deleting a .failed file", async () => {
    const user = userEvent.setup();
    const { fetchMock, calls } = createOpsMockFetch();
    vi.stubGlobal("fetch", fetchMock);

    renderOps("queue");
    await screen.findByText("broken_meeting.opus");

    const failedSection = screen.getByRole("region", { name: "收件箱失败文件" });
    await user.click(within(failedSection).getByRole("button", { name: "删除" }));

    expect(await screen.findByText("删除收件箱失败音频？")).toBeInTheDocument();
    await user.click(screen.getByText("永久删除"));

    await waitFor(() => {
      expect(
        calls.some(
          (c) =>
            c.method === "DELETE" &&
            c.url === "/api/v1/inbox/failed/broken_meeting.opus",
        ),
      ).toBe(true);
    });
  });

  it("loads storage, engines, and sync subtabs strictly on demand and disables 0-byte prune", async () => {
    const { fetchMock, calls } = createOpsMockFetch();
    vi.stubGlobal("fetch", fetchMock);

    const { rerender } = renderOps("storage");
    await screen.findByText("归档音频磁盘占用分布");
    expect(calls.every((c) => c.url.startsWith("/api/v1/ops/"))).toBe(true);

    // 0-byte folded_duplicate prune button is disabled
    const zeroBtn = screen.getByRole("button", { name: "无占用" });
    expect(zeroBtn).toBeDisabled();

    // Switch to engines
    calls.length = 0;
    rerender(
      <RouterProvider>
        <OpsPage subtab="engines" />
      </RouterProvider>,
    );
    await screen.findByText("text-embedding-3-small");
    await screen.findByText("wespeaker-cnceleb-resnet34-lm-v1");
    expect(calls.map((c) => c.url).sort()).toEqual([
      "/api/v1/ops/embeddings/status",
      "/api/v1/voiceprint/status",
    ]);
  });

  it("keeps Plaud OAuth Token inside modal, clears immediately on submit, and never echoes secret", async () => {
    const user = userEvent.setup();
    const { fetchMock, calls } = createOpsMockFetch();
    vi.stubGlobal("fetch", fetchMock);

    renderOps("sync");
    await screen.findByText("Plaud 录音豆");

    // Token textarea is not rendered inline on the page before opening modal
    expect(screen.queryByLabelText("Plaud OAuth Token JSON")).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "配置 Token" }));
    const textarea = await screen.findByLabelText("Plaud OAuth Token JSON");

    const secretPayload = '{"access_token":"plaud-ultra-secret-999","refresh_token":"rt-1"}';
    fireEvent.change(textarea, { target: { value: secretPayload } });
    await user.click(screen.getByText("导入并清空"));

    await waitFor(() => {
      expect(
        calls.some(
          (c) => c.method === "POST" && c.url === "/api/v1/pullsync/plaud/token",
        ),
      ).toBe(true);
    });

    // Modal closed and secret never echoed anywhere in DOM
    expect(document.body.textContent).not.toContain("plaud-ultra-secret-999");

    // Re-opening modal must show an empty textarea
    await user.click(screen.getByRole("button", { name: "配置 Token" }));
    const reopened = (await screen.findByLabelText(
      "Plaud OAuth Token JSON",
    )) as HTMLTextAreaElement;
    expect(reopened.value).toBe("");
  });

  it("clears Plaud Token immediately before network await and keeps it scrubbed on 400 error", async () => {
    const user = userEvent.setup();
    const { fetchMock } = createOpsMockFetch();
    let rejectOrResolveToken!: (resp: Response) => void;

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url === "/api/v1/pullsync/plaud/token" && (init?.method ?? "GET").toUpperCase() === "POST") {
          return new Promise<Response>((resolve) => {
            rejectOrResolveToken = resolve;
          });
        }
        return fetchMock(input, init);
      }),
    );

    renderOps("sync");
    await screen.findByText("Plaud 录音豆");
    await user.click(screen.getByRole("button", { name: "配置 Token" }));
    const textarea = (await screen.findByLabelText(
      "Plaud OAuth Token JSON",
    )) as HTMLTextAreaElement;

    const secret = '{"access_token":"secret-while-pending-400"}';
    fireEvent.change(textarea, { target: { value: secret } });
    await user.click(screen.getByText("导入并清空"));

    // While request is still in-flight, textarea must already be cleared and secret absent from DOM
    await waitFor(() => {
      expect(textarea.value).toBe("");
    });
    expect(document.body.textContent).not.toContain("secret-while-pending-400");

    // Simulate HTTP 400 validation failure
    rejectOrResolveToken(
      new Response(JSON.stringify({ error: "invalid plaud token format" }), { status: 400 }),
    );
    await screen.findByText(/invalid plaud token format/);
    expect(textarea.value).toBe("");
    expect(document.body.textContent).not.toContain("secret-while-pending-400");
  });

  it("surfaces historical failed jobs beyond the latest 50 via server status filter", async () => {
    const user = userEvent.setup();
    const { fetchMock } = createOpsMockFetch();
    const requestedJobUrls: string[] = [];

    const fiftyDoneJobs = Array.from({ length: 50 }, (_, i) => ({
      job_id: `done-${i}`,
      session_id: `sess-done-${i}`,
      session_title: `已完成会话 ${i + 1}`,
      asset_id: `asset-done-${i}`,
      job_type: "transcribe",
      status: "done",
      stage: "done",
      attempts: 1,
      max_attempts: 3,
      created_at: "2026-12-20T14:00:00Z",
      updated_at: "2026-12-20T14:00:00Z",
    }));
    const olderFailedJob = {
      job_id: "older-failed-1",
      session_id: "sess-older-failed",
      session_title: "历史失败会议（第 51 条）",
      asset_id: "asset-older-failed",
      job_type: "transcribe",
      status: "failed",
      stage: "failed",
      failed_stage: "asr",
      attempts: 3,
      max_attempts: 3,
      last_error: "历史 ASR 超时",
      created_at: "2026-12-10T10:00:00Z",
      updated_at: "2026-12-10T10:05:00Z",
    };

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url.startsWith("/api/v1/jobs")) {
          requestedJobUrls.push(url);
          if (url.includes("status=failed")) {
            return new Response(JSON.stringify({ jobs: [olderFailedJob] }), { status: 200 });
          }
          return new Response(JSON.stringify({ jobs: fiftyDoneJobs }), { status: 200 });
        }
        return fetchMock(input, init);
      }),
    );

    renderOps("queue");
    await screen.findAllByText("已完成会话 1");

    // Bulk retry button must reflect real failed count (1), NOT 0 from recent 50 slice
    const retryAllBtn = screen.getByRole("button", { name: /重试全部失败 \(1\)/ });
    expect(retryAllBtn).toBeEnabled();

    // Clicking "失败" filter queries server with status=failed and reveals the historical failed job
    const filterList = screen.getByRole("tablist", { name: "队列状态筛选" });
    await user.click(within(filterList).getByRole("tab", { name: /失败/ }));

    await screen.findAllByText("历史失败会议（第 51 条）");
    expect(requestedJobUrls.some((u) => u.includes("status=failed"))).toBe(true);
  });

  it("ignores stale refresh from an old tab action after switching to another subtab", async () => {
    const user = userEvent.setup();
    const { fetchMock } = createOpsMockFetch();
    let resolveRetry!: (resp: Response) => void;
    let resolveStorage!: (resp: Response) => void;
    const postSwitchUrls: string[] = [];
    let switchedToStorage = false;

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = (init?.method ?? "GET").toUpperCase();
        if (switchedToStorage) {
          postSwitchUrls.push(`${method} ${url}`);
        }
        if (url === "/api/v1/jobs/job-2/retry" && method === "POST") {
          return new Promise<Response>((resolve) => {
            resolveRetry = resolve;
          });
        }
        if (url === "/api/v1/ops/storage") {
          return new Promise<Response>((resolve) => {
            resolveStorage = resolve;
          });
        }
        return fetchMock(input, init);
      }),
    );

    const { rerender } = renderOps("queue");
    await screen.findAllByText("客户访谈：法务团队离线归档需求");

    // Start retry on queue tab (stays pending)
    const retryBtns = screen.getAllByRole("button", { name: "重试" });
    await user.click(retryBtns[0]);

    // Switch to storage tab while retry is still in flight
    switchedToStorage = true;
    rerender(
      <RouterProvider>
        <OpsPage subtab="storage" />
        <Toaster />
      </RouterProvider>,
    );

    await waitFor(() => {
      expect(typeof resolveStorage).toBe("function");
    });

    // Old queue retry completes now -> must NOT refresh queue or cancel storage load
    resolveRetry(new Response(JSON.stringify({ job_id: "job-2", status: "queued" }), { status: 200 }));
    await waitFor(() => {
      expect(postSwitchUrls.some((u) => u.includes("/api/v1/jobs"))).toBe(false);
    });

    // Now storage resolves and must render intact (not blank/discarded)
    resolveStorage(
      new Response(
        JSON.stringify({
          total_files: 6,
          total_bytes: 1_048_576,
          pruned_sessions: 1,
          categories: {
            normal: { sessions: 6, files: 6, bytes: 1_048_576 },
            media_or_noise: { sessions: 0, files: 0, bytes: 0 },
            folded_duplicate: { sessions: 0, files: 0, bytes: 0 },
          },
        }),
        { status: 200 },
      ),
    );

    await screen.findByText(/1\.0 MB · 6 文件/);
    expect(postSwitchUrls.some((u) => u.includes("/api/v1/jobs"))).toBe(false);
  });

  it("localizes recorrect and stage rerun job types to Chinese without leaking raw English enum", () => {
    expect(formatJobType("recorrect")).toBe("重跑精校");
    expect(formatJobType("rerun_correct")).toBe("重跑精校");
    expect(formatJobType("resummarize")).toBe("重算纪要");
    expect(formatJobType("reembed")).toBe("向量索引");
    expect(formatJobType("transcribe")).toBe("转写与纪要");
  });
});
