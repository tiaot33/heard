import { getStoredToken } from "@/lib/api";
import type {
  SessionAudioAssetFull,
  TrackViewMode,
  TranscriptEntryFull,
  WaveformKeyPoint,
} from "./types";

export interface DecodedWaveformPeaks {
  left: Float32Array;
  right: Float32Array;
  channels: number;
  source: "decoded" | "fallback";
}

// Cap both compressed download and expanded Float32 PCM decode memory so long
// Ogg Opus / MP3 recordings (which expand 10x–30x into Float32 PCM) smoothly
// fall back to transcript-guided envelopes without spiking browser RAM.
export const MAX_DECODE_BYTES = 32 * 1024 * 1024;
export const MAX_DECODED_PCM_BYTES = 64 * 1024 * 1024;
const UNKNOWN_DURATION_MAX_RAW_BYTES = 8 * 1024 * 1024;
const DEFAULT_PEAK_BINS = 320;

export const DEFAULT_CONTEXT_SAMPLE_RATE = 48_000;

export function estimateDecodedPcmBytes(params: {
  durationMs?: number;
  sampleRateHz?: number;
  contextSampleRateHz?: number;
  channels?: number;
  codec?: string;
  byteSize?: number;
}): number {
  const durationMs = Number(params.durationMs) || 0;
  const channels = Math.max(1, Number(params.channels) || 1);
  // Web Audio `decodeAudioData` resamples low-rate inputs (e.g. 8kHz/16kHz WAV)
  // up to the hardware `AudioContext.sampleRate` (typically 48kHz).
  const decodeRate = Math.max(
    Number(params.contextSampleRateHz) > 0
      ? Number(params.contextSampleRateHz)
      : DEFAULT_CONTEXT_SAMPLE_RATE,
    Number(params.sampleRateHz) || 0,
  );
  if (durationMs > 0) {
    return Math.ceil((durationMs / 1000) * decodeRate * channels * 4);
  }
  const codec = (params.codec || "").toLowerCase();
  const isCompressed =
    codec !== "wav" && codec !== "pcm" && codec !== "";
  const byteSize = Number(params.byteSize) || 0;
  // Unknown-duration compressed audio can expand >20x; treat conservatively.
  if (isCompressed || byteSize > UNKNOWN_DURATION_MAX_RAW_BYTES || byteSize === 0) {
    return Number.POSITIVE_INFINITY;
  }
  // Low-rate 16-bit PCM WAV (e.g. 16kHz) expands up to 6x when resampled to 48kHz Float32.
  const rateScale = Math.max(
    1,
    decodeRate / Math.max(8000, Number(params.sampleRateHz) || 16_000),
  );
  return Math.ceil(byteSize * 2 * rateScale);
}

export function shouldDecodeAudioAsset(
  asset: SessionAudioAssetFull | null | undefined,
  dualTrack: boolean,
): boolean {
  if (!asset || asset.audio_pruned) return false;
  if ((asset.byte_size || 0) > MAX_DECODE_BYTES) return false;
  const channels =
    asset.channel_layout === "dual_me_remote" ||
    asset.channel_layout === "stereo_mixed" ||
    dualTrack
      ? 2
      : 1;
  const estimated = estimateDecodedPcmBytes({
    durationMs: asset.duration_ms,
    sampleRateHz: asset.sample_rate_hz,
    channels,
    codec: asset.codec,
    byteSize: asset.byte_size,
  });
  return estimated <= MAX_DECODED_PCM_BYTES;
}

function smoothPeaks(raw: Float32Array): Float32Array {
  const out = new Float32Array(raw.length);
  for (let i = 0; i < raw.length; i += 1) {
    const prev = raw[Math.max(0, i - 1)];
    const curr = raw[i];
    const next = raw[Math.min(raw.length - 1, i + 1)];
    const blurred = prev * 0.2 + curr * 0.6 + next * 0.2;
    out[i] = curr < 0.04 ? 0.035 : Math.min(0.98, curr * 0.55 + blurred * 0.45);
  }
  return out;
}

export function extractChannelPeaks(
  channelData: Float32Array,
  bins = DEFAULT_PEAK_BINS,
): Float32Array {
  const out = new Float32Array(bins);
  if (channelData.length === 0 || bins <= 0) return out;
  const blockSize = Math.max(1, Math.floor(channelData.length / bins));
  let globalMax = 0;
  for (let i = 0; i < bins; i += 1) {
    const start = i * blockSize;
    const end = i === bins - 1 ? channelData.length : Math.min(channelData.length, start + blockSize);
    let peak = 0;
    let sumSq = 0;
    const stride = Math.max(1, Math.floor((end - start) / 256));
    let count = 0;
    for (let j = start; j < end; j += stride) {
      const v = Math.abs(channelData[j]);
      if (v > peak) peak = v;
      sumSq += v * v;
      count += 1;
    }
    const rms = count > 0 ? Math.sqrt(sumSq / count) : 0;
    const blended = peak * 0.6 + rms * 0.75;
    out[i] = blended;
    if (blended > globalMax) globalMax = blended;
  }
  const norm = globalMax > 0.01 ? globalMax : 1;
  for (let i = 0; i < bins; i += 1) {
    const normalized = Math.min(1, out[i] / norm);
    // Gentle perceptual lift so natural voice dynamics read cleanly.
    out[i] = normalized < 0.03 ? 0.035 : Math.min(0.96, Math.pow(normalized, 0.78));
  }
  return smoothPeaks(out);
}

function hashSeed(seedText: string): number {
  let h = 2166136261 >>> 0;
  for (let i = 0; i < seedText.length; i += 1) {
    h ^= seedText.charCodeAt(i);
    h = Math.imul(h, 16777619) >>> 0;
  }
  return h >>> 0;
}

function createPrng(seed: number): () => number {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) | 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

/**
 * Generates a lightweight transcript-guided speech envelope when Web Audio decoding
 * is still loading, unsupported, or audio bytes exceed MAX_DECODE_BYTES.
 */
export function buildFallbackWaveformPeaks(
  sessionId: string,
  durationMs: number,
  dualTrack: boolean,
  entries: readonly TranscriptEntryFull[],
  bins = DEFAULT_PEAK_BINS,
): DecodedWaveformPeaks {
  const rng = createPrng(hashSeed(`${sessionId}:${dualTrack ? 2 : 1}`));
  const left = new Float32Array(bins).fill(0.035);
  const right = new Float32Array(bins).fill(0.035);
  const safeDur = Math.max(1, durationMs);

  const paintInterval = (target: Float32Array, startRatio: number, endRatio: number, peakMax: number) => {
    const i0 = Math.max(0, Math.floor(startRatio * bins));
    const i1 = Math.min(bins, Math.max(i0 + 2, Math.ceil(endRatio * bins)));
    let cursor = i0;
    while (cursor < i1) {
      const len = Math.min(i1 - cursor, Math.floor(7 + rng() * 12));
      if (len < 2) break;
      const phrasePeak = peakMax * (0.72 + rng() * 0.28);
      const freq = 0.45 + rng() * 0.28;
      const phase = rng() * Math.PI * 2;
      for (let k = 0; k < len; k += 1) {
        const u = k / Math.max(1, len - 1);
        const env = u < 0.16 ? 0.3 + 0.7 * (u / 0.16) : u > 0.78 ? 0.25 + 0.75 * ((1 - u) / 0.22) : 1;
        const syl = 0.46 + 0.54 * (0.5 + 0.5 * Math.sin(k * freq + phase));
        const val = Math.min(0.95, Math.max(0.16, phrasePeak * env * syl * (0.84 + rng() * 0.3)));
        if (val > target[cursor + k]) target[cursor + k] = val;
      }
      cursor += len + Math.floor(1 + rng() * 3);
    }
  };

  if (entries.length > 0) {
    for (const entry of entries) {
      const s = Math.max(0, Math.min(1, entry.start_ms / safeDur));
      const e = Math.max(s + 0.008, Math.min(1, entry.end_ms / safeDur));
      const isLeft = dualTrack && (entry.channel === "left" || entry.speaker_label === "[我]");
      paintInterval(isLeft || !dualTrack ? left : right, s, e, 0.88);
    }
  } else {
    const blocks = dualTrack ? 10 : 6;
    for (let i = 0; i < blocks; i += 1) {
      const s = i / blocks + 0.01;
      const e = (i + 0.85) / blocks;
      const target = !dualTrack || i % 2 === 0 ? left : right;
      paintInterval(target, s, e, 0.85);
    }
  }

  const smoothL = smoothPeaks(left);
  const smoothR = dualTrack ? smoothPeaks(right) : smoothL;
  return {
    left: smoothL,
    right: smoothR,
    channels: dualTrack ? 2 : 1,
    source: "fallback",
  };
}

/**
 * Fetches and decodes real PCM waveform peaks via Web Audio API with full
 * AbortController cancellation and guaranteed AudioContext teardown.
 */
export async function decodeAudioWaveformPeaks(
  url: string,
  options: {
    signal?: AbortSignal;
    bins?: number;
    maxBytes?: number;
    durationMs?: number;
    channels?: number;
    sampleRateHz?: number;
  } = {},
): Promise<DecodedWaveformPeaks | null> {
  const AudioCtx =
    typeof window !== "undefined"
      ? window.AudioContext || (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
      : undefined;
  if (!AudioCtx) return null;

  const headers = new Headers();
  const token = getStoredToken();
  if (token) headers.set("Authorization", `Bearer ${token}`);

  const resp = await fetch(url, {
    method: "GET",
    headers,
    credentials: "same-origin",
    signal: options.signal,
  });
  if (!resp.ok) return null;

  const contentLength = Number(resp.headers.get("Content-Length") || "0");
  const maxBytes = options.maxBytes ?? MAX_DECODE_BYTES;
  if (contentLength > maxBytes) return null;

  const buffer = await resp.arrayBuffer();
  if (options.signal?.aborted) return null;
  if (buffer.byteLength === 0 || buffer.byteLength > maxBytes) return null;

  const ctx = new AudioCtx();
  try {
    if (options.durationMs && options.durationMs > 0) {
      const actualEst = estimateDecodedPcmBytes({
        durationMs: options.durationMs,
        sampleRateHz: options.sampleRateHz,
        contextSampleRateHz: ctx.sampleRate || DEFAULT_CONTEXT_SAMPLE_RATE,
        channels: options.channels || 1,
      });
      if (actualEst > MAX_DECODED_PCM_BYTES) {
        return null;
      }
    }
    const audioBuffer = await ctx.decodeAudioData(buffer.slice(0));
    if (options.signal?.aborted) return null;
    const bins = options.bins ?? DEFAULT_PEAK_BINS;
    const channels = Math.max(1, audioBuffer.numberOfChannels);
    const left = extractChannelPeaks(audioBuffer.getChannelData(0), bins);
    const right =
      channels >= 2
        ? extractChannelPeaks(audioBuffer.getChannelData(1), bins)
        : left;
    return {
      left,
      right,
      channels,
      source: "decoded",
    };
  } catch {
    return null;
  } finally {
    void ctx.close().catch(() => {});
  }
}

function resampleBins(arr: Float32Array, count: number): Float32Array {
  if (arr.length === count) return arr;
  const out = new Float32Array(count);
  if (arr.length === 0) return out;
  for (let i = 0; i < count; i += 1) {
    const pos = (i / Math.max(1, count - 1)) * (arr.length - 1);
    const lo = Math.floor(pos);
    const hi = Math.min(arr.length - 1, lo + 1);
    const frac = pos - lo;
    out[i] = arr[lo] * (1 - frac) + arr[hi] * frac;
  }
  return out;
}

function drawRoundedBar(
  ctx: CanvasRenderingContext2D,
  x: number,
  y: number,
  w: number,
  h: number,
  r: number,
): void {
  const rad = Math.min(r, w * 0.5, h * 0.5);
  ctx.beginPath();
  ctx.moveTo(x + rad, y);
  ctx.lineTo(x + w - rad, y);
  ctx.quadraticCurveTo(x + w, y, x + w, y + rad);
  ctx.lineTo(x + w, y + h - rad);
  ctx.quadraticCurveTo(x + w, y + h, x + w - rad, y + h);
  ctx.lineTo(x + rad, y + h);
  ctx.quadraticCurveTo(x, y + h, x, y + h - rad);
  ctx.lineTo(x, y + rad);
  ctx.quadraticCurveTo(x, y, x + rad, y);
  ctx.closePath();
  ctx.fill();
}

export interface RenderWaveformOptions {
  peaks: DecodedWaveformPeaks;
  dualTrack: boolean;
  trackView: TrackViewMode;
  progressRatio: number;
  hoverRatio: number | null;
  keyPoints: readonly WaveformKeyPoint[];
  activeKeyPointIndex: number;
  isLoading?: boolean;
}

export function renderStudioWaveformCanvas(
  canvas: HTMLCanvasElement,
  opts: RenderWaveformOptions,
): void {
  const parent = canvas.parentElement;
  const rect = (parent || canvas).getBoundingClientRect();
  const W = Math.max(240, Math.round(rect.width || 900));
  const H = 72;
  const dpr = Math.max(2, window.devicePixelRatio || 2);

  if (canvas.width !== Math.round(W * dpr) || canvas.height !== Math.round(H * dpr)) {
    canvas.width = Math.round(W * dpr);
    canvas.height = Math.round(H * dpr);
  }

  const ctx = canvas.getContext("2d");
  if (!ctx) return;

  ctx.save();
  ctx.scale(dpr, dpr);
  ctx.clearRect(0, 0, W, H);

  const barW = 2;
  const gap = 1.5;
  const step = barW + gap;
  const padX = 8;
  const usableW = Math.max(60, W - padX * 2);
  const barCount = Math.max(80, Math.floor(usableW / step));
  const actualOffsetX = padX + (usableW - (barCount * step - gap)) * 0.5;

  const leftBars = resampleBins(opts.peaks.left, barCount);
  const rightBars = resampleBins(opts.peaks.right, barCount);

  const showDual = opts.dualTrack && opts.trackView === "dual";
  const showLeftOnly = !opts.dualTrack || opts.trackView === "left";

  if (showDual) {
    ctx.fillStyle = "rgba(15, 23, 42, 0.06)";
    ctx.fillRect(0, Math.floor(H / 2), W, 1);
  }

  // Subtle vertical dashed guides for anchored timeline key points
  for (let k = 0; k < opts.keyPoints.length; k += 1) {
    const kp = opts.keyPoints[k];
    if (kp.ratio === null) continue;
    const kx = Math.round(kp.ratio * W) + 0.5;
    const isActive = kp.index === opts.activeKeyPointIndex;
    ctx.save();
    ctx.beginPath();
    ctx.setLineDash([2, 3]);
    ctx.strokeStyle = isActive ? "rgba(229, 72, 77, 0.42)" : "rgba(15, 23, 42, 0.11)";
    ctx.lineWidth = 1;
    ctx.moveTo(kx, 0);
    ctx.lineTo(kx, H);
    ctx.stroke();
    ctx.setLineDash([]);
    ctx.fillStyle = isActive ? "#E5484D" : "#98A2B3";
    ctx.fillRect(kx - 1, 0, 2, 3);
    ctx.restore();
  }

  const playX = Math.max(0, Math.min(1, opts.progressRatio)) * W;
  const hoverX = opts.hoverRatio !== null ? Math.max(0, Math.min(1, opts.hoverRatio)) * W : null;

  const colorFor = (lane: "L" | "R", centerX: number): string => {
    if (centerX <= playX) {
      return lane === "L" ? "#E5484D" : "#1F2937";
    }
    if (hoverX !== null && centerX <= hoverX) {
      return "#98A2B3";
    }
    return opts.isLoading ? "#E2E6ED" : "#D0D5DD";
  };

  for (let i = 0; i < barCount; i += 1) {
    const x = actualOffsetX + i * step;
    const cx = x + barW * 0.5;

    if (showDual) {
      const laneH = H / 2;
      const maxAmpH = laneH - 7;
      const midTop = laneH * 0.5;
      const midBot = laneH + laneH * 0.5;

      const aL = leftBars[i];
      const hL = aL <= 0.05 ? 2 : Math.max(2.5, aL * maxAmpH);
      ctx.fillStyle = colorFor("L", cx);
      drawRoundedBar(ctx, x, midTop - hL * 0.5, barW, hL, 1);

      const aR = rightBars[i];
      const hR = aR <= 0.05 ? 2 : Math.max(2.5, aR * maxAmpH);
      ctx.fillStyle = colorFor("R", cx);
      drawRoundedBar(ctx, x, midBot - hR * 0.5, barW, hR, 1);
    } else {
      const laneTag: "L" | "R" = !opts.dualTrack ? "R" : showLeftOnly ? "L" : "R";
      const srcArr = showLeftOnly ? leftBars : rightBars;
      const maxFullH = H - 10;
      const midFull = H * 0.5;
      const a = srcArr[i];
      const h = a <= 0.05 ? 2.5 : Math.max(3, a * maxFullH);
      ctx.fillStyle = colorFor(laneTag, cx);
      drawRoundedBar(ctx, x, midFull - h * 0.5, barW, h, 1);
    }
  }

  ctx.restore();
}
