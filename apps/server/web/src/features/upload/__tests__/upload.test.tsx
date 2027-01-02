import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { clearStoredToken, saveStoredToken } from "@/lib/api";
import { RouterProvider } from "@/lib/router";
import { IncrementalSHA256, computeFileSHA256 } from "../sha256";
import {
  UPLOAD_CHANNEL_OPTIONS,
  UPLOAD_SOURCE_OPTIONS,
  resetUploadStore,
} from "../upload-store";
import { UploadDrawer } from "../UploadDrawer";

function makeWavFile(name: string, payload: string): File {
  const bytes = new TextEncoder().encode(`RIFF\x24\x00\x00\x00WAVE${payload}`);
  return new File([bytes], name, { type: "audio/wav", lastModified: 1734681600000 });
}

describe("UploadDrawer & batch upload (#133)", () => {
  beforeEach(() => {
    saveStoredToken("upload-test-token", true);
    resetUploadStore();
    vi.restoreAllMocks();
  });

  afterEach(() => {
    resetUploadStore();
    clearStoredToken();
    vi.unstubAllGlobals();
  });

  it("uses pure Chinese dropdown labels with zero raw English enum parentheticals", () => {
    render(
      <RouterProvider>
        <UploadDrawer open={true} onOpenChange={() => {}} />
      </RouterProvider>,
    );

    const sourceSelect = screen.getByLabelText("来源类型");
    const channelSelect = screen.getByLabelText("声道布局");
    const allOptionText = [
      ...Array.from(sourceSelect.querySelectorAll("option")).map((o) => o.textContent ?? ""),
      ...Array.from(channelSelect.querySelectorAll("option")).map((o) => o.textContent ?? ""),
    ].join(" | ");

    expect(UPLOAD_SOURCE_OPTIONS.length).toBeGreaterThanOrEqual(6);
    expect(UPLOAD_CHANNEL_OPTIONS.length).toBe(3);
    expect(allOptionText).not.toMatch(/manual_import|dual_me_remote|mono_mixed|stereo_mixed|offline_bean|phone_memo/);
    expect(allOptionText).toContain("手动导入");
    expect(allOptionText).toContain("双轨（左我右远端）");
  });

  it("computes identical SHA-256 via Web Crypto and pure-JS IncrementalSHA256 fallback", async () => {
    const file = makeWavFile("hash_check.wav", "hello-heard-sha256");
    const webCryptoHash = await computeFileSHA256(file);
    expect(webCryptoHash).toMatch(/^[0-9a-f]{64}$/);

    // Simulate non-HTTPS LAN context where crypto.subtle is unavailable
    const origCrypto = globalThis.crypto;
    vi.stubGlobal("crypto", {});
    try {
      const fallbackHash = await computeFileSHA256(file);
      expect(fallbackHash).toBe(webCryptoHash);
    } finally {
      vi.stubGlobal("crypto", origCrypto);
    }

    // Known NIST test vector for "abc"
    const hasher = new IncrementalSHA256();
    hasher.update(new TextEncoder().encode("abc"));
    expect(hasher.digestHex()).toBe(
      "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
    );
  });

  it("uploads multiple files, surfaces queued / duplicate / failed states, and retries failed items", async () => {
    const user = userEvent.setup();
    let failCount = 0;
    const uploadedMeta: Array<Record<string, unknown>> = [];

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      expect(String(input)).toBe("/api/v1/ingest/upload");
      const fd = init?.body as FormData;
      const metaRaw = String(fd.get("meta") ?? "{}");
      const meta = JSON.parse(metaRaw) as Record<string, unknown>;
      uploadedMeta.push(meta);

      const title = String(meta.title_hint ?? "");
      if (title.includes("dup")) {
        return new Response(
          JSON.stringify({
            session_id: "sess-existing-1",
            job_id: "job-existing-1",
            deduplicated: true,
            status: "done",
          }),
          { status: 200 },
        );
      }
      if (title.includes("flaky") && failCount === 0) {
        failCount += 1;
        return new Response(JSON.stringify({ error: "temporary upstream timeout" }), {
          status: 503,
        });
      }
      return new Response(
        JSON.stringify({
          session_id: "sess-new-1",
          job_id: "job-new-1",
          deduplicated: false,
          status: "queued",
        }),
        { status: 201 },
      );
    });
    vi.stubGlobal("fetch", fetchMock);

    render(
      <RouterProvider>
        <UploadDrawer open={true} onOpenChange={() => {}} />
      </RouterProvider>,
    );

    const fileInput = screen.getByLabelText("选择要批量上传的音频文件") as HTMLInputElement;
    expect(fileInput.multiple).toBe(true);

    const f1 = makeWavFile("weekly_sync.wav", "audio-content-1");
    const f2 = makeWavFile("dup_recording.wav", "audio-content-2");
    const f3 = makeWavFile("flaky_clip.wav", "audio-content-3");

    await user.upload(fileInput, [f1, f2, f3]);

    await waitFor(() => {
      expect(screen.getByText("已入队")).toBeInTheDocument();
      expect(screen.getByText("重复跳过")).toBeInTheDocument();
      expect(screen.getByText("上传失败")).toBeInTheDocument();
    });

    expect(uploadedMeta.length).toBe(3);
    for (const meta of uploadedMeta) {
      expect(meta.schema_version).toBe("1.0");
      expect(String(meta.sha256)).toMatch(/^[0-9a-f]{64}$/);
    }

    // Direct links rendered for queued & duplicate items
    expect(screen.getByRole("button", { name: /直达会话/ })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /打开已有/ })).toBeInTheDocument();

    // Retry the failed item and verify it transitions to queued
    await user.click(screen.getByRole("button", { name: "重试" }));
    await waitFor(() => {
      expect(screen.getAllByText("已入队")).toHaveLength(2);
    });
    expect(screen.queryByText("上传失败")).not.toBeInTheDocument();
  });
});
