import {
  Crosshair,
  Pause,
  Play,
  RotateCcw,
  RotateCw,
  VolumeX,
} from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Button } from "@/components/ui";
import { resolveAssetId } from "./api";
import type {
  AudioTimelineEntry,
  SessionAudioAssetFull,
  SessionDetailFull,
  TrackViewMode,
  TranscriptEntryFull,
  WaveformKeyPoint,
} from "./types";
import {
  buildUniformRulerLabels,
  formatMMSS,
  formatSpeedLabel,
  labelSpeaker,
} from "./utils";
import {
  buildFallbackWaveformPeaks,
  decodeAudioWaveformPeaks,
  renderStudioWaveformCanvas,
  shouldDecodeAudioAsset,
  type DecodedWaveformPeaks,
} from "./waveform";

export interface WaveformPlayerProps {
  detail: SessionDetailFull;
  entries: readonly TranscriptEntryFull[];
  dualTrack: boolean;
  audioUrl: string;
  timeline: readonly AudioTimelineEntry[];
  selectedAsset: SessionAudioAssetFull | null;
  onSelectAsset: (assetId: string) => void;
  playing: boolean;
  currentMs: number;
  durationMs: number;
  speed: number;
  nowSpeaker: string;
  nowClock: string;
  keyPoints: readonly WaveformKeyPoint[];
  activeKeyPointIndex: number;
  trackView: TrackViewMode;
  onTrackViewChange: (mode: TrackViewMode) => void;
  onTogglePlay: () => void;
  onSkipSeconds: (deltaSec: number) => void;
  onSeekMs: (ms: number, seq?: number | null) => void;
  onCycleSpeed: () => void;
  onLocatePlaying: () => void;
  onSelectKeyPoint: (kp: WaveformKeyPoint) => void;
}

export function WaveformPlayer({
  detail,
  entries,
  dualTrack,
  audioUrl,
  timeline,
  selectedAsset,
  onSelectAsset,
  playing,
  currentMs,
  durationMs,
  speed,
  nowSpeaker,
  nowClock,
  keyPoints,
  activeKeyPointIndex,
  trackView,
  onTrackViewChange,
  onTogglePlay,
  onSkipSeconds,
  onSeekMs,
  onCycleSpeed,
  onLocatePlaying,
  onSelectKeyPoint,
}: WaveformPlayerProps) {
  const canvasRef = useRef<HTMLCanvasElement | null>(null);
  const stageColRef = useRef<HTMLDivElement | null>(null);
  const draggingRef = useRef(false);

  const [decodedPeaks, setDecodedPeaks] = useState<DecodedWaveformPeaks | null>(null);
  const [decoding, setDecoding] = useState(false);
  const [hoverRatio, setHoverRatio] = useState<number | null>(null);
  const [resizeTick, setResizeTick] = useState(0);

  const safeDurationMs = Math.max(1, durationMs || detail.duration_ms || 1);
  const progressRatio = Math.max(0, Math.min(1, currentMs / safeDurationMs));
  const audioPlayable = !detail.audio_pruned && Boolean(audioUrl) && !selectedAsset?.audio_pruned;

  // Fallback synthetic speech envelope so waveform is immediately interactive
  // while real Web Audio PCM peaks decode asynchronously (or if decoding fails).
  const fallbackPeaks = useMemo(
    () => buildFallbackWaveformPeaks(detail.session_id, safeDurationMs, dualTrack, entries),
    [detail.session_id, safeDurationMs, dualTrack, entries],
  );

  // Decode real PCM peaks from `/api/v1/sessions/:id/audio` only for single-asset
  // recordings within the Float32 PCM memory budget (multi-asset recordings span
  // multiple files so the full-session envelope stays aligned across all chunks).
  const canDecodeRealPeaks =
    audioPlayable &&
    Boolean(audioUrl) &&
    timeline.length <= 1 &&
    shouldDecodeAudioAsset(selectedAsset, dualTrack);

  useEffect(() => {
    setDecodedPeaks(null);
    if (!canDecodeRealPeaks || !audioUrl) {
      setDecoding(false);
      return;
    }

    const controller = new AbortController();
    setDecoding(true);

    void decodeAudioWaveformPeaks(audioUrl, {
      signal: controller.signal,
      durationMs: selectedAsset?.duration_ms,
      sampleRateHz: selectedAsset?.sample_rate_hz,
      channels:
        selectedAsset?.channel_layout === "dual_me_remote" ||
        selectedAsset?.channel_layout === "stereo_mixed" ||
        dualTrack
          ? 2
          : 1,
    })
      .then((peaks) => {
        if (!controller.signal.aborted) {
          setDecodedPeaks(peaks);
          setDecoding(false);
        }
      })
      .catch(() => {
        if (!controller.signal.aborted) {
          setDecoding(false);
        }
      });

    return () => {
      controller.abort();
    };
  }, [audioUrl, canDecodeRealPeaks]);

  const anchoredKeyPoints = useMemo(
    () => keyPoints.filter((kp) => kp.ms !== null && kp.ratio !== null),
    [keyPoints],
  );

  // If the decoded buffer itself confirms mono vs stereo, honor dualTrack metadata
  // (mono sessions never display the dual-track switcher).
  const effectiveDualTrack = dualTrack && (!decodedPeaks || decodedPeaks.channels >= 2);
  const activeTrackView: TrackViewMode = effectiveDualTrack ? trackView : "dual";
  const showDualLanes = effectiveDualTrack && activeTrackView === "dual";
  const peaks = decodedPeaks ?? fallbackPeaks;

  // Keep canvas crisp on container resize.
  useEffect(() => {
    const col = stageColRef.current;
    if (!col || typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(() => setResizeTick((t) => t + 1));
    ro.observe(col);
    return () => ro.disconnect();
  }, []);

  // Render 2x Retina waveform whenever progress, hover, mode, peaks, or size updates.
  useEffect(() => {
    const canvas = canvasRef.current;
    if (!canvas) return;
    renderStudioWaveformCanvas(canvas, {
      peaks,
      dualTrack: effectiveDualTrack,
      trackView: activeTrackView,
      progressRatio,
      hoverRatio,
      keyPoints,
      activeKeyPointIndex,
      isLoading: decoding && !decodedPeaks,
    });
  }, [
    peaks,
    effectiveDualTrack,
    activeTrackView,
    progressRatio,
    hoverRatio,
    keyPoints,
    activeKeyPointIndex,
    decoding,
    decodedPeaks,
    resizeTick,
  ]);

  const computeRatioFromClientX = useCallback((clientX: number): number => {
    const col = stageColRef.current;
    if (!col) return 0;
    const rect = col.getBoundingClientRect();
    return Math.max(0, Math.min(1, (clientX - rect.left) / Math.max(1, rect.width)));
  }, []);

  const seekFromClientX = useCallback(
    (clientX: number) => {
      const ratio = computeRatioFromClientX(clientX);
      onSeekMs(Math.round(ratio * safeDurationMs));
    },
    [computeRatioFromClientX, onSeekMs, safeDurationMs],
  );

  const hoverInfo = useMemo(() => {
    if (hoverRatio === null) return null;
    const hoverMs = Math.round(hoverRatio * safeDurationMs);
    let matched: TranscriptEntryFull | null = null;
    for (const entry of entries) {
      if (hoverMs >= entry.start_ms && hoverMs <= entry.end_ms) {
        matched = entry;
        break;
      }
    }
    if (!matched && entries.length > 0) {
      for (let i = entries.length - 1; i >= 0; i -= 1) {
        if (hoverMs >= entries[i].start_ms) {
          matched = entries[i];
          break;
        }
      }
    }
    const spName = matched
      ? labelSpeaker(matched.speaker, matched.speaker_label)
      : effectiveDualTrack
        ? "双轨原声"
        : "原声";
    return {
      leftPct: Math.max(8, Math.min(92, hoverRatio * 100)),
      linePct: hoverRatio * 100,
      label: `${formatMMSS(hoverMs)} · ${spName}`,
    };
  }, [hoverRatio, safeDurationMs, entries, effectiveDualTrack]);

  const rulerLabels = useMemo(
    () => buildUniformRulerLabels(safeDurationMs, 5),
    [safeDurationMs],
  );

  if (!audioPlayable) {
    return (
      <section className="sess-d-wave-dock" aria-label="音频状态">
        <div className="sess-d-inner flex items-center justify-between gap-3 py-1 text-xs text-[var(--color-text-muted)]">
          <div className="flex items-center gap-2">
            <VolumeX size={14} className="shrink-0" aria-hidden="true" />
            <span>
              {detail.audio_pruned
                ? "原音频文件已按保留策略清理，逐字稿与 AI 纪要完整保留。"
                : "当前会话暂无可播放的音频文件。"}
            </span>
          </div>
          <span className="tabular-nums font-mono-code">{formatMMSS(safeDurationMs)}</span>
        </div>
      </section>
    );
  }

  return (
    <section className="sess-d-wave-dock" aria-label="吸顶专业音频波形播放器">
      <div className="sess-d-inner">
        {/* Top Control Row */}
        <div className="sess-d-wave-controls">
          <div className="sess-d-wave-ctrl-group">
            <button
              type="button"
              onClick={onTogglePlay}
              aria-label={playing ? "暂停播放" : "播放音频"}
              title="播放 / 暂停 (Space)"
              className="sess-play-circle"
              data-testid="waveform-play-btn"
            >
              {playing ? <Pause size={13} /> : <Play size={13} />}
            </button>
            <Button
              variant="ghost"
              size="xs"
              onClick={() => onSkipSeconds(-10)}
              className="tabular-nums h-[26px] px-2 text-xs"
              aria-label="后退 10 秒"
            >
              <RotateCcw size={12} aria-hidden="true" />
              <span>-10s</span>
            </Button>
            <Button
              variant="ghost"
              size="xs"
              onClick={() => onSkipSeconds(10)}
              className="tabular-nums h-[26px] px-2 text-xs"
              aria-label="前进 10 秒"
            >
              <span>+10s</span>
              <RotateCw size={12} aria-hidden="true" />
            </Button>
            <span className="mx-0.5 h-[15px] w-px bg-[var(--color-separator)]" aria-hidden="true" />
            <span
              className="font-mono-code tabular-nums text-[12.5px] font-semibold text-[var(--color-text)]"
              data-testid="waveform-current-time"
            >
              {formatMMSS(currentMs)}
            </span>
            <span className="font-mono-code tabular-nums text-xs text-[var(--color-text-muted)]">
              / {formatMMSS(safeDurationMs)}
            </span>
            {nowSpeaker ? (
              <span className="sess-now-pill tabular-nums" title={`${nowSpeaker} · ${nowClock}`}>
                {nowSpeaker}
                {nowClock ? ` · ${nowClock}` : ""}
              </span>
            ) : null}
          </div>

          <div className="sess-d-wave-ctrl-group">
            {/* Dual-track switcher — strictly hidden for mono sessions */}
            {effectiveDualTrack ? (
              <div
                className="sess-track-seg"
                role="group"
                aria-label="轨道波形视图"
                data-testid="dual-track-switcher"
              >
                {(
                  [
                    { id: "dual", label: "双轨" },
                    { id: "left", label: "仅我" },
                    { id: "right", label: "仅远端" },
                  ] as const
                ).map((mode) => (
                  <button
                    key={mode.id}
                    type="button"
                    aria-pressed={activeTrackView === mode.id}
                    onClick={() => onTrackViewChange(mode.id)}
                    className="sess-track-seg-btn"
                  >
                    {mode.label}
                  </button>
                ))}
              </div>
            ) : null}

            {timeline.length > 1 ? (
              <select
                aria-label="切换音频分段"
                data-testid="waveform-asset-select"
                value={resolveAssetId(selectedAsset)}
                onChange={(e) => onSelectAsset(e.target.value)}
                className="sess-field-select h-[26px] w-auto max-w-[168px] text-xs"
              >
                {timeline.map((item) => (
                  <option key={item.assetId || item.ordinal} value={item.assetId}>
                    分段 #{item.ordinal} ({formatMMSS(item.offsetMs)}–
                    {formatMMSS(item.offsetMs + item.durationMs)})
                  </option>
                ))}
              </select>
            ) : null}

            <Button
              variant="secondary"
              size="xs"
              onClick={onCycleSpeed}
              title="切换播放倍速"
              aria-label={`播放倍速 ${formatSpeedLabel(speed)}`}
              data-testid="waveform-speed-btn"
              className="tabular-nums h-[26px] px-2 text-xs"
            >
              {formatSpeedLabel(speed)}
            </Button>

            <Button
              variant="ghost"
              size="xs"
              onClick={onLocatePlaying}
              title="定位当前播放句"
              aria-label="定位当前播放句"
              className="h-[26px] w-[26px] px-0"
            >
              <Crosshair size={13} />
            </Button>
          </div>
        </div>

        {/* Key-Point Marker Rail (20px height directly above waveform) */}
        {anchoredKeyPoints.length > 0 ? (
          <div className="sess-kp-rail-row" aria-label="关键点标记轨">
            <span className="sess-kp-rail-label">关键点</span>
            <div className="sess-kp-track">
              {anchoredKeyPoints.map((kp) => {
                const leftPct = Math.max(1, Math.min(88, (kp.ratio ?? 0) * 100));
                const isActive = kp.index === activeKeyPointIndex;
                return (
                  <button
                    key={kp.num}
                    type="button"
                    data-active={isActive ? "true" : "false"}
                    data-testid={`waveform-kp-${kp.num}`}
                    style={{ left: `${leftPct.toFixed(2)}%` }}
                    onClick={() => onSelectKeyPoint(kp)}
                    className="sess-kp-flag"
                  >
                    <span className="sess-kp-flag-num tabular-nums">{kp.num}</span>
                    <span>{kp.shortLabel}</span>
                    <span className="sess-kp-tooltip tabular-nums">
                      {formatMMSS(kp.ms ?? 0)} · {kp.num} {kp.fullLabel}
                    </span>
                  </button>
                );
              })}
            </div>
          </div>
        ) : null}

        {/* Recessed Studio Waveform Stage */}
        <div className="sess-wave-stage">
          <div className="sess-wave-gutter">
            {showDualLanes ? (
              <>
                <button
                  type="button"
                  onClick={() => onTrackViewChange("left")}
                  title="点击展开「我」单轨大波形"
                  className="sess-lane-label"
                >
                  <span className="sess-spk-dot" style={{ backgroundColor: "#e5484d" }} />
                  <span>我</span>
                </button>
                <button
                  type="button"
                  onClick={() => onTrackViewChange("right")}
                  title="点击展开「远端」单轨大波形"
                  className="sess-lane-label"
                >
                  <span className="sess-spk-dot" style={{ backgroundColor: "#1f2937" }} />
                  <span>远端</span>
                </button>
              </>
            ) : effectiveDualTrack && activeTrackView === "left" ? (
              <button
                type="button"
                onClick={() => onTrackViewChange("dual")}
                title="点击恢复双轨对照"
                className="sess-lane-label"
              >
                <span className="sess-spk-dot" style={{ backgroundColor: "#e5484d" }} />
                <span>我</span>
              </button>
            ) : effectiveDualTrack && activeTrackView === "right" ? (
              <button
                type="button"
                onClick={() => onTrackViewChange("dual")}
                title="点击恢复双轨对照"
                className="sess-lane-label"
              >
                <span className="sess-spk-dot" style={{ backgroundColor: "#1f2937" }} />
                <span>远端</span>
              </button>
            ) : (
              <div className="sess-lane-label" data-static="true" data-testid="mono-lane-label">
                <span className="sess-spk-dot" style={{ backgroundColor: "#1f2937" }} />
                <span>单轨</span>
              </div>
            )}
          </div>

          <div
            ref={stageColRef}
            role="slider"
            tabIndex={0}
            aria-label="音频波形时间轴"
            aria-valuemin={0}
            aria-valuemax={safeDurationMs}
            aria-valuenow={Math.round(currentMs)}
            data-testid="waveform-scrub-bar"
            className="sess-wave-canvas-col"
            onPointerDown={(e) => {
              draggingRef.current = true;
              if (e.currentTarget.setPointerCapture) {
                try {
                  e.currentTarget.setPointerCapture(e.pointerId);
                } catch {
                  // Synthetic jsdom events may not have active pointer IDs.
                }
              }
              seekFromClientX(e.clientX);
            }}
            onPointerMove={(e) => {
              const ratio = computeRatioFromClientX(e.clientX);
              setHoverRatio(ratio);
              if (draggingRef.current) {
                onSeekMs(Math.round(ratio * safeDurationMs));
              }
            }}
            onPointerUp={(e) => {
              draggingRef.current = false;
              if (e.currentTarget.releasePointerCapture) {
                try {
                  e.currentTarget.releasePointerCapture(e.pointerId);
                } catch {
                  // Ignore release mismatch.
                }
              }
            }}
            onPointerLeave={() => {
              draggingRef.current = false;
              setHoverRatio(null);
            }}
            onKeyDown={(e) => {
              if (e.key === "ArrowLeft") {
                e.preventDefault();
                onSkipSeconds(-5);
              } else if (e.key === "ArrowRight") {
                e.preventDefault();
                onSkipSeconds(5);
              }
            }}
          >
            <canvas ref={canvasRef} className="sess-wave-canvas" />
            <div
              className="sess-wave-playhead"
              style={{ left: `${(progressRatio * 100).toFixed(2)}%` }}
            />
            {hoverInfo ? (
              <>
                <div
                  className="sess-wave-hover-line"
                  style={{ left: `${hoverInfo.linePct.toFixed(2)}%` }}
                />
                <div
                  className="sess-wave-hover-tip tabular-nums"
                  style={{ left: `${hoverInfo.leftPct.toFixed(2)}%` }}
                >
                  {hoverInfo.label}
                </div>
              </>
            ) : null}
          </div>
        </div>

        {/* Bottom Uniform Time Ruler */}
        <div className="sess-wave-ruler-row">
          <span />
          <div className="sess-wave-ruler tabular-nums">
            {rulerLabels.map((label, idx) => (
              <span key={`${label}-${idx}`}>{label}</span>
            ))}
          </div>
        </div>
      </div>
    </section>
  );
}
