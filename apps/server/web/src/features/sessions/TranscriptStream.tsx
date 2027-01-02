import {
  ChevronLeft,
  ChevronRight,
  GitCompareArrows,
  Lock,
  Pencil,
  Play,
  Scissors,
  Users,
} from "lucide-react";
import { useEffect, useMemo, useRef, useState } from "react";
import { Badge, Button, VirtualList } from "@/components/ui";
import { notify } from "@/lib/toast";
import type { SpeakerOverview } from "@/lib/types";
import {
  assignSessionSpeaker,
  editTranscriptSegment,
  splitTranscriptSegment,
} from "./api";
import { HighlightText } from "./HighlightText";
import type {
  RawTranscriptSource,
  SessionDetailFull,
  SplitTranscriptDraft,
  TranscriptEntryFull,
} from "./types";
import {
  RESOLUTION_SOURCE_LABELS,
  collectSelectableSpeakers,
  computeInlineDiffOps,
  formatDurationReadable,
  formatUtteranceClock,
  getSpeakerToneColor,
  hasCorrectionDiff,
  hasExpandableRefinement,
  isLeftSelfChannelEntry,
  isSpeakerFixedRefinementKind,
  isSplitRefinementKind,
  labelSpeaker,
  safeSplitAtCursor,
} from "./utils";

const VIRTUALIZE_THRESHOLD = 80;

export interface TranscriptStreamProps {
  detail: SessionDetailFull;
  entries: readonly TranscriptEntryFull[];
  rawSources: Record<string, RawTranscriptSource>;
  transcriptVersion: string;
  startedAt: string;
  page: number;
  totalPages: number;
  loading: boolean;
  dualTrack: boolean;
  searchQuery: string;
  highlightSeq: number | null;
  locateNonce: number;
  showAllDiffs: boolean;
  isMobile?: boolean;
  onToggleShowAllDiffs: () => void;
  onSeekMs: (ms: number, seq?: number | null) => void;
  onChangePage: (page: number) => void;
  onMutated: () => Promise<void>;
}

function WordDiffBox({
  entry,
  rawSource,
  startedAt,
}: {
  entry: TranscriptEntryFull;
  rawSource?: RawTranscriptSource | null;
  startedAt: string;
}) {
  const isSplit = isSplitRefinementKind(entry.refinement_kind);
  const hasDiff = hasCorrectionDiff(entry);
  const speakerChanged =
    isSpeakerFixedRefinementKind(entry.refinement_kind) ||
    Boolean(rawSource && rawSource.speaker_label && rawSource.speaker_label !== entry.speaker_label);

  if (isSplit && rawSource) {
    return (
      <div className="sess-diff-box" data-testid={`diff-box-${entry.seq}`}>
        <div className="flex flex-wrap items-baseline gap-2">
          <span className="rounded bg-[var(--color-rail)] px-1.5 py-0.5 text-[11px] font-semibold text-[var(--color-text-muted)]">
            来源原始整句
          </span>
          <span className="font-mono-code tabular-nums text-[11.5px] text-[var(--color-text-muted)]">
            [{formatUtteranceClock(startedAt, rawSource.start_ms)} –{" "}
            {formatUtteranceClock(startedAt, rawSource.end_ms)}]
          </span>
          {rawSource.speaker_label !== entry.speaker_label ? (
            <span className="text-xs font-medium text-[var(--color-warn)]">
              原说话人：{labelSpeaker("", rawSource.speaker_label)} → 当前：
              {labelSpeaker(entry.speaker, entry.speaker_label)}
            </span>
          ) : null}
        </div>
        <div className="text-[var(--color-text-secondary)]">{rawSource.text}</div>
      </div>
    );
  }

  const ops = hasDiff ? computeInlineDiffOps(entry.raw_text || "", entry.text) : [];
  return (
    <div className="sess-diff-box" data-testid={`diff-box-${entry.seq}`}>
      {speakerChanged && rawSource ? (
        <div className="text-xs font-medium text-[var(--color-warn)]">
          原说话人：{labelSpeaker("", rawSource.speaker_label)} → 当前：
          {labelSpeaker(entry.speaker, entry.speaker_label)}
        </div>
      ) : null}
      {hasDiff ? (
        <>
          <div className="flex items-baseline gap-2">
            <span className="shrink-0 rounded bg-[var(--color-rail)] px-1.5 py-0.5 text-[11px] font-semibold text-[var(--color-text-muted)]">
              原文
            </span>
            <span>
              {ops.map((op, i) =>
                op.type === "equal" ? (
                  <span key={i}>{op.text}</span>
                ) : op.type === "del" ? (
                  <del key={i} className="sess-diff-del">
                    {op.text}
                  </del>
                ) : null,
              )}
            </span>
          </div>
          <div className="flex items-baseline gap-2">
            <span className="shrink-0 rounded bg-[var(--color-rail)] px-1.5 py-0.5 text-[11px] font-semibold text-[var(--color-text-muted)]">
              校对
            </span>
            <span>
              {ops.map((op, i) =>
                op.type === "equal" ? (
                  <span key={i}>{op.text}</span>
                ) : op.type === "ins" ? (
                  <ins key={i} className="sess-diff-ins">
                    {op.text}
                  </ins>
                ) : null,
              )}
            </span>
          </div>
        </>
      ) : null}
    </div>
  );
}

function SpeakerDistributionPanel({
  sessionId,
  speakers,
  onSeekMs,
  onMutated,
}: {
  sessionId: string;
  speakers: readonly SpeakerOverview[];
  onSeekMs: (ms: number) => void;
  onMutated: () => Promise<void>;
}) {
  const [editingLabel, setEditingLabel] = useState<string>("");
  const [draftName, setDraftName] = useState("");
  const [saving, setSaving] = useState(false);

  async function handleSaveName(sp: SpeakerOverview) {
    const trimmed = draftName.trim();
    if (!trimmed) {
      notify.warning("请输入说话人姓名");
      return;
    }
    setSaving(true);
    try {
      await assignSessionSpeaker(sessionId, sp.speaker_label, { display_name: trimmed });
      setEditingLabel("");
      await onMutated();
      notify.success(`已将 ${labelSpeaker("", sp.speaker_label)} 更新为「${trimmed}」`);
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "保存说话人姓名失败");
    } finally {
      setSaving(false);
    }
  }

  async function handleMarkSelf(sp: SpeakerOverview) {
    setSaving(true);
    try {
      await assignSessionSpeaker(sessionId, sp.speaker_label, {
        display_name: sp.display_name || "我",
        mark_self: true,
      });
      setEditingLabel("");
      await onMutated();
      notify.success("已将该说话人标记为本人");
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "标记本人失败");
    } finally {
      setSaving(false);
    }
  }

  return (
    <div
      className="mb-3 rounded-[var(--radius-md)] border border-[var(--color-separator)] bg-[var(--color-surface-wash)] px-3.5 py-2.5"
      data-testid="speakers-distribution-panel"
    >
      <div className="mb-2 flex items-center justify-between text-xs font-semibold text-[var(--color-text-muted)]">
        <span>说话人分布与声纹归属</span>
        <span className="tabular-nums">{speakers.length} 位</span>
      </div>
      <div className="divide-y divide-[var(--color-separator)]">
        {speakers.map((sp) => {
          const display = labelSpeaker(sp.display_name, sp.speaker_label);
          const pct = Math.round((sp.talk_ratio || 0) * 100);
          const isEditing = editingLabel === sp.speaker_label;
          const isPhysicalSelf = sp.speaker_label === "[我]";
          const resLabel = sp.resolution_source
            ? RESOLUTION_SOURCE_LABELS[sp.resolution_source]
            : "";

          return (
            <div key={sp.speaker_label} className="py-2 first:pt-0.5 last:pb-0.5">
              <div className="mb-1 flex flex-wrap items-center justify-between gap-2">
                <div className="flex min-w-0 items-center gap-1.5">
                  {isPhysicalSelf ? (
                    <span className="text-[13px] font-semibold text-[var(--color-text)]">
                      {display}
                    </span>
                  ) : (
                    <button
                      type="button"
                      onClick={() => {
                        setEditingLabel(isEditing ? "" : sp.speaker_label);
                        setDraftName(sp.display_name || "");
                      }}
                      className="inline-flex items-center gap-1 border-0 bg-transparent p-0 text-[13px] font-semibold text-[var(--color-text)] hover:underline cursor-pointer"
                    >
                      <span>{display}</span>
                      <Pencil size={11} className="text-[var(--color-text-muted)]" />
                    </button>
                  )}
                  {sp.is_self ? <Badge tone="ok">本人</Badge> : null}
                  {resLabel ? (
                    <Badge tone={sp.resolution_source === "llm" ? "warn" : "neutral"}>
                      {resLabel}
                      {sp.resolution_source === "voiceprint" && sp.confidence
                        ? ` ${sp.confidence.toFixed(2)}`
                        : ""}
                    </Badge>
                  ) : null}
                  {sp.sample_start_ms !== undefined ? (
                    <Button
                      variant="ghost"
                      size="xs"
                      onClick={() => onSeekMs(sp.sample_start_ms || 0)}
                      className="h-5 px-1.5 text-[11px]"
                    >
                      <Play size={10} />
                      <span>试听</span>
                    </Button>
                  ) : null}
                </div>
                <span className="tabular-nums text-[11.5px] text-[var(--color-text-muted)]">
                  {formatDurationReadable(sp.talk_duration_ms)} · {pct}%
                </span>
              </div>

              <div className="h-1 w-full overflow-hidden rounded-full bg-[rgba(17,19,24,0.08)]">
                <div
                  className="h-full rounded-full"
                  style={{
                    width: `${Math.max(2, Math.min(100, pct))}%`,
                    backgroundColor: sp.is_self ? "#e5484d" : "#111318",
                  }}
                />
              </div>

              {isEditing ? (
                <div
                  className="mt-2 flex flex-wrap items-center gap-1.5 rounded-[var(--radius-sm)] border border-[var(--color-border)] bg-white p-2"
                  data-testid={`speaker-rename-form-${sp.speaker_label}`}
                >
                  <input
                    type="text"
                    value={draftName}
                    onChange={(e) => setDraftName(e.target.value)}
                    placeholder="输入真实姓名"
                    aria-label="说话人真实姓名"
                    className="sess-field-input min-w-[120px] flex-1"
                  />
                  <Button
                    variant="primary"
                    size="xs"
                    disabled={saving}
                    onClick={() => void handleSaveName(sp)}
                  >
                    保存
                  </Button>
                  {/* Strictly hide redundant 「标为我」 button when already marked is_self */}
                  {!sp.is_self ? (
                    <Button
                      variant="secondary"
                      size="xs"
                      disabled={saving}
                      onClick={() => void handleMarkSelf(sp)}
                    >
                      标为我
                    </Button>
                  ) : null}
                  <Button
                    variant="ghost"
                    size="xs"
                    disabled={saving}
                    onClick={() => setEditingLabel("")}
                  >
                    取消
                  </Button>
                </div>
              ) : null}
            </div>
          );
        })}
      </div>
    </div>
  );
}

export function TranscriptStream({
  detail,
  entries,
  rawSources,
  transcriptVersion,
  startedAt,
  page,
  totalPages,
  loading,
  dualTrack,
  searchQuery,
  highlightSeq,
  locateNonce,
  showAllDiffs,
  isMobile = false,
  onToggleShowAllDiffs,
  onSeekMs,
  onChangePage,
  onMutated,
}: TranscriptStreamProps) {
  const [speakerFilter, setSpeakerFilter] = useState("");
  const [speakersOpen, setSpeakersOpen] = useState(false);
  const [diffOverrides, setDiffOverrides] = useState<Record<number, boolean>>({});
  const [editingSeq, setEditingSeq] = useState<number | null>(null);
  const [editText, setEditText] = useState("");
  const [editSpeaker, setEditSpeaker] = useState("");
  const [splitDraft, setSplitDraft] = useState<SplitTranscriptDraft | null>(null);
  const [mutating, setMutating] = useState(false);

  const editTextareaRef = useRef<HTMLTextAreaElement | null>(null);
  const rowRefs = useRef<Map<number, HTMLDivElement>>(new Map());

  // Reset inline states when switching sessions.
  useEffect(() => {
    setSpeakerFilter("");
    setSpeakersOpen(false);
    setDiffOverrides({});
    setEditingSeq(null);
    setSplitDraft(null);
  }, [detail.session_id]);

  // Clear per-row overrides when global toggle changes so user gets immediate global response.
  useEffect(() => {
    setDiffOverrides({});
  }, [showAllDiffs]);

  // Scroll smoothly to highlighted row when user triggers locate.
  useEffect(() => {
    if (locateNonce === 0 || highlightSeq === null) return;
    const node = rowRefs.current.get(highlightSeq);
    if (node && typeof node.scrollIntoView === "function") {
      node.scrollIntoView({ behavior: "smooth", block: "center" });
    }
  }, [locateNonce, highlightSeq]);

  const speakerIndexMap = useMemo(() => {
    const map = new Map<string, number>();
    let idx = 0;
    for (const sp of detail.speakers ?? []) {
      if (sp.speaker_label === "[我]" || sp.is_self) continue;
      map.set(sp.speaker_label, idx++);
    }
    for (const entry of entries) {
      if (entry.speaker_label === "[我]" || map.has(entry.speaker_label)) continue;
      map.set(entry.speaker_label, idx++);
    }
    return map;
  }, [detail.speakers, entries]);

  const selfSpeakerLabels = useMemo(() => {
    const set = new Set<string>(["[我]"]);
    for (const sp of detail.speakers ?? []) {
      if (sp.is_self) set.add(sp.speaker_label);
    }
    return set;
  }, [detail.speakers]);

  const speakerFilterOptions = useMemo(() => {
    const map = new Map<string, string>();
    for (const sp of detail.speakers ?? []) {
      map.set(sp.speaker_label, labelSpeaker(sp.display_name, sp.speaker_label));
    }
    for (const e of entries) {
      if (!map.has(e.speaker_label)) {
        map.set(e.speaker_label, labelSpeaker(e.speaker, e.speaker_label));
      }
    }
    return Array.from(map.entries());
  }, [detail.speakers, entries]);

  const filteredEntries = useMemo(() => {
    if (!speakerFilter) return entries;
    return entries.filter((e) => e.speaker_label === speakerFilter);
  }, [entries, speakerFilter]);

  function startEdit(entry: TranscriptEntryFull) {
    setSplitDraft(null);
    setEditingSeq(entry.seq);
    setEditText(entry.text);
    setEditSpeaker(entry.speaker_label);
  }

  function triggerCursorSplit(entry: TranscriptEntryFull) {
    const ta = editTextareaRef.current;
    const cursorPos = ta ? ta.selectionStart : Math.floor(editText.length / 2);
    const pair = safeSplitAtCursor(editText, cursorPos);
    if (!pair) {
      notify.warning("请先将光标定位到句子中间位置（前后两段均不能为空），再点击拆分。");
      ta?.focus();
      return;
    }
    const opts = collectSelectableSpeakers(detail, entries, entry.speaker_label);
    const curSpk = editSpeaker || entry.speaker_label;
    const other = opts.find((o) => o.label !== curSpk);
    const secondSpk = other ? other.label : "__new__";
    const anchorChars = Array.from(pair.left);
    const splitAnchor =
      editText.trim() === entry.text.trim()
        ? anchorChars.slice(Math.max(0, anchorChars.length - 12)).join("")
        : "";
    setSplitDraft({
      seq: entry.seq,
      parts: [
        { text: pair.left, speaker_label: curSpk },
        { text: pair.right, speaker_label: secondSpk },
      ],
      splitAnchor,
    });
    setEditingSeq(null);
  }

  async function handleSaveEdit(entry: TranscriptEntryFull) {
    if (mutating) return;
    const trimmed = editText.trim();
    if (!trimmed) {
      notify.warning("校对文本不能为空");
      return;
    }
    const isLeftLocked = isLeftSelfChannelEntry(detail, entries, entry);
    const textChanged = trimmed !== entry.text.trim();
    const speakerChanged =
      !isLeftLocked && Boolean(editSpeaker) && editSpeaker !== entry.speaker_label;

    if (!textChanged && !speakerChanged) {
      setEditingSeq(null);
      return;
    }

    setMutating(true);
    try {
      await editTranscriptSegment(detail.session_id, entry.seq, {
        ...(textChanged ? { corrected_text: trimmed } : {}),
        ...(speakerChanged ? { speaker_label: editSpeaker } : {}),
        ...(transcriptVersion ? { expected_transcript_version: transcriptVersion } : {}),
      });
      setEditingSeq(null);
      await onMutated();
      notify.success(
        speakerChanged
          ? "已更新说话人与逐字稿，统计与检索索引已同步刷新"
          : "已保存逐字稿校对（原始转写保持不变）",
      );
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "保存逐字稿校对失败");
    } finally {
      setMutating(false);
    }
  }

  async function handleConfirmSplit() {
    if (!splitDraft || mutating) return;
    const p0 = splitDraft.parts[0].text.trim();
    const p1 = splitDraft.parts[1].text.trim();
    if (!p0 || !p1) {
      notify.warning("拆分后的两段文本均不能为空");
      return;
    }
    setMutating(true);
    try {
      await splitTranscriptSegment(detail.session_id, splitDraft.seq, {
        parts: [
          { text: p0, speaker_label: splitDraft.parts[0].speaker_label },
          { text: p1, speaker_label: splitDraft.parts[1].speaker_label },
        ],
        ...(splitDraft.splitAnchor ? { split_anchor: splitDraft.splitAnchor } : {}),
        ...(transcriptVersion ? { expected_transcript_version: transcriptVersion } : {}),
      });
      setSplitDraft(null);
      setEditingSeq(null);
      await onMutated();
      notify.success("已拆分该句并同步更新原声时间点与说话人统计");
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "拆句失败");
    } finally {
      setMutating(false);
    }
  }

  function renderRow(entry: TranscriptEntryFull) {
    const isPlaying = highlightSeq === entry.seq;
    const q = searchQuery.trim();
    const isSearchHit = Boolean(q && entry.text.toLowerCase().includes(q.toLowerCase()));
    const rawSource = entry.source_raw_id ? rawSources[String(entry.source_raw_id)] : undefined;
    const isSplit = isSplitRefinementKind(entry.refinement_kind);
    const isSpeakerFixed = isSpeakerFixedRefinementKind(entry.refinement_kind);
    const hasDiff = hasCorrectionDiff(entry);
    const expandable = hasExpandableRefinement(entry, rawSource);
    const diffOpen =
      expandable &&
      (Object.prototype.hasOwnProperty.call(diffOverrides, entry.seq)
        ? diffOverrides[entry.seq]
        : showAllDiffs);

    const isEditing = editingSeq === entry.seq;
    const isSplitting = splitDraft?.seq === entry.seq;
    const isLeftLocked = isLeftSelfChannelEntry(detail, entries, entry);
    const selectableSpeakers = collectSelectableSpeakers(detail, entries, entry.speaker_label);
    const spDisplay = labelSpeaker(entry.speaker, entry.speaker_label);
    const dotColor = getSpeakerToneColor(
      entry.speaker_label,
      speakerIndexMap,
      selfSpeakerLabels.has(entry.speaker_label),
    );
    const clock = formatUtteranceClock(startedAt, entry.start_ms, entry.start_at);
    const segDurMs = (entry.end_ms || 0) - (entry.start_ms || 0);

    const toggleRowDiff = () => {
      setDiffOverrides((prev) => ({ ...prev, [entry.seq]: !diffOpen }));
    };

    const badges = (
      <>
        {isSplit ? (
          <button
            type="button"
            onClick={toggleRowDiff}
            aria-expanded={diffOpen}
            className="inline-flex h-5 items-center rounded border border-transparent bg-[var(--color-rail)] px-1.5 text-[11px] font-medium text-[var(--color-text-secondary)] hover:brightness-95 cursor-pointer"
          >
            精校拆分
          </button>
        ) : null}
        {isSpeakerFixed ? (
          <button
            type="button"
            onClick={toggleRowDiff}
            aria-expanded={diffOpen}
            className="inline-flex h-5 items-center rounded border border-[var(--color-warn-border)] bg-[var(--color-warn-bg)] px-1.5 text-[11px] font-medium text-[var(--color-warn)] hover:brightness-95 cursor-pointer"
          >
            已改说话人
          </button>
        ) : null}
        {!isSplit && hasDiff ? (
          <button
            type="button"
            onClick={toggleRowDiff}
            aria-expanded={diffOpen}
            className="inline-flex h-5 items-center rounded border border-[var(--color-ok-border)] bg-[var(--color-ok-bg)] px-1.5 text-[11px] font-medium text-[var(--color-ok)] hover:brightness-95 cursor-pointer"
          >
            已校对
          </button>
        ) : null}
      </>
    );

    let bodyContent: React.ReactNode;
    if (isSplitting && splitDraft) {
      bodyContent = (
        <div className="sess-inline-edit-card" data-testid={`split-card-${entry.seq}`}>
          <div className="flex flex-wrap items-center justify-between gap-2 text-xs">
            <strong className="inline-flex items-center gap-1.5 text-[var(--color-text)]">
              <Scissors size={13} aria-hidden="true" />
              <span>光标处拆句预览（两段可分别指定说话人）</span>
            </strong>
            <Badge tone="neutral">原声时间点自动重算</Badge>
          </div>
          <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
            {splitDraft.parts.map((part, idx) => (
              <div
                key={idx}
                className="flex flex-col gap-1.5 rounded-[var(--radius-sm)] border border-[var(--color-separator)] bg-[var(--color-surface-wash)] p-2"
              >
                <div className="flex items-center gap-2 text-xs text-[var(--color-text-secondary)]">
                  <span className="shrink-0">第 {idx + 1} 句</span>
                  <select
                    aria-label={`第 ${idx + 1} 句说话人`}
                    value={part.speaker_label}
                    onChange={(e) => {
                      const nextVal = e.target.value;
                      setSplitDraft((prev) => {
                        if (!prev) return prev;
                        const nextParts: [typeof prev.parts[0], typeof prev.parts[1]] = [
                          { ...prev.parts[0] },
                          { ...prev.parts[1] },
                        ];
                        nextParts[idx] = { ...nextParts[idx], speaker_label: nextVal };
                        return { ...prev, parts: nextParts };
                      });
                    }}
                    className="sess-field-select h-[26px] flex-1 text-xs"
                  >
                    {selectableSpeakers.map((opt) => (
                      <option key={opt.label} value={opt.label}>
                        {opt.text}
                      </option>
                    ))}
                    <option value="__new__">+ 新建说话人（自动分配）</option>
                  </select>
                </div>
                <textarea
                  aria-label={`第 ${idx + 1} 句内容`}
                  value={part.text}
                  onChange={(e) => {
                    const nextVal = e.target.value;
                    setSplitDraft((prev) => {
                      if (!prev) return prev;
                      const nextParts: [typeof prev.parts[0], typeof prev.parts[1]] = [
                        { ...prev.parts[0] },
                        { ...prev.parts[1] },
                      ];
                      nextParts[idx] = { ...nextParts[idx], text: nextVal };
                      return { ...prev, parts: nextParts };
                    });
                  }}
                  className="sess-edit-textarea min-h-[48px] text-[12.5px]"
                />
              </div>
            ))}
          </div>
          <div className="flex flex-wrap items-center justify-end gap-1.5">
            <Button
              variant="ghost"
              size="xs"
              disabled={mutating}
              onClick={() => {
                setSplitDraft(null);
                setEditingSeq(null);
              }}
            >
              取消
            </Button>
            <Button
              variant="secondary"
              size="xs"
              disabled={mutating}
              onClick={() => {
                setSplitDraft(null);
                setEditingSeq(entry.seq);
              }}
            >
              返回单句编辑
            </Button>
            <Button
              variant="primary"
              size="xs"
              disabled={mutating}
              onClick={() => void handleConfirmSplit()}
            >
              确认拆分
            </Button>
          </div>
        </div>
      );
    } else if (isEditing) {
      bodyContent = (
        <div className="sess-inline-edit-card" data-testid={`edit-card-${entry.seq}`}>
          <div className="flex flex-wrap items-center gap-2 text-xs text-[var(--color-text-secondary)]">
            <span>说话人：</span>
            {isLeftLocked ? (
              <>
                <select
                  aria-label="说话人选择（已锁定）"
                  disabled
                  value="[我]"
                  className="sess-field-select h-[28px] w-[160px] bg-[var(--color-rail)] opacity-75"
                >
                  <option value="[我]">[我]（左声道锁定）</option>
                </select>
                <span className="inline-flex items-center gap-1 rounded border border-[var(--color-warn-border)] bg-[var(--color-warn-bg)] px-2 py-0.5 text-[11.5px] text-[var(--color-warn)]">
                  <Lock size={11} aria-hidden="true" />
                  <span>双轨左声道 [我] 不可改说话人或拆句</span>
                </span>
              </>
            ) : (
              <>
                <select
                  aria-label="选择说话人"
                  value={editSpeaker}
                  onChange={(e) => setEditSpeaker(e.target.value)}
                  className="sess-field-select h-[28px] w-[196px]"
                >
                  {selectableSpeakers.map((opt) => (
                    <option key={opt.label} value={opt.label}>
                      {opt.text}
                    </option>
                  ))}
                  <option value="__new__">+ 新建说话人（自动分配）</option>
                </select>
                {!dualTrack ? (
                  <span className="text-[11.5px] text-[var(--color-text-muted)]">
                    单轨已隐藏 [我] 物理轨
                  </span>
                ) : null}
              </>
            )}
          </div>
          <textarea
            ref={editTextareaRef}
            aria-label="编辑逐字稿句子"
            value={editText}
            onChange={(e) => setEditText(e.target.value)}
            className="sess-edit-textarea"
          />
          <div className="flex flex-wrap items-center justify-between gap-2">
            <Button
              variant="secondary"
              size="xs"
              disabled={isLeftLocked || segDurMs < 2 || mutating}
              title={
                isLeftLocked
                  ? "双轨左声道 [我] 禁止拆句"
                  : segDurMs < 2
                    ? "该句时长过短，无法拆分"
                    : "将光标放到句子中间后点击拆分"
              }
              onClick={() => triggerCursorSplit(entry)}
            >
              <Scissors size={12} aria-hidden="true" />
              <span>在光标处拆分</span>
            </Button>
            <div className="flex items-center gap-1.5">
              <Button
                variant="ghost"
                size="xs"
                disabled={mutating}
                onClick={() => setEditingSeq(null)}
              >
                取消
              </Button>
              <Button
                variant="primary"
                size="xs"
                disabled={mutating}
                onClick={() => void handleSaveEdit(entry)}
              >
                保存校对
              </Button>
            </div>
          </div>
        </div>
      );
    } else {
      bodyContent = (
        <div className="flex items-start justify-between gap-2.5">
          <div className="min-w-0 flex-1 break-words text-[14.5px] leading-[1.72] text-[var(--color-text)]">
            <HighlightText text={entry.text} query={q} />
            {isSplit || isSpeakerFixed || hasDiff ? (
              <span className="ml-1.5 inline-flex flex-wrap items-center gap-1 align-middle">
                {badges}
              </span>
            ) : null}
          </div>
          {!entry.is_truncated_part ? (
            <button
              type="button"
              onClick={() => startEdit(entry)}
              data-testid={`edit-utt-${entry.seq}`}
              className="sess-utt-edit-btn"
            >
              纠错
            </button>
          ) : null}
        </div>
      );
    }

    if (isMobile) {
      return (
        <div
          key={`${entry.seq}-${entry.start_ms}`}
          ref={(el) => {
            if (el) rowRefs.current.set(entry.seq, el);
            else rowRefs.current.delete(entry.seq);
          }}
          data-playing={isPlaying ? "true" : "false"}
          className="sess-mob-utt-row"
        >
          <div className="mb-1 flex flex-wrap items-center gap-1.5">
            <button
              type="button"
              data-playing={isPlaying ? "true" : "false"}
              onClick={() => onSeekMs(entry.start_ms, entry.seq)}
              className="sess-ts-btn tabular-nums px-1.5 py-0.5"
            >
              {clock}
            </button>
            <span className="sess-spk-dot" style={{ backgroundColor: dotColor }} />
            <span className="text-[13px] font-semibold text-[var(--color-text)]">
              {spDisplay}
            </span>
          </div>
          {bodyContent}
          {diffOpen ? (
            <WordDiffBox entry={entry} rawSource={rawSource} startedAt={startedAt} />
          ) : null}
        </div>
      );
    }

    return (
      <div
        key={`${entry.seq}-${entry.start_ms}`}
        ref={(el) => {
          if (el) rowRefs.current.set(entry.seq, el);
          else rowRefs.current.delete(entry.seq);
        }}
        data-utt-seq={entry.seq}
        data-playing={isPlaying ? "true" : "false"}
        data-search-hit={isSearchHit ? "true" : "false"}
        className="sess-d-utt-row"
      >
        <div className="flex min-w-0 items-center gap-2 self-start pt-0.5">
          <button
            type="button"
            data-playing={isPlaying ? "true" : "false"}
            onClick={() => onSeekMs(entry.start_ms, entry.seq)}
            title="点击立即从该句播放"
            className="sess-ts-btn tabular-nums"
          >
            {clock}
          </button>
          <span
            className="inline-flex min-w-0 items-center gap-1.5 truncate text-[13px] font-semibold text-[var(--color-text)]"
            title={spDisplay}
          >
            <span className="sess-spk-dot" style={{ backgroundColor: dotColor }} />
            <span className="truncate">{spDisplay}</span>
          </span>
        </div>
        <div className="min-w-0">
          {bodyContent}
          {diffOpen ? (
            <WordDiffBox entry={entry} rawSource={rawSource} startedAt={startedAt} />
          ) : null}
        </div>
      </div>
    );
  }

  const shouldVirtualize =
    !isMobile &&
    filteredEntries.length > VIRTUALIZE_THRESHOLD &&
    editingSeq === null &&
    splitDraft === null;

  return (
    <section aria-label="逐字稿">
      {/* Toolbar */}
      <div className="mb-1 flex flex-wrap items-center justify-between gap-2 border-b border-[var(--color-separator)] pb-2">
        <div className="flex items-center gap-2.5">
          <span className="text-[13px] font-semibold text-[var(--color-text)]">逐字稿</span>
          <span className="tabular-nums text-xs text-[var(--color-text-muted)]">
            共 {filteredEntries.length} 句{!isMobile ? " · 点击时间戳即时回听" : ""}
          </span>
        </div>

        <div className="flex flex-wrap items-center gap-1.5">
          {speakerFilterOptions.length > 1 ? (
            <select
              aria-label="按说话人筛选逐字稿"
              value={speakerFilter}
              onChange={(e) => setSpeakerFilter(e.target.value)}
              className="sess-field-select h-[26px] w-auto text-xs"
            >
              <option value="">全部说话人</option>
              {speakerFilterOptions.map(([lbl, name]) => (
                <option key={lbl} value={lbl}>
                  {name}
                </option>
              ))}
            </select>
          ) : null}

          {(detail.speakers?.length ?? 0) > 0 ? (
            <Button
              variant="ghost"
              size="xs"
              aria-expanded={speakersOpen}
              onClick={() => setSpeakersOpen((v) => !v)}
              className="h-[26px] px-2 text-xs"
              data-testid="toggle-speakers-panel-btn"
            >
              <Users size={12} aria-hidden="true" />
              <span>说话人 ({detail.speakers.length})</span>
            </Button>
          ) : null}

          <Button
            variant="ghost"
            size="xs"
            aria-pressed={showAllDiffs}
            onClick={onToggleShowAllDiffs}
            data-testid="toolbar-toggle-diffs-btn"
            className={
              showAllDiffs
                ? "h-[26px] bg-[var(--color-accent-soft)] px-2 text-xs font-semibold text-[var(--color-text)]"
                : "h-[26px] px-2 text-xs"
            }
          >
            <GitCompareArrows size={13} aria-hidden="true" />
            <span>{showAllDiffs ? "隐藏校对原文" : "显示校对原文"}</span>
          </Button>
        </div>
      </div>

      {speakersOpen && (detail.speakers?.length ?? 0) > 0 ? (
        <SpeakerDistributionPanel
          sessionId={detail.session_id}
          speakers={detail.speakers}
          onSeekMs={(ms) => onSeekMs(ms)}
          onMutated={onMutated}
        />
      ) : null}

      {loading && entries.length === 0 ? (
        <div className="py-10 text-center text-sm text-[var(--color-text-muted)]">
          正在加载逐字稿…
        </div>
      ) : filteredEntries.length === 0 ? (
        <div className="py-10 text-center text-sm text-[var(--color-text-muted)]">
          {entries.length === 0 ? "当前会话暂无逐字稿内容" : "该说话人在此页暂无发言"}
        </div>
      ) : shouldVirtualize ? (
        <VirtualList
          items={filteredEntries}
          estimateSize={56}
          getItemKey={(item, idx) => `${item.seq}-${item.start_ms}-${idx}`}
          renderItem={(item) => renderRow(item)}
          className="h-[62vh]"
          aria-label="虚拟滚动逐字稿列表"
        />
      ) : (
        <div className="flex flex-col gap-0.5" data-testid="transcript-list">
          {filteredEntries.map((entry) => renderRow(entry))}
        </div>
      )}

      {/* Strictly hide pagination bar when totalPages <= 1 */}
      {totalPages > 1 ? (
        <div
          className="mt-4 flex items-center justify-between border-t border-[var(--color-separator)] pt-3"
          data-testid="transcript-pagination"
        >
          <Button
            variant="secondary"
            size="xs"
            disabled={page <= 1 || loading}
            onClick={() => onChangePage(page - 1)}
          >
            <ChevronLeft size={13} aria-hidden="true" />
            <span>上一页</span>
          </Button>
          <span className="tabular-nums text-xs text-[var(--color-text-muted)]">
            第 {page} / {totalPages} 页
          </span>
          <Button
            variant="secondary"
            size="xs"
            disabled={page >= totalPages || loading}
            onClick={() => onChangePage(page + 1)}
          >
            <span>下一页</span>
            <ChevronRight size={13} aria-hidden="true" />
          </Button>
        </div>
      ) : null}
    </section>
  );
}
