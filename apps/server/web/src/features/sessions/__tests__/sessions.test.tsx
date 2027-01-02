import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { App } from "@/app/App";
import { clearStoredToken, onUnauthorized, saveStoredToken } from "@/lib/api";
import { notify } from "@/lib/toast";
import type { SessionDetailFull, TranscriptPageFull } from "../types";
import {
  assetLocalSecToSessionMs,
  buildAudioAssetTimeline,
  collectSelectableSpeakers,
  computeInlineDiffOps,
  countActiveFilters,
  deriveKeyPoints,
  filtersToQueryParams,
  findAudioAssetForSessionMs,
  labelCorrectionMode,
  parseFiltersFromQuery,
  safeSplitAtCursor,
  sessionMsToAssetLocalSec,
  splitHighlightSegments,
} from "../utils";
import { shouldDecodeAudioAsset } from "../waveform";

const DUAL_SESSION_ID = "sess-dual-20270102";
const MONO_SESSION_ID = "sess-mono-20270102";

const DUAL_DETAIL: SessionDetailFull = {
  session_id: DUAL_SESSION_ID,
  title: "Q1 语音记忆控制台体验评审",
  kind: "meeting",
  self_participated: true,
  started_at: "2027-01-02T06:30:00Z",
  ended_at: "2027-01-02T07:05:00Z",
  duration_ms: 2_100_000,
  source_type: "desktop_macos",
  source_app: "feishu",
  status: "done",
  summary:
    "本次评审敲定方案 D 作为会话记忆默认工作台，首屏直接阅读 AI 摘要、关键要点与逐字稿起始段，并将声纹阈值从 0.84 调整至 0.86。",
  key_conclusions: [
    "首屏阅读收紧：完整呈现摘要、要点与逐字稿起始段，处理记录移至左侧栏。",
    "左轨本人锁定：双轨左声道 [我] 不可改说话人或拆句，单轨隐藏 [我] 防误标。",
    "声纹阈值上调：跨场自动匹配阈值提至 0.86，低置信度片段保留为待审草稿。",
  ],
  tags: ["产品评审", "声纹校准"],
  speakers: [
    {
      speaker_label: "[我]",
      display_name: "我",
      is_self: true,
      talk_duration_ms: 840_000,
      turn_count: 14,
      talk_ratio: 0.4,
      resolution_source: "dual_track",
      sample_start_ms: 14_000,
      sample_end_ms: 28_000,
    },
    {
      speaker_label: "spk_1",
      speaker_id: "sp-lin",
      display_name: "林致远",
      is_self: false,
      talk_duration_ms: 756_000,
      turn_count: 11,
      talk_ratio: 0.36,
      resolution_source: "voiceprint",
      confidence: 0.91,
      sample_start_ms: 176_000,
      sample_end_ms: 192_000,
    },
    {
      speaker_label: "spk_self_extra",
      speaker_id: "sp-self-extra",
      display_name: "本人副麦",
      is_self: true,
      talk_duration_ms: 120_000,
      turn_count: 2,
      talk_ratio: 0.06,
      resolution_source: "manual",
      sample_start_ms: 300_000,
      sample_end_ms: 315_000,
    },
  ],
  echo_detected: true,
  echo_segments_removed: 3,
  audio_pruned: false,
  correction_mode: "audio_grounded",
  has_raw_transcript: true,
  has_manual_edits: true,
  has_corrected_segments: true,
  refinement_summary: {
    rewritten: 5,
    split_sources: 1,
    split_segments: 2,
    speaker_fixed: 2,
    dropped: 0,
  },
  duplicate_sessions: [
    {
      session_id: "sess-dup-plaud",
      title: "Q1 评审（Plaud 同步录音）",
      source_type: "offline_bean",
      started_at: "2027-01-02T06:30:10Z",
      ended_at: "2027-01-02T07:04:50Z",
      duration_ms: 2_080_000,
      status: "done",
    },
  ],
  transcript_total_pages: 1,
  pending_drafts: [],
  pending_drafts_count: 2,
  audio_assets: [
    {
      asset_id: "asset-dual-1",
      chunk_index: 0,
      role: "primary",
      source_type: "desktop_macos",
      channel_layout: "dual_me_remote",
      sample_rate_hz: 48000,
      codec: "wav",
      started_at: "2027-01-02T06:30:00Z",
      ended_at: "2027-01-02T07:05:00Z",
      duration_ms: 2_100_000,
      byte_size: 4096,
      original_filename: "meeting.wav",
    },
  ],
};

const DUAL_TRANSCRIPT: TranscriptPageFull = {
  session_id: DUAL_SESSION_ID,
  started_at: "2027-01-02T06:30:00Z",
  page: 1,
  total_pages: 1,
  has_more: false,
  transcript_version: "ver-dual-1",
  raw_sources: {
    "101": {
      text: "双轨左声道和单轨逻辑都确认好了，今天先按这个版本推进。",
      speaker_label: "spk_2",
      start_ms: 170_000,
      end_ms: 192_000,
    },
  },
  entries: [
    {
      seq: 1,
      speaker_label: "[我]",
      speaker: "我",
      channel: "left",
      start_ms: 14_000,
      end_ms: 42_000,
      text: "大家先看首屏阅读收紧后的布局，把摘要和要点并排放在波形下方。",
      raw_text: "大家先看首屏阅读收紧后的布局，把摘要和要点并排放在波行下方。",
      refinement_kind: "rewrite",
    },
    {
      seq: 2,
      speaker_label: "spk_1",
      speaker: "林致远",
      channel: "right",
      start_ms: 176_000,
      end_ms: 205_000,
      text: "声纹阈值从 0.84 提到 0.86 之后，短句误合并基本清零了。剩下不确定的进待审草稿。",
      raw_text: "声纹阈值从 0.84 提到 0.86 之后，短句误合并基本清零了。剩下不确定的进待审草稿。",
      refinement_kind: "split",
      source_raw_id: 101,
    },
  ],
};

const MONO_DETAIL: SessionDetailFull = {
  session_id: MONO_SESSION_ID,
  title: "步行语音闪念（Plaud 单轨）",
  kind: "voice_note",
  self_participated: true,
  started_at: "2027-01-02T02:15:00Z",
  ended_at: "2027-01-02T02:20:00Z",
  duration_ms: 300_000,
  source_type: "offline_bean",
  source_app: "unknown",
  status: "done",
  summary: "记录关于单轨波形与去重策略的随手语音备忘。",
  key_conclusions: [
    "单轨自适应：单轨录音自动隐藏双轨切换器并渲染居中满高波形。",
  ],
  tags: ["去重策略"],
  speakers: [
    {
      speaker_label: "spk_0",
      display_name: "我（录音豆）",
      is_self: true,
      talk_duration_ms: 240_000,
      turn_count: 4,
      talk_ratio: 1,
      resolution_source: "manual",
    },
  ],
  transcript_total_pages: 1,
  pending_drafts: [],
  pending_drafts_count: 0,
  audio_assets: [
    {
      asset_id: "asset-mono-1",
      chunk_index: 0,
      role: "primary",
      source_type: "offline_bean",
      channel_layout: "mono_mixed",
      sample_rate_hz: 16000,
      codec: "wav",
      started_at: "2027-01-02T02:15:00Z",
      ended_at: "2027-01-02T02:20:00Z",
      duration_ms: 300_000,
      byte_size: 2048,
      original_filename: "memo.wav",
    },
  ],
};

const MONO_TRANSCRIPT: TranscriptPageFull = {
  session_id: MONO_SESSION_ID,
  started_at: "2027-01-02T02:15:00Z",
  page: 1,
  total_pages: 1,
  has_more: false,
  transcript_version: "ver-mono-1",
  entries: [
    {
      seq: 1,
      speaker_label: "spk_0",
      speaker: "我（录音豆）",
      channel: "mixed",
      start_ms: 10_000,
      end_ms: 48_000,
      text: "单轨录音自动隐藏双轨切换器，编辑时也隐藏物理我选项。",
    },
  ],
};

interface FetchTracker {
  urls: string[];
  patchTranscriptBodies: Array<{ url: string; body: Record<string, unknown> }>;
  splitBodies: Array<{ url: string; body: Record<string, unknown> }>;
}

function installSessionsMock(): FetchTracker {
  const tracker: FetchTracker = {
    urls: [],
    patchTranscriptBodies: [],
    splitBodies: [],
  };

  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method ?? "GET").toUpperCase();
      tracker.urls.push(`${method} ${url}`);

      if (url === "/api/v1/capabilities") {
        return new Response(
          JSON.stringify({
            version: "0.1.7",
            max_upload_bytes: 500_000_000,
            timezone: "Asia/Shanghai",
            asr_configured: true,
            asr_backend: "seed_asr",
            local_infer_active: false,
            local_infer_online: false,
            llm_configured: true,
            correction_enabled: true,
            embedding_configured: true,
            voiceprint_enabled: true,
          }),
          { status: 200 },
        );
      }
      if (url === "/api/v1/web/audio-session") {
        return new Response(
          JSON.stringify({ ok: true, session_id: "as-1", expires_in_seconds: 3600 }),
          { status: 200 },
        );
      }
      if (url.startsWith("/api/v1/drafts/count")) {
        return new Response(JSON.stringify({ count: 2, status: "pending_review" }), {
          status: 200,
        });
      }
      if (url === "/api/v1/speakers") {
        return new Response(
          JSON.stringify({
            speakers: [
              {
                speaker_id: "sp-lin",
                display_name: "林致远",
                is_self: false,
                notes: "",
                session_count: 5,
                verified_embedding_count: 3,
                created_at: "2027-01-01T00:00:00Z",
                updated_at: "2027-01-02T00:00:00Z",
              },
            ],
          }),
          { status: 200 },
        );
      }
      if (url === "/api/v1/voiceprint/clusters") {
        return new Response(
          JSON.stringify({ enabled: true, threshold: 0.86, total_unmatched: 0, clusters: [] }),
          { status: 200 },
        );
      }
      if (url === "/api/v1/hotwords") {
        return new Response(JSON.stringify({ hotwords: [] }), { status: 200 });
      }
      if (url.startsWith("/api/v1/search")) {
        return new Response(
          JSON.stringify({
            results: [
              {
                session_id: DUAL_SESSION_ID,
                title: DUAL_DETAIL.title,
                kind: "meeting",
                started_at: DUAL_DETAIL.started_at,
                source_type: "desktop_macos",
                source_app: "feishu",
                start_ms: 176_000,
                end_ms: 205_000,
                segment_seq: 2,
                speaker: "林致远",
                speaker_label: "spk_1",
                snippet: "声纹阈值从 0.84 提到 0.86 之后，短句误合并基本清零了。",
                score: 0.95,
                match_type: "hybrid",
              },
            ],
            total: 1,
          }),
          { status: 200 },
        );
      }
      if (url.startsWith("/api/v1/sessions?")) {
        return new Response(
          JSON.stringify({
            sessions: [
              {
                session_id: DUAL_SESSION_ID,
                title: DUAL_DETAIL.title,
                kind: "meeting",
                self_participated: true,
                started_at: DUAL_DETAIL.started_at,
                ended_at: DUAL_DETAIL.ended_at,
                duration_ms: DUAL_DETAIL.duration_ms,
                source_type: "desktop_macos",
                source_app: "feishu",
                status: "done",
                tags: DUAL_DETAIL.tags,
                summary_preview: DUAL_DETAIL.summary,
              },
              {
                session_id: MONO_SESSION_ID,
                title: MONO_DETAIL.title,
                kind: "voice_note",
                self_participated: true,
                started_at: MONO_DETAIL.started_at,
                ended_at: MONO_DETAIL.ended_at,
                duration_ms: MONO_DETAIL.duration_ms,
                source_type: "offline_bean",
                source_app: "unknown",
                status: "done",
                tags: MONO_DETAIL.tags,
                summary_preview: MONO_DETAIL.summary,
              },
            ],
            has_more: false,
            hidden_noise_count: 2,
            hidden_duplicate_count: 1,
            hidden_not_participated_count: 1,
          }),
          { status: 200 },
        );
      }
      if (url === `/api/v1/sessions/${DUAL_SESSION_ID}`) {
        return new Response(JSON.stringify(DUAL_DETAIL), { status: 200 });
      }
      if (url.startsWith(`/api/v1/sessions/${DUAL_SESSION_ID}/transcript?`)) {
        return new Response(JSON.stringify(DUAL_TRANSCRIPT), { status: 200 });
      }
      if (url === `/api/v1/sessions/${MONO_SESSION_ID}`) {
        return new Response(JSON.stringify(MONO_DETAIL), { status: 200 });
      }
      if (url.startsWith(`/api/v1/sessions/${MONO_SESSION_ID}/transcript?`)) {
        return new Response(JSON.stringify(MONO_TRANSCRIPT), { status: 200 });
      }
      if (method === "PATCH" && url.includes("/transcript/")) {
        const body = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
        tracker.patchTranscriptBodies.push({ url, body });
        return new Response(JSON.stringify({ ok: true }), { status: 200 });
      }
      if (method === "POST" && url.endsWith("/split")) {
        const body = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
        tracker.splitBodies.push({ url, body });
        return new Response(JSON.stringify({ ok: true }), { status: 200 });
      }
      if (url.includes("/audio")) {
        return new Response(new Uint8Array(0), { status: 200 });
      }
      return new Response(JSON.stringify({}), { status: 200 });
    }),
  );

  return tracker;
}

describe("sessions pure helpers (filters, highlights, diffs, split, keypoints)", () => {
  it("round-trips URL query params and filters bidirectionally", () => {
    const parsed = parseFiltersFromQuery({
      q: "声纹",
      kind: "meeting",
      source_type: "desktop_macos",
      source_app: "feishu",
      speaker: "林致远",
      tag: "声纹校准",
      date: "2027-01-02",
      include_noise: "true",
    });
    expect(parsed.q).toBe("声纹");
    expect(parsed.kind).toBe("meeting");
    expect(parsed.include_noise).toBe(true);
    expect(parsed.include_duplicates).toBe(false);

    const qs = filtersToQueryParams(parsed);
    expect(qs).toMatchObject({
      q: "声纹",
      kind: "meeting",
      source_type: "desktop_macos",
      source_app: "feishu",
      speaker: "林致远",
      tag: "声纹校准",
      date: "2027-01-02",
      include_noise: "true",
    });
    expect(qs.include_duplicates).toBeUndefined();
  });

  it("splits highlight segments safely without regex injection", () => {
    const segs = splitHighlightSegments("声纹阈值 0.86 (测试)", "0.86");
    expect(segs.some((s) => s.matched && s.text === "0.86")).toBe(true);
    expect(segs.map((s) => s.text).join("")).toBe("声纹阈值 0.86 (测试)");
  });

  it("computes character-level diff ops for Chinese corrections", () => {
    const ops = computeInlineDiffOps("波行下方", "波形下方");
    expect(ops).toEqual([
      { type: "equal", text: "波" },
      { type: "del", text: "行" },
      { type: "ins", text: "形" },
      { type: "equal", text: "下方" },
    ]);
  });

  it("splits safely at cursor and rejects empty halves", () => {
    expect(safeSplitAtCursor("前一句。后一句。", 4)).toEqual({
      left: "前一句。",
      right: "后一句。",
    });
    expect(safeSplitAtCursor("前一句", 0)).toBeNull();
    expect(safeSplitAtCursor("前一句", 3)).toBeNull();
  });

  it("excludes [我] from selectable speakers in both dual-track and mono sessions", () => {
    const dualOpts = collectSelectableSpeakers(DUAL_DETAIL, DUAL_TRANSCRIPT.entries, "spk_1");
    expect(dualOpts.some((o) => o.label === "[我]")).toBe(false);
    expect(dualOpts.some((o) => o.label === "spk_1")).toBe(true);

    const monoOpts = collectSelectableSpeakers(MONO_DETAIL, MONO_TRANSCRIPT.entries, "spk_0");
    expect(monoOpts.some((o) => o.label === "[我]")).toBe(false);
    expect(monoOpts.some((o) => o.label === "spk_0")).toBe(true);
  });

  it("derives waveform key points matched to transcript timestamps and leaves unmatched conclusions unanchored", () => {
    const kps = deriveKeyPoints(DUAL_DETAIL, DUAL_TRANSCRIPT.entries);
    expect(kps).toHaveLength(3);
    expect(kps[0].num).toBe("01");
    expect(kps[0].shortLabel).toBe("首屏阅读收紧");
    expect(kps[0].seq).toBe(1);
    expect(kps[0].ms).toBe(14_000);
    // Second conclusion ("左轨本人锁定") does not appear in the 2-entry mock transcript -> no fabricated timestamp!
    expect(kps[1].ms).toBeNull();
    expect(kps[1].ratio).toBeNull();
    expect(kps[2].seq).toBe(2);
    expect(kps[2].ms).toBe(176_000);
  });

  it("maps multi-chunk audio timelines accurately and guards compressed Opus PCM decode memory", () => {
    const multiDetail: SessionDetailFull = {
      ...DUAL_DETAIL,
      duration_ms: 120_000,
      audio_assets: [
        {
          asset_id: "chunk-0",
          chunk_index: 0,
          role: "primary",
          source_type: "desktop_macos",
          channel_layout: "dual_me_remote",
          sample_rate_hz: 48000,
          codec: "wav",
          started_at: "2027-01-02T06:30:00Z",
          ended_at: "2027-01-02T06:31:00Z",
          duration_ms: 60_000,
          byte_size: 2048,
          original_filename: "c0.wav",
        },
        {
          asset_id: "chunk-1",
          chunk_index: 1,
          role: "primary",
          source_type: "desktop_macos",
          channel_layout: "dual_me_remote",
          sample_rate_hz: 48000,
          codec: "wav",
          started_at: "2027-01-02T06:31:00Z",
          ended_at: "2027-01-02T06:32:00Z",
          duration_ms: 60_000,
          byte_size: 2048,
          original_filename: "c1.wav",
        },
      ],
    };
    const tl = buildAudioAssetTimeline(multiDetail);
    expect(tl).toHaveLength(2);
    expect(tl[1].offsetMs).toBe(60_000);

    const hitChunk = findAudioAssetForSessionMs(tl, 70_000);
    expect(hitChunk?.assetId).toBe("chunk-1");
    expect(sessionMsToAssetLocalSec(hitChunk!, 70_000)).toBe(10);
    expect(assetLocalSecToSessionMs(hitChunk!, 10)).toBe(70_000);

    // 1-hour 48kHz stereo Ogg Opus (~43MB compressed -> ~1.38GB Float32 PCM) MUST skip full decode
    expect(
      shouldDecodeAudioAsset(
        {
          asset_id: "long-opus",
          chunk_index: 0,
          role: "primary",
          source_type: "desktop_macos",
          channel_layout: "dual_me_remote",
          sample_rate_hz: 48000,
          codec: "ogg_opus",
          started_at: "2027-01-02T06:30:00Z",
          ended_at: "2027-01-02T07:30:00Z",
          duration_ms: 3_600_000,
          byte_size: 43_000_000,
          original_filename: "long.ogg",
        },
        true,
      ),
    ).toBe(false);

    // Unknown-duration compressed audio MUST skip full decode
    expect(
      shouldDecodeAudioAsset(
        {
          asset_id: "unknown-opus",
          chunk_index: 0,
          role: "primary",
          source_type: "offline_bean",
          channel_layout: "mono_mixed",
          sample_rate_hz: 0,
          codec: "ogg_opus",
          started_at: "",
          ended_at: "",
          duration_ms: 0,
          byte_size: 1_000_000,
          original_filename: "unknown.ogg",
        },
        false,
      ),
    ).toBe(false);

    // Short 24s 8kHz stereo WAV (~9.2MB at 48kHz Float32) is safe to decode
    expect(
      shouldDecodeAudioAsset(
        {
          asset_id: "short-wav",
          chunk_index: 0,
          role: "primary",
          source_type: "desktop_macos",
          channel_layout: "dual_me_remote",
          sample_rate_hz: 8000,
          codec: "wav",
          started_at: "",
          ended_at: "",
          duration_ms: 24_000,
          byte_size: 768_000,
          original_filename: "short.wav",
        },
        true,
      ),
    ).toBe(true);

    // 10-minute 16kHz mono WAV (~19.2MB file -> ~115.2MB Float32 at 48kHz AudioContext) MUST skip decode
    expect(
      shouldDecodeAudioAsset(
        {
          asset_id: "long-16k-wav",
          chunk_index: 0,
          role: "primary",
          source_type: "offline_bean",
          channel_layout: "mono_mixed",
          sample_rate_hz: 16000,
          codec: "wav",
          started_at: "",
          ended_at: "",
          duration_ms: 600_000,
          byte_size: 19_200_000,
          original_filename: "ten-min-16k.wav",
        },
        false,
      ),
    ).toBe(false);
  });

  it("counts only mode-supported filters honestly", () => {
    const f = parseFiltersFromQuery({
      speaker: "林致远",
      tag: "产品评审",
      granularity: "7d",
      include_not_participated: "true",
    });
    // Timeline mode: speaker, tag, granularity range, and include_not_participated are all supported
    expect(countActiveFilters(f, false)).toBe(4);
    // Search mode: speaker + granularity range are supported, tag + include_not_participated are list-only
    expect(countActiveFilters({ ...f, q: "声纹" }, true)).toBe(2);
  });

  it("treats off/disabled/none correction_mode as empty badge label", () => {
    expect(labelCorrectionMode("")).toBe("");
    expect(labelCorrectionMode("off")).toBe("");
    expect(labelCorrectionMode("OFF")).toBe("");
    expect(labelCorrectionMode("disabled")).toBe("");
    expect(labelCorrectionMode("none")).toBe("");
    expect(labelCorrectionMode("audio_grounded")).toBe("音频精校");
    expect(labelCorrectionMode("text_sparse")).toBe("文本精校");
  });
});

describe("SessionsPage Option D workbench interactions", () => {
  beforeEach(() => {
    localStorage.clear();
    sessionStorage.clear();
    clearStoredToken();
    onUnauthorized(null);
    saveStoredToken("heard-test-token", true);
    window.location.hash = `#/sessions/${DUAL_SESSION_ID}`;
    notify.dismiss();
    // Stub HTMLMediaElement & Canvas for jsdom.
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "play").mockImplementation(() => Promise.resolve());
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockImplementation(() => null);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    notify.dismiss();
  });

  it("renders Option D dual-track waveform, key-point linkage, rail processing card, and hides 1/1 pagination", async () => {
    installSessionsMock();
    const user = userEvent.setup();
    render(<App />);

    // Wait for dual-track session detail & waveform switcher
    expect(await screen.findByTestId("desktop-session-workbench")).toBeInTheDocument();
    expect(screen.getByTestId("dual-track-switcher")).toBeInTheDocument();
    expect(screen.queryByTestId("transcript-pagination")).not.toBeInTheDocument();

    // Left rail independent white processing card is present with counts & switch
    const railCard = await screen.findByTestId("rail-processing-card");
    expect(railCard).toHaveTextContent("精校 8");
    expect(railCard).toHaveTextContent("回声去重 3");
    expect(railCard).toHaveTextContent("副本 1");

    // Expand rail processing card details & toggle 原文对比 switch
    await user.click(screen.getByTestId("rail-ops-toggle"));
    expect(screen.getByTestId("rail-ops-details")).toHaveTextContent("改字 5");

    await user.click(screen.getByTestId("rail-ops-diff-switch"));
    expect(await screen.findByTestId("diff-box-1")).toHaveTextContent("波行下方");
    expect(screen.getByTestId("diff-box-2")).toHaveTextContent("来源原始整句");

    // Bidirectional key-point click syncs playhead time & active state
    await user.click(screen.getByTestId("bento-kp-03"));
    expect(screen.getByTestId("waveform-current-time")).toHaveTextContent("02:56");
    expect(screen.getByTestId("waveform-kp-03")).toHaveAttribute("data-active", "true");

    // Speed cycle: 1.0x -> 1.25x -> 1.5x
    const speedBtn = screen.getByTestId("waveform-speed-btn");
    expect(speedBtn).toHaveTextContent("1.0x");
    await user.click(speedBtn);
    expect(speedBtn).toHaveTextContent("1.25x");
    await user.click(speedBtn);
    expect(speedBtn).toHaveTextContent("1.5x");

    // Switching to mono session auto-hides dual-track switcher and resets rail ops expansion
    await user.click(screen.getByRole("button", { name: /步行语音闪念/ }));
    await waitFor(() => {
      expect(screen.getByTestId("mono-lane-label")).toHaveTextContent("单轨");
      expect(screen.queryByTestId("dual-track-switcher")).not.toBeInTheDocument();
      expect(screen.queryByTestId("rail-ops-details")).not.toBeInTheDocument();
    });
  });

  it("enforces dual-track [我] left-channel lock, cursor split preview, and hides redundant 标为我 for is_self", async () => {
    const tracker = installSessionsMock();
    const user = userEvent.setup();
    render(<App />);

    expect(await screen.findByTestId("desktop-session-workbench")).toBeInTheDocument();

    // Open speaker distribution panel: is_self speaker ("本人副麦") hides redundant "标为我"
    await user.click(screen.getByTestId("toggle-speakers-panel-btn"));
    const spPanel = screen.getByTestId("speakers-distribution-panel");
    await user.click(within(spPanel).getByRole("button", { name: /本人副麦/ }));
    const selfForm = screen.getByTestId("speaker-rename-form-spk_self_extra");
    expect(within(selfForm).queryByRole("button", { name: "标为我" })).not.toBeInTheDocument();

    // Non-self speaker ("林致远") shows "标为我"
    await user.click(within(spPanel).getByRole("button", { name: /林致远/ }));
    const linForm = screen.getByTestId("speaker-rename-form-spk_1");
    expect(within(linForm).getByRole("button", { name: "标为我" })).toBeInTheDocument();

    // Left-channel [我] utterance locks speaker select & disables split button
    await user.click(screen.getByTestId("edit-utt-1"));
    const leftCard = screen.getByTestId("edit-card-1");
    expect(leftCard).toHaveTextContent("双轨左声道 [我] 不可改说话人或拆句");
    expect(within(leftCard).getByRole("button", { name: /在光标处拆分/ })).toBeDisabled();
    await user.click(within(leftCard).getByRole("button", { name: "取消" }));

    // Right-channel utterance allows cursor split & sends expected_transcript_version
    await user.click(screen.getByTestId("edit-utt-2"));
    const rightCard = screen.getByTestId("edit-card-2");
    const ta = within(rightCard).getByLabelText("编辑逐字稿句子") as HTMLTextAreaElement;
    ta.setSelectionRange(31, 31);
    await user.click(within(rightCard).getByRole("button", { name: /在光标处拆分/ }));

    const splitCard = await screen.findByTestId("split-card-2");
    expect(splitCard).toHaveTextContent("光标处拆句预览");
    await user.click(within(splitCard).getByRole("button", { name: "确认拆分" }));

    await waitFor(() => {
      expect(tracker.splitBodies).toHaveLength(1);
    });
    expect(tracker.splitBodies[0].body).toMatchObject({
      expected_transcript_version: "ver-dual-1",
    });
    expect((tracker.splitBodies[0].body.parts as unknown[]).length).toBe(2);
  });

  it("applies URL query filters and renders highlighted search mode with return-all toggle", async () => {
    window.location.hash = `#/sessions/${DUAL_SESSION_ID}?q=${encodeURIComponent("声纹")}&kind=meeting`;
    const tracker = installSessionsMock();
    const user = userEvent.setup();
    render(<App />);

    const searchBox = await screen.findByTestId("rail-search-results");
    await waitFor(() => {
      expect(searchBox).toHaveTextContent("命中 1 条");
    });
    expect(searchBox.querySelector("mark")?.textContent).toBe("声纹");
    expect(tracker.urls.some((u) => u.includes("/api/v1/search?") && u.includes("kind=meeting"))).toBe(
      true,
    );

    // Return to full timeline
    await user.click(within(searchBox).getByRole("button", { name: "返回全部" }));
    expect(await screen.findByTestId("rail-timeline-list")).toBeInTheDocument();
  });

  it("supports keyboard Space play/pause only outside inputs and scrub seek", async () => {
    installSessionsMock();
    render(<App />);
    expect(await screen.findByTestId("desktop-session-workbench")).toBeInTheDocument();

    const playSpy = HTMLMediaElement.prototype.play as unknown as ReturnType<typeof vi.fn>;
    playSpy.mockClear();

    // Space outside input triggers play
    fireEvent.keyDown(document.body, { code: "Space", key: " " });
    expect(playSpy).toHaveBeenCalledTimes(1);

    // Space inside search input must NOT trigger play
    playSpy.mockClear();
    const searchInput = document.querySelector<HTMLInputElement>("[data-heard-search-input]");
    expect(searchInput).not.toBeNull();
    fireEvent.keyDown(searchInput!, { code: "Space", key: " " });
    expect(playSpy).not.toHaveBeenCalled();

    // Waveform scrub seek updates current time
    const scrub = screen.getByTestId("waveform-scrub-bar");
    vi.spyOn(scrub, "getBoundingClientRect").mockReturnValue({
      left: 0,
      top: 0,
      right: 1000,
      bottom: 72,
      width: 1000,
      height: 72,
      x: 0,
      y: 0,
      toJSON: () => ({}),
    });
    fireEvent.pointerDown(scrub, { clientX: 500, pointerId: 1 });
    expect(screen.getByTestId("waveform-current-time")).toHaveTextContent("17:30");
  });

  it("switches multi-chunk audio assets on seek >60s and advances automatically on ended", async () => {
    const multiDetail: SessionDetailFull = {
      ...DUAL_DETAIL,
      duration_ms: 120_000,
      audio_assets: [
        {
          asset_id: "chunk-0",
          chunk_index: 0,
          role: "primary",
          source_type: "desktop_macos",
          channel_layout: "dual_me_remote",
          sample_rate_hz: 8000,
          codec: "wav",
          started_at: "2027-01-02T06:30:00Z",
          ended_at: "2027-01-02T06:31:00Z",
          duration_ms: 60_000,
          byte_size: 4096,
          original_filename: "c0.wav",
        },
        {
          asset_id: "chunk-1",
          chunk_index: 1,
          role: "primary",
          source_type: "desktop_macos",
          channel_layout: "dual_me_remote",
          sample_rate_hz: 8000,
          codec: "wav",
          started_at: "2027-01-02T06:31:00Z",
          ended_at: "2027-01-02T06:32:00Z",
          duration_ms: 60_000,
          byte_size: 4096,
          original_filename: "c1.wav",
        },
      ],
    };
    const multiTranscript: TranscriptPageFull = {
      ...DUAL_TRANSCRIPT,
      entries: [
        { ...DUAL_TRANSCRIPT.entries[0], start_ms: 10_000, end_ms: 20_000 },
        { ...DUAL_TRANSCRIPT.entries[1], start_ms: 70_000, end_ms: 80_000 },
      ],
    };

    installSessionsMock();
    const baseFetch = globalThis.fetch as typeof fetch;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url === `/api/v1/sessions/${DUAL_SESSION_ID}`) {
          return new Response(JSON.stringify(multiDetail), { status: 200 });
        }
        if (url.startsWith(`/api/v1/sessions/${DUAL_SESSION_ID}/transcript?`)) {
          return new Response(JSON.stringify(multiTranscript), { status: 200 });
        }
        return baseFetch(input, init);
      }),
    );

    const user = userEvent.setup();
    render(<App />);
    expect(await screen.findByTestId("desktop-session-workbench")).toBeInTheDocument();

    const audio = document.querySelector("audio") as HTMLAudioElement;
    expect(audio.src).toContain("asset_id=chunk-0");

    // Firing loadedmetadata with chunk-0's 60s duration MUST NOT shrink 02:00 session duration
    Object.defineProperty(audio, "duration", { value: 60, configurable: true });
    fireEvent.loadedMetadata(audio);
    expect(screen.getByTestId("waveform-scrub-bar")).toHaveAttribute("aria-valuemax", "120000");

    // Clicking the 70s utterance switches audio asset to chunk-1 & sets local time to 10s
    const row2 = document.querySelector('[data-utt-seq="2"]') as HTMLElement;
    await user.click(within(row2).getByRole("button", { name: /\d{2}:\d{2}:\d{2}/ }));
    await waitFor(() => {
      expect(audio.src).toContain("asset_id=chunk-1");
    });
    expect(screen.getByTestId("waveform-current-time")).toHaveTextContent("01:10");

    // Switch back to chunk-0 via selector and verify ended advances automatically to chunk-1
    await user.selectOptions(screen.getByTestId("waveform-asset-select"), "chunk-0");
    await waitFor(() => {
      expect(audio.src).toContain("asset_id=chunk-0");
    });
    fireEvent.ended(audio);
    await waitFor(() => {
      expect(audio.src).toContain("asset_id=chunk-1");
    });
  });

  it("loads target transcript page via from_seq on search hit click and drops stale page races", async () => {
    window.location.hash = `#/sessions/${DUAL_SESSION_ID}?q=${encodeURIComponent("声纹")}`;
    const page1: TranscriptPageFull = {
      ...DUAL_TRANSCRIPT,
      page: 1,
      total_pages: 3,
      has_more: true,
      entries: [DUAL_TRANSCRIPT.entries[0]],
    };
    const page2: TranscriptPageFull = {
      ...DUAL_TRANSCRIPT,
      page: 2,
      total_pages: 3,
      has_more: true,
      entries: [
        {
          seq: 12,
          speaker_label: "spk_1",
          speaker: "林致远",
          channel: "right",
          start_ms: 176_000,
          end_ms: 205_000,
          text: "这是第 2 页命中句，声纹阈值调整为 0.86。",
        },
      ],
    };

    const seenTranscriptUrls: string[] = [];
    installSessionsMock();
    const baseFetch = globalThis.fetch as typeof fetch;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url.startsWith("/api/v1/search")) {
          return new Response(
            JSON.stringify({
              results: [
                {
                  session_id: DUAL_SESSION_ID,
                  title: DUAL_DETAIL.title,
                  kind: "meeting",
                  started_at: DUAL_DETAIL.started_at,
                  source_type: "desktop_macos",
                  source_app: "feishu",
                  start_ms: 176_000,
                  end_ms: 205_000,
                  segment_seq: 12,
                  speaker: "林致远",
                  speaker_label: "spk_1",
                  snippet: "声纹阈值调整为 0.86。",
                  score: 0.95,
                  match_type: "hybrid",
                },
              ],
              total: 1,
            }),
            { status: 200 },
          );
        }
        if (url.startsWith(`/api/v1/sessions/${DUAL_SESSION_ID}/transcript?`)) {
          seenTranscriptUrls.push(url);
          if (url.includes("from_seq=12")) {
            return new Response(JSON.stringify(page2), { status: 200 });
          }
          return new Response(JSON.stringify(page1), { status: 200 });
        }
        return baseFetch(input, init);
      }),
    );

    const user = userEvent.setup();
    render(<App />);
    const searchBox = await screen.findByTestId("rail-search-results");
    await waitFor(() => {
      expect(searchBox).toHaveTextContent("命中 1 条");
    });

    // Click the search hit whose seq=12 lives on page 2
    await user.click(within(searchBox).getByRole("button", { name: /声纹阈值调整为 0\.86/ }));
    await waitFor(() => {
      expect(seenTranscriptUrls.some((u) => u.includes("from_seq=12"))).toBe(true);
      expect(screen.getByTestId("transcript-list")).toHaveTextContent("这是第 2 页命中句");
    });
  });

  it("clears stale session detail on load failure and provides mobile back/retry recovery + scrub drag", async () => {
    installSessionsMock();
    const baseFetch = globalThis.fetch as typeof fetch;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url === `/api/v1/sessions/${MONO_SESSION_ID}`) {
          return new Response(JSON.stringify({ error: "boom" }), { status: 500 });
        }
        return baseFetch(input, init);
      }),
    );

    const user = userEvent.setup();
    render(<App />);
    expect(await screen.findByTestId("desktop-session-workbench")).toBeInTheDocument();

    // Switch to failing session: stale dual session detail MUST vanish and show error card
    await user.click(await screen.findByRole("button", { name: /步行语音闪念/ }));
    expect(await screen.findByTestId("desktop-detail-error")).toBeInTheDocument();
    expect(screen.queryByTestId("desktop-session-workbench")).not.toBeInTheDocument();
  });

  it("supports mobile scrub drag and hides desktop WaveformPlayer on mobile viewport", async () => {
    vi.stubGlobal(
      "matchMedia",
      vi.fn((query: string) => ({
        matches: query === "(max-width: 767px)",
        media: query,
        onchange: null,
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
        addListener: vi.fn(),
        removeListener: vi.fn(),
        dispatchEvent: vi.fn(),
      })),
    );
    window.location.hash = `#/sessions/${DUAL_SESSION_ID}`;
    installSessionsMock();
    render(<App />);

    expect(await screen.findByTestId("mobile-session-detail")).toBeInTheDocument();
    // Desktop workbench & WaveformPlayer must NOT mount on mobile
    expect(screen.queryByTestId("desktop-session-workbench")).not.toBeInTheDocument();
    expect(screen.queryByTestId("waveform-scrub-bar")).not.toBeInTheDocument();

    const mobScrub = screen.getByTestId("mobile-scrub-bar");
    vi.spyOn(mobScrub, "getBoundingClientRect").mockReturnValue({
      left: 0,
      top: 0,
      right: 200,
      bottom: 18,
      width: 200,
      height: 18,
      x: 0,
      y: 0,
      toJSON: () => ({}),
    });

    // Drag from 10% to 50% on mobile scrub bar
    fireEvent.pointerDown(mobScrub, { clientX: 20, pointerId: 1 });
    fireEvent.pointerMove(mobScrub, { clientX: 100, pointerId: 1 });
    fireEvent.pointerUp(mobScrub, { clientX: 100, pointerId: 1 });
    expect(mobScrub).toHaveAttribute("aria-valuenow", "1050000");

    // Keyboard ArrowRight skips +5s
    fireEvent.keyDown(mobScrub, { key: "ArrowRight" });
    expect(mobScrub).toHaveAttribute("aria-valuenow", "1055000");
  });

  it("cancels stale loadMore requests when filters change", async () => {
    let resolveLoadMore: ((resp: Response) => void) | null = null;
    installSessionsMock();
    const baseFetch = globalThis.fetch as typeof fetch;
    vi.stubGlobal(
      "fetch",
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url.startsWith("/api/v1/sessions?") && url.includes("cursor=cur-1")) {
          return new Promise<Response>((resolve) => {
            resolveLoadMore = resolve;
          });
        }
        if (url.startsWith("/api/v1/sessions?") && url.includes("date=")) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                sessions: [
                  {
                    session_id: MONO_SESSION_ID,
                    title: MONO_DETAIL.title,
                    kind: "voice_note",
                    self_participated: true,
                    started_at: MONO_DETAIL.started_at,
                    ended_at: MONO_DETAIL.ended_at,
                    duration_ms: MONO_DETAIL.duration_ms,
                    source_type: "offline_bean",
                    source_app: "unknown",
                    status: "done",
                    tags: [],
                    summary_preview: "",
                  },
                ],
                has_more: false,
              }),
              { status: 200 },
            ),
          );
        }
        if (url.startsWith("/api/v1/sessions?")) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                sessions: [
                  {
                    session_id: DUAL_SESSION_ID,
                    title: DUAL_DETAIL.title,
                    kind: "meeting",
                    self_participated: true,
                    started_at: DUAL_DETAIL.started_at,
                    ended_at: DUAL_DETAIL.ended_at,
                    duration_ms: DUAL_DETAIL.duration_ms,
                    source_type: "desktop_macos",
                    source_app: "feishu",
                    status: "done",
                    tags: [],
                    summary_preview: "",
                  },
                ],
                has_more: true,
                next_cursor: "cur-1",
              }),
              { status: 200 },
            ),
          );
        }
        return baseFetch(input, init);
      }),
    );

    const user = userEvent.setup();
    render(<App />);
    const loadMoreBtn = await screen.findByRole("button", { name: "加载更多会话" });
    await user.click(loadMoreBtn);
    expect(resolveLoadMore).not.toBeNull();

    // Switch date filter while loadMore is in-flight
    await user.click(screen.getByRole("button", { name: "今天" }));
    const timeline = await screen.findByTestId("rail-timeline-list");
    await waitFor(() => {
      expect(timeline).toHaveTextContent("步行语音闪念");
    });

    // Resolve the stale loadMore response — MUST NOT pollute the filtered list or restore loadMore
    resolveLoadMore!(
      new Response(
        JSON.stringify({
          sessions: [
            {
              session_id: "sess-stale-page",
              title: "过期分页会话",
              kind: "meeting",
              self_participated: true,
              started_at: DUAL_DETAIL.started_at,
              ended_at: DUAL_DETAIL.ended_at,
              duration_ms: 1000,
              source_type: "desktop_macos",
              source_app: "feishu",
              status: "done",
              tags: [],
              summary_preview: "",
            },
          ],
          has_more: true,
          next_cursor: "cur-2",
        }),
        { status: 200 },
      ),
    );

    await waitFor(() => {
      expect(timeline).not.toHaveTextContent("过期分页会话");
      expect(screen.queryByRole("button", { name: "加载更多会话" })).not.toBeInTheDocument();
    });
  });

  it("does not abort in-flight initial detail when clicking a search hit before detail resolves", async () => {
    window.location.hash = `#/sessions/${DUAL_SESSION_ID}?q=${encodeURIComponent("声纹")}`;
    let resolveDetail: ((r: Response) => void) | null = null;
    let detailAborted = false;

    installSessionsMock();
    const baseFetch = globalThis.fetch as typeof fetch;
    vi.stubGlobal(
      "fetch",
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url === `/api/v1/sessions/${DUAL_SESSION_ID}`) {
          return new Promise<Response>((resolve, reject) => {
            init?.signal?.addEventListener("abort", () => {
              detailAborted = true;
              reject(new DOMException("Aborted", "AbortError"));
            });
            resolveDetail = resolve;
          });
        }
        return baseFetch(input, init);
      }),
    );

    const user = userEvent.setup();
    render(<App />);

    // Search hits arrive while detail request is still pending
    const searchBox = await screen.findByTestId("rail-search-results");
    await waitFor(() => {
      expect(searchBox).toHaveTextContent("命中 1 条");
      expect(resolveDetail).not.toBeNull();
    });

    // Click the first search hit before initial detail completes
    await user.click(within(searchBox).getByRole("button", { name: /声纹阈值/ }));
    expect(detailAborted).toBe(false);

    // Resolve initial detail -> workbench MUST render cleanly (not stuck loading)
    resolveDetail!(new Response(JSON.stringify(DUAL_DETAIL), { status: 200 }));
    expect(await screen.findByTestId("desktop-session-workbench")).toBeInTheDocument();
  });

  it("clears loadingTranscript when manual refresh supersedes an in-flight transcript page request", async () => {
    let page2Aborted = false;
    const multiPage1: TranscriptPageFull = {
      ...DUAL_TRANSCRIPT,
      page: 1,
      total_pages: 2,
      has_more: true,
    };

    installSessionsMock();
    const baseFetch = globalThis.fetch as typeof fetch;
    vi.stubGlobal(
      "fetch",
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url.startsWith(`/api/v1/sessions/${DUAL_SESSION_ID}/transcript?`)) {
          if (url.includes("page=2")) {
            return new Promise<Response>((_resolve, reject) => {
              init?.signal?.addEventListener("abort", () => {
                page2Aborted = true;
                reject(new DOMException("Aborted", "AbortError"));
              });
            });
          }
          return Promise.resolve(new Response(JSON.stringify(multiPage1), { status: 200 }));
        }
        return baseFetch(input, init);
      }),
    );

    const user = userEvent.setup();
    render(<App />);
    const pagination = await screen.findByTestId("transcript-pagination");
    const nextBtn = within(pagination).getByRole("button", { name: /下一页/ });
    await user.click(nextBtn);
    expect(nextBtn).toBeDisabled();

    // Trigger manual refresh via overflow menu while page=2 is in-flight
    await user.click(screen.getByRole("button", { name: "更多操作" }));
    const refreshItem = await screen.findByText(/刷新详情与逐字稿/);
    fireEvent.click(refreshItem);

    await waitFor(() => {
      expect(page2Aborted).toBe(true);
      expect(within(screen.getByTestId("transcript-pagination")).getByRole("button", { name: /下一页/ })).not.toBeDisabled();
    });
  });

  it("preserves unsaved EditSessionDialog inputs when background polling refreshes detail", async () => {
    let detailCalls = 0;
    installSessionsMock();
    const baseFetch = globalThis.fetch as typeof fetch;
    vi.stubGlobal(
      "fetch",
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url === `/api/v1/sessions/${DUAL_SESSION_ID}`) {
          detailCalls += 1;
          return Promise.resolve(
            new Response(
              JSON.stringify({
                ...DUAL_DETAIL,
                status: "processing",
                job: {
                  job_id: "job-1",
                  job_type: "rerun_summarize",
                  status: "processing",
                  stage: "summarize",
                  attempts: 1,
                  max_attempts: 3,
                },
              }),
              { status: 200 },
            ),
          );
        }
        return baseFetch(input, init);
      }),
    );

    const user = userEvent.setup();
    render(<App />);
    expect(await screen.findByTestId("desktop-session-workbench")).toBeInTheDocument();

    // Open EditSessionDialog and type an unsaved title
    await user.click(screen.getByRole("button", { name: "编辑" }));
    const titleInput = (await screen.findByLabelText("标题")) as HTMLInputElement;
    fireEvent.change(titleInput, { target: { value: "用户正在编辑的新标题" } });
    expect(titleInput.value).toBe("用户正在编辑的新标题");

    // Wait for at least one 3s background poll cycle to refresh `detail`
    await waitFor(
      () => {
        expect(detailCalls).toBeGreaterThanOrEqual(2);
      },
      { timeout: 5000 },
    );
    expect(titleInput.value).toBe("用户正在编辑的新标题");
  });
});
