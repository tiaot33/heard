import {
  AudioWaveform,
  ChevronRight,
  ExternalLink,
  GitMerge,
  Pause,
  Pencil,
  Play,
  Search,
  Tag,
  Trash2,
  Users,
} from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import { useRegisterRailSlot, useShell } from "@/app/shell-context";
import { Badge, Button, ConfirmDialog, Dialog } from "@/components/ui";
import { listHotwords } from "@/lib/api";
import { cn } from "@/lib/cn";
import { useRouter } from "@/lib/router";
import { notify } from "@/lib/toast";
import type { SpeakerDirectoryItem } from "@/lib/types";
import {
  extractUniqueSessionsFromEmbeddings,
  filterClusters,
  filterSpeakersDirectory,
  formatClipRangeMs,
  formatClusterSources,
  formatShortDate,
  formatSourceBreakdown,
  formatSpeechSeconds,
  getSourceTypeLabel,
  getSpeakerInitial,
} from "./speakerModel";
import {
  assignClusterSpeaker,
  deleteVoiceprintSample,
  fetchSessionAudioPreviewBlob,
  fetchSpeakerEmbeddings,
  fetchSpeakersDirectory,
  fetchVoiceprintClustersDetailed,
  fetchVoiceprintStatus,
  mergeDuplicateSpeaker,
  updateSpeakerProfile,
  type ClusterMemberRecord,
  type SpeakerEmbeddingRecord,
  type VoiceprintClusterRecord,
  type VoiceprintClustersResponse,
  type VoiceprintStatusResponse,
} from "./speakersApi";
import "./speakers.css";

type DirectoryTab = "people" | "clusters";

function useIsDesktop(): boolean {
  const [isDesktop, setIsDesktop] = useState<boolean>(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") {
      return true;
    }
    return window.matchMedia("(min-width: 768px)").matches;
  });

  useEffect(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") {
      return;
    }
    const mq = window.matchMedia("(min-width: 768px)");
    const onChange = (e: MediaQueryListEvent) => setIsDesktop(e.matches);
    setIsDesktop(mq.matches);
    mq.addEventListener("change", onChange);
    return () => mq.removeEventListener("change", onChange);
  }, []);

  return isDesktop;
}

/**
 * Issue #132 — Speakers & Voiceprint Directory (Option B: Master-Detail Split on Desktop,
 * Search + Unmatched Cluster Card + Clean Profile Cards on 390px Mobile).
 * Registers a focused `"people"` rail slot so speakers are never duplicated in the left sidebar.
 */
export function SpeakersPage() {
  const { state, navigate } = useRouter();
  const { refreshPendingDraftsCount } = useShell();
  const isDesktop = useIsDesktop();

  const [speakers, setSpeakers] = useState<SpeakerDirectoryItem[]>([]);
  const [clustersData, setClustersData] = useState<VoiceprintClustersResponse | null>(null);
  const [vpStatus, setVpStatus] = useState<VoiceprintStatusResponse | null>(null);
  const [hotwordsCount, setHotwordsCount] = useState(0);
  const [loading, setLoading] = useState(true);

  const [dirTab, setDirTab] = useState<DirectoryTab>(() =>
    state.query.tab === "clusters" ? "clusters" : "people",
  );
  const [searchQuery, setSearchQuery] = useState("");
  const [activeSpeakerId, setActiveSpeakerId] = useState<string>(state.query.id ?? "");
  const [activeClusterId, setActiveClusterId] = useState<string>("");

  // Embeddings cache per speaker
  const [embeddingsBySpeaker, setEmbeddingsBySpeaker] = useState<
    Record<string, SpeakerEmbeddingRecord[]>
  >({});
  const [loadingEmbeddingsFor, setLoadingEmbeddingsFor] = useState<string | null>(null);
  const [mobileExpandedSamples, setMobileExpandedSamples] = useState<Set<string>>(() => new Set());

  // Cluster clip preview cycling & bind form state
  const [clusterClipIdx, setClusterClipIdx] = useState<Record<string, number>>({});
  const [bindExistingId, setBindExistingId] = useState("");
  const [bindNameInput, setBindNameInput] = useState("");
  const [mobileClusterBind, setMobileClusterBind] = useState<
    Record<string, { existingId: string; name: string }>
  >({});
  const [bindSubmitting, setBindSubmitting] = useState(false);

  // Dialog states
  const [editTarget, setEditTarget] = useState<SpeakerDirectoryItem | null>(null);
  const [editName, setEditName] = useState("");
  const [editNotes, setEditNotes] = useState("");
  const [editSaving, setEditSaving] = useState(false);

  const [mergeTarget, setMergeTarget] = useState<SpeakerDirectoryItem | null>(null);
  const [mergeSourceId, setMergeSourceId] = useState("");
  const [mergeSaving, setMergeSaving] = useState(false);

  const [deleteSampleTarget, setDeleteSampleTarget] = useState<{
    speakerId: string;
    sample: SpeakerEmbeddingRecord;
  } | null>(null);

  // Shared single-track audio playback for sample & cluster previews
  const [playingAudioKey, setPlayingAudioKey] = useState<string | null>(null);
  const [loadingAudioKey, setLoadingAudioKey] = useState<string | null>(null);
  const audioRef = useRef<HTMLAudioElement | null>(null);
  const blobUrlRef = useRef<string | null>(null);
  const audioSeqRef = useRef(0);

  const stopAudio = useCallback(() => {
    audioSeqRef.current += 1;
    if (audioRef.current) {
      try {
        audioRef.current.pause();
        audioRef.current.removeAttribute("src");
        audioRef.current.load();
      } catch {
        // Ignore cleanup errors.
      }
    }
    if (blobUrlRef.current) {
      try {
        URL.revokeObjectURL(blobUrlRef.current);
      } catch {
        // Ignore revoke errors.
      }
      blobUrlRef.current = null;
    }
    setPlayingAudioKey(null);
    setLoadingAudioKey(null);
  }, []);

  useEffect(() => () => stopAudio(), [stopAudio]);

  // Sync URL query params (`?id=...` or `?tab=clusters`)
  useEffect(() => {
    if (state.query.id) {
      setDirTab("people");
      setActiveSpeakerId(state.query.id);
    } else if (state.query.tab === "clusters") {
      setDirTab("clusters");
    }
  }, [state.query.id, state.query.tab]);

  const loadDirectoryData = useCallback(async () => {
    try {
      const [spkRes, clRes, stRes, hwRes] = await Promise.allSettled([
        fetchSpeakersDirectory(),
        fetchVoiceprintClustersDetailed(),
        fetchVoiceprintStatus(),
        listHotwords(),
      ]);
      if (spkRes.status === "fulfilled") {
        setSpeakers(spkRes.value);
      }
      if (clRes.status === "fulfilled") {
        setClustersData(clRes.value);
      }
      if (stRes.status === "fulfilled") {
        setVpStatus(stRes.value);
      }
      if (hwRes.status === "fulfilled") {
        setHotwordsCount(hwRes.value.hotwords?.length ?? 0);
      }
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "加载说话人目录失败");
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void loadDirectoryData();
  }, [loadDirectoryData]);

  const loadEmbeddingsForSpeaker = useCallback(async (speakerId: string) => {
    if (!speakerId) return;
    setLoadingEmbeddingsFor(speakerId);
    try {
      const list = await fetchSpeakerEmbeddings(speakerId);
      setEmbeddingsBySpeaker((prev) => ({ ...prev, [speakerId]: list }));
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "加载声纹样本失败");
    } finally {
      setLoadingEmbeddingsFor((cur) => (cur === speakerId ? null : cur));
    }
  }, []);

  const filteredSpeakers = useMemo(
    () => filterSpeakersDirectory(speakers, searchQuery),
    [speakers, searchQuery],
  );
  const allClusters = useMemo(() => clustersData?.clusters ?? [], [clustersData]);
  const filteredClusters = useMemo(
    () => filterClusters(allClusters, searchQuery),
    [allClusters, searchQuery],
  );

  const activeSpeaker = useMemo(() => {
    return (
      filteredSpeakers.find((s) => s.speaker_id === activeSpeakerId) ??
      filteredSpeakers[0] ??
      null
    );
  }, [filteredSpeakers, activeSpeakerId]);

  const activeCluster = useMemo(() => {
    return (
      filteredClusters.find((c) => c.cluster_id === activeClusterId) ??
      filteredClusters[0] ??
      null
    );
  }, [filteredClusters, activeClusterId]);

  useEffect(() => {
    if (activeSpeaker && activeSpeaker.speaker_id !== activeSpeakerId) {
      setActiveSpeakerId(activeSpeaker.speaker_id);
    }
  }, [activeSpeaker, activeSpeakerId]);

  useEffect(() => {
    if (activeCluster && activeCluster.cluster_id !== activeClusterId) {
      setActiveClusterId(activeCluster.cluster_id);
    }
  }, [activeCluster, activeClusterId]);

  // Reset cluster bind form inputs when switching clusters
  useEffect(() => {
    setBindExistingId("");
    setBindNameInput("");
  }, [activeCluster?.cluster_id]);

  // Auto-load embeddings for desktop active speaker
  useEffect(() => {
    if (!isDesktop || dirTab !== "people" || !activeSpeaker) return;
    if (embeddingsBySpeaker[activeSpeaker.speaker_id] !== undefined) return;
    void loadEmbeddingsForSpeaker(activeSpeaker.speaker_id);
  }, [activeSpeaker, dirTab, embeddingsBySpeaker, isDesktop, loadEmbeddingsForSpeaker]);

  // Register focused `"people"` rail slot — avoids duplicating the speaker list in global sidebar!
  const totalVerifiedSamples = useMemo(
    () => speakers.reduce((acc, s) => acc + (Number(s.verified_embedding_count) || 0), 0),
    [speakers],
  );
  const modelIdLabel =
    vpStatus?.model_id || clustersData?.model_id || "wespeaker-cnceleb-resnet34-lm-v1";
  const multiClusterCount = clustersData?.multi_session_clusters ?? allClusters.length;

  const peopleRailSlot = useMemo(
    () => (
      <div>
        <button
          type="button"
          data-active={dirTab === "clusters" ? "true" : "false"}
          onClick={() => setDirTab("clusters")}
          className="heard-rail-shortcut"
        >
          <span className="inline-flex items-center gap-2">
            <Users size={15} />
            <span>未归属声纹簇</span>
          </span>
          <span
            className={cn(
              "tabular-nums rounded-full px-1.5 py-0.5 text-[11px]",
              allClusters.length > 0
                ? "bg-[var(--color-live-soft)] font-semibold text-[var(--color-live)]"
                : "bg-[var(--color-surface-subtle)] text-[var(--color-text-secondary)]",
            )}
          >
            {allClusters.length}
          </span>
        </button>

        <button
          type="button"
          data-active="false"
          onClick={() => void navigate({ route: "hotwords" })}
          className="heard-rail-shortcut"
        >
          <span className="inline-flex items-center gap-2">
            <Tag size={15} />
            <span>热词表</span>
          </span>
          <span className="tabular-nums rounded-full bg-[var(--color-surface-subtle)] px-1.5 py-0.5 text-[11px] text-[var(--color-text-secondary)]">
            {hotwordsCount}
          </span>
        </button>

        <div className="speakers-rail-status" data-testid="speakers-rail-summary">
          <div className="mb-1 text-[11.5px] font-semibold text-[var(--color-text)]">
            {clustersData?.enabled === false ? "跨场声纹未启用" : "声纹引擎已就绪"}
          </div>
          <div className="tabular-nums text-xs leading-relaxed text-[var(--color-text-muted)]">
            已建档 {speakers.length} 位人物 · 共 {totalVerifiedSamples} 条已确认样本
            {multiClusterCount > 0 ? ` · ${multiClusterCount} 个高频未归属簇` : ""}
          </div>
          <div className="font-mono-code mt-1.5 truncate text-[10.5px] text-[var(--color-text-muted)]">
            {modelIdLabel}
          </div>
        </div>
      </div>
    ),
    [
      allClusters.length,
      clustersData?.enabled,
      dirTab,
      hotwordsCount,
      modelIdLabel,
      multiClusterCount,
      navigate,
      speakers.length,
      totalVerifiedSamples,
    ],
  );

  useRegisterRailSlot("people", peopleRailSlot);

  const handleTogglePlayClip = useCallback(
    async (
      key: string,
      sessionId: string,
      startMs: number,
      endMs: number,
      speakerLabel?: string,
    ) => {
      if (playingAudioKey === key) {
        stopAudio();
        return;
      }
      stopAudio();
      const seq = ++audioSeqRef.current;
      setLoadingAudioKey(key);
      try {
        const blob = await fetchSessionAudioPreviewBlob(
          sessionId,
          startMs,
          endMs,
          speakerLabel,
        );
        if (seq !== audioSeqRef.current) return;
        if (typeof URL === "undefined" || typeof URL.createObjectURL !== "function") {
          setLoadingAudioKey(null);
          notify.warning("当前浏览器环境不支持内联音频试听。");
          return;
        }
        const blobUrl = URL.createObjectURL(blob);
        blobUrlRef.current = blobUrl;
        if (!audioRef.current) {
          audioRef.current = new Audio();
        }
        const audio = audioRef.current;
        audio.onended = () => {
          if (seq === audioSeqRef.current) setPlayingAudioKey(null);
        };
        audio.onerror = () => {
          if (seq === audioSeqRef.current) {
            setPlayingAudioKey(null);
            notify.error("试听音频播放失败。");
          }
        };
        audio.src = blobUrl;
        setLoadingAudioKey(null);
        setPlayingAudioKey(key);
        const p = audio.play();
        if (p && typeof p.catch === "function") p.catch(() => {});
      } catch (err) {
        if (seq !== audioSeqRef.current) return;
        setLoadingAudioKey(null);
        notify.error(err instanceof Error ? err.message : "加载音频片段失败");
      }
    },
    [playingAudioKey, stopAudio],
  );

  const openEditDialog = useCallback((sp: SpeakerDirectoryItem) => {
    setEditTarget(sp);
    setEditName(sp.display_name || "");
    setEditNotes(sp.notes || "");
  }, []);

  const handleSaveEdit = useCallback(
    async (e: FormEvent) => {
      e.preventDefault();
      if (!editTarget || editSaving) return;
      const trimmedName = editName.trim();
      if (!trimmedName) {
        notify.warning("人物姓名不能为空");
        return;
      }
      setEditSaving(true);
      try {
        await updateSpeakerProfile(editTarget.speaker_id, {
          display_name: trimmedName,
          notes: editNotes.trim(),
        });
        setEditTarget(null);
        notify.success(`已更新说话人「${trimmedName}」`);
        await loadDirectoryData();
      } catch (err) {
        notify.error(err instanceof Error ? err.message : "保存说话人信息失败");
      } finally {
        setEditSaving(false);
      }
    },
    [editName, editNotes, editSaving, editTarget, loadDirectoryData],
  );

  const openMergeDialog = useCallback(
    (target: SpeakerDirectoryItem) => {
      const candidates = speakers.filter(
        (s) => s.speaker_id !== target.speaker_id && !s.is_self,
      );
      if (candidates.length === 0) {
        notify.info("当前没有可被合并的其他人物。");
        return;
      }
      setMergeTarget(target);
      setMergeSourceId(candidates[0].speaker_id);
    },
    [speakers],
  );

  const mergeCandidates = useMemo(() => {
    if (!mergeTarget) return [];
    return speakers.filter(
      (s) => s.speaker_id !== mergeTarget.speaker_id && !s.is_self,
    );
  }, [mergeTarget, speakers]);

  const selectedMergeSource = useMemo(
    () =>
      mergeCandidates.find((c) => c.speaker_id === mergeSourceId) ??
      mergeCandidates[0] ??
      null,
    [mergeCandidates, mergeSourceId],
  );

  const handleConfirmMerge = useCallback(async () => {
    if (!mergeTarget || !selectedMergeSource || mergeSaving) return;
    setMergeSaving(true);
    try {
      const res = await mergeDuplicateSpeaker(
        mergeTarget.speaker_id,
        selectedMergeSource.speaker_id,
      );
      const targetId = mergeTarget.speaker_id;
      const sourceId = selectedMergeSource.speaker_id;
      setMergeTarget(null);
      setEmbeddingsBySpeaker((prev) => {
        const copy = { ...prev };
        delete copy[sourceId];
        delete copy[targetId];
        return copy;
      });
      notify.success(
        `已合并至「${mergeTarget.display_name}」（迁移 ${res.rebound_sessions} 场会话、${res.rebound_embeddings} 条声纹）`,
      );
      await Promise.all([
        loadDirectoryData(),
        loadEmbeddingsForSpeaker(targetId),
        refreshPendingDraftsCount(),
      ]);
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "合并重复人物失败");
    } finally {
      setMergeSaving(false);
    }
  }, [
    loadDirectoryData,
    loadEmbeddingsForSpeaker,
    mergeSaving,
    mergeTarget,
    refreshPendingDraftsCount,
    selectedMergeSource,
  ]);

  const handleConfirmDeleteSample = useCallback(async () => {
    if (!deleteSampleTarget) return;
    const { speakerId, sample } = deleteSampleTarget;
    stopAudio();
    try {
      await deleteVoiceprintSample(sample.id);
      setEmbeddingsBySpeaker((prev) => ({
        ...prev,
        [speakerId]: (prev[speakerId] ?? []).filter((e) => e.id !== sample.id),
      }));
      setDeleteSampleTarget(null);
      notify.success("已删除该声纹样本");
      await loadDirectoryData();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "删除声纹样本失败");
    }
  }, [deleteSampleTarget, loadDirectoryData, stopAudio]);

  const handleClusterAssign = useCallback(
    async (
      cluster: VoiceprintClusterRecord,
      payload: { speaker_id?: string; display_name?: string; mark_self?: boolean },
      labelText: string,
    ) => {
      const rep = cluster.representative ?? cluster.members[0];
      if (!rep || bindSubmitting) return;
      stopAudio();
      setBindSubmitting(true);
      try {
        const res = await assignClusterSpeaker(
          rep.session_id,
          rep.speaker_label,
          payload,
        );

        // Invalidate cached voiceprint embeddings for the target speaker so newly bound samples appear immediately.
        const affectedSpeakerIds = new Set<string>();
        if (res.speaker_id) affectedSpeakerIds.add(res.speaker_id);
        if (payload.speaker_id) affectedSpeakerIds.add(payload.speaker_id);
        if (payload.mark_self) {
          const selfSp = speakers.find((s) => s.is_self);
          if (selfSp) affectedSpeakerIds.add(selfSp.speaker_id);
        }
        if (affectedSpeakerIds.size > 0) {
          setEmbeddingsBySpeaker((prev) => {
            const copy = { ...prev };
            for (const id of affectedSpeakerIds) {
              delete copy[id];
            }
            return copy;
          });
        }

        const retro = Number(res.retroactive_drafts_created) || 0;
        if (retro > 0) {
          notify.success({
            title: `已归属为「${labelText}」，生成 ${retro} 条历史追认草稿`,
            duration: 7000,
            action: {
              label: "立即审阅",
              onAction: () => {
                void navigate({ route: "drafts" });
              },
            },
          });
        } else {
          notify.success(`已归属为「${labelText}」`);
        }
        setBindExistingId("");
        setBindNameInput("");
        setMobileClusterBind((prev) => {
          if (!(cluster.cluster_id in prev)) return prev;
          const copy = { ...prev };
          delete copy[cluster.cluster_id];
          return copy;
        });
        const reloadTasks: Array<Promise<unknown>> = [
          loadDirectoryData(),
          refreshPendingDraftsCount(),
        ];
        if (activeSpeaker && affectedSpeakerIds.has(activeSpeaker.speaker_id)) {
          reloadTasks.push(loadEmbeddingsForSpeaker(activeSpeaker.speaker_id));
        }
        await Promise.all(reloadTasks);
      } catch (err) {
        notify.error(err instanceof Error ? err.message : "归属声纹簇失败");
      } finally {
        setBindSubmitting(false);
      }
    },
    [
      activeSpeaker,
      bindSubmitting,
      loadDirectoryData,
      loadEmbeddingsForSpeaker,
      navigate,
      refreshPendingDraftsCount,
      speakers,
      stopAudio,
    ],
  );

  const handleClusterBindFormSubmit = useCallback(
    (e: FormEvent, cluster: VoiceprintClusterRecord) => {
      e.preventDefault();
      const trimmed = bindNameInput.trim();
      if (bindExistingId) {
        const existing = speakers.find((s) => s.speaker_id === bindExistingId);
        void handleClusterAssign(
          cluster,
          { speaker_id: bindExistingId },
          existing?.display_name || trimmed || "已有说话人",
        );
        return;
      }
      if (!trimmed) {
        notify.warning("请选择已有说话人或输入新人物姓名");
        return;
      }
      void handleClusterAssign(cluster, { display_name: trimmed }, trimmed);
    },
    [bindExistingId, bindNameInput, handleClusterAssign, speakers],
  );

  const drillDownToSpeakerSessions = useCallback(
    (speaker: SpeakerDirectoryItem) => {
      void navigate({
        route: "sessions",
        query: { speaker: speaker.display_name || speaker.speaker_id },
      });
    },
    [navigate],
  );

  const activeEmbeddings = activeSpeaker
    ? embeddingsBySpeaker[activeSpeaker.speaker_id] ?? []
    : [];
  const activeUniqueSessions = useMemo(
    () => extractUniqueSessionsFromEmbeddings(activeEmbeddings),
    [activeEmbeddings],
  );
  // Backend allows merging non-self duplicate speakers into any target speaker including is_self.
  const canMergeActiveSpeaker = Boolean(
    activeSpeaker &&
      speakers.some((s) => s.speaker_id !== activeSpeaker.speaker_id && !s.is_self),
  );

  function renderClusterInspector(cluster: VoiceprintClusterRecord) {
    const members = cluster.members.length > 0
      ? cluster.members
      : cluster.representative
        ? [cluster.representative]
        : [];
    const playable = members.filter(
      (m) => Number(m.sample_end_ms) > Number(m.sample_start_ms),
    );
    const clipPool: ClusterMemberRecord[] = playable.length > 0 ? playable : members;
    const curIdx = clipPool.length > 0 ? (clusterClipIdx[cluster.cluster_id] ?? 0) % clipPool.length : 0;
    const rep = clipPool[curIdx] ?? cluster.representative ?? members[0];
    const playKey = `cluster-${cluster.cluster_id}-${curIdx}`;
    const isPlaying = playingAudioKey === playKey;
    const isLoadingAudio = loadingAudioKey === playKey;

    return (
      <div>
        <div className="speakers-inspector-head">
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2">
              <Badge tone="warn">跨 {cluster.session_count || members.length} 场出现</Badge>
              <Badge tone="neutral">
                有效语音 {formatSpeechSeconds(cluster.total_speech_ms || rep?.speech_ms)}
              </Badge>
              <span className="text-xs text-[var(--color-text-muted)]">
                {formatClusterSources(cluster.source_types)}
              </span>
            </div>
            <h2 className="m-0 mt-2 text-[18px] font-semibold tracking-[-0.02em] text-[var(--color-text)]">
              未归属声纹簇认领工作台
            </h2>
          </div>
        </div>

        {/* Audio Preview & Semantic Recommendation */}
        <div className="speakers-vp-panel">
          {rep ? (
            <div className="flex flex-wrap items-center gap-2">
              <button
                type="button"
                data-playing={isPlaying ? "true" : "false"}
                disabled={isLoadingAudio}
                onClick={() =>
                  void handleTogglePlayClip(
                    playKey,
                    rep.session_id,
                    rep.sample_start_ms,
                    rep.sample_end_ms,
                    rep.speaker_label,
                  )
                }
                className="speakers-audio-pill"
              >
                <span className="speakers-audio-dot" aria-hidden="true">
                  {isPlaying ? <Pause size={9} /> : <Play size={9} />}
                </span>
                <span className="tabular-nums">
                  {isLoadingAudio
                    ? "加载音频…"
                    : isPlaying
                      ? `暂停试听 (${curIdx + 1}/${clipPool.length})`
                      : `试听片段 (${curIdx + 1}/${clipPool.length})`}
                  {" · "}
                  {formatClipRangeMs(rep.sample_start_ms, rep.sample_end_ms)}
                </span>
              </button>

              {clipPool.length > 1 ? (
                <Button
                  variant="secondary"
                  size="xs"
                  onClick={() =>
                    setClusterClipIdx((prev) => ({
                      ...prev,
                      [cluster.cluster_id]: (curIdx + 1) % clipPool.length,
                    }))
                  }
                >
                  换一段听
                </Button>
              ) : null}
            </div>
          ) : null}

          {cluster.suggested_name?.display_name ? (
            <div className="speakers-rec-bar">
              <div className="flex flex-wrap items-center gap-2">
                <Badge tone="ok">
                  语义推荐：{cluster.suggested_name.display_name}（
                  {cluster.suggested_name.hit_sessions} 场命中）
                </Badge>
                {cluster.name_candidates && cluster.name_candidates.length > 1 ? (
                  <span className="text-xs text-[var(--color-text-muted)]">
                    其他候选：
                    {cluster.name_candidates
                      .slice(1)
                      .map((c) => `${c.display_name}(${c.hit_sessions}场)`)
                      .join("、")}
                  </span>
                ) : null}
              </div>
              <Button
                variant="primary"
                size="xs"
                disabled={bindSubmitting}
                onClick={() =>
                  void handleClusterAssign(
                    cluster,
                    { display_name: cluster.suggested_name!.display_name },
                    cluster.suggested_name!.display_name,
                  )
                }
              >
                一键沿用「{cluster.suggested_name.display_name}」
              </Button>
            </div>
          ) : null}
        </div>

        {/* Bind Existing Speaker or Create New */}
        <form
          onSubmit={(e) => handleClusterBindFormSubmit(e, cluster)}
          className="speakers-bind-card"
        >
          <div className="speakers-section-label mb-3">归属到已有说话人或新建人物</div>
          <div className="speakers-bind-grid">
            <div>
              <label className="speakers-field-label" htmlFor="cluster-bind-existing">
                绑定已有说话人
              </label>
              <select
                id="cluster-bind-existing"
                value={bindExistingId}
                onChange={(e) => {
                  const id = e.target.value;
                  setBindExistingId(id);
                  const found = speakers.find((s) => s.speaker_id === id);
                  if (found) setBindNameInput(found.display_name);
                }}
                className="speakers-field-select"
              >
                <option value="">新建人物（手动输入姓名）…</option>
                {speakers.map((sp) => (
                  <option key={sp.speaker_id} value={sp.speaker_id}>
                    {sp.display_name}
                    {sp.is_self ? "（本人）" : ""}
                  </option>
                ))}
              </select>
            </div>

            <div>
              <label className="speakers-field-label" htmlFor="cluster-new-name">
                或输入新人物姓名
              </label>
              <input
                id="cluster-new-name"
                type="text"
                value={bindNameInput}
                onChange={(e) => {
                  setBindNameInput(e.target.value);
                  if (bindExistingId) setBindExistingId("");
                }}
                placeholder="例如：周叙言"
                className="speakers-field-input"
              />
            </div>
          </div>

          <div className="mt-3 flex flex-wrap items-center justify-end gap-2">
            <Button
              variant="secondary"
              size="sm"
              disabled={bindSubmitting}
              onClick={() => void handleClusterAssign(cluster, { mark_self: true }, "本人")}
            >
              标为本人
            </Button>
            <Button variant="primary" size="sm" type="submit" disabled={bindSubmitting}>
              {members.length > 1 ? "确认归属并生成追认草稿" : "确认归属"}
            </Button>
          </div>
        </form>

        {/* Involved Sessions */}
        <div className="speakers-section">
          <div className="speakers-section-head">
            <span className="speakers-section-label">
              涉及的会话片段（{members.length} 场）
            </span>
          </div>
          {members.map((m, i) => {
            const memberPlayKey = `cluster-member-${m.embedding_id || i}`;
            const mPlaying = playingAudioKey === memberPlayKey;
            return (
              <div key={m.embedding_id || `${m.session_id}-${i}`} className="speakers-sample-row">
                <div className="min-w-0 flex-1">
                  <button
                    type="button"
                    onClick={() => void navigate({ route: "sessions", sessionId: m.session_id })}
                    className="speakers-link-btn"
                  >
                    <span className="truncate">{m.session_title || "未命名会话"}</span>
                    <ExternalLink size={12} className="shrink-0 text-[var(--color-text-muted)]" />
                  </button>
                  <div className="tabular-nums mt-0.5 text-xs text-[var(--color-text-muted)]">
                    {m.session_started_at ? `${formatShortDate(m.session_started_at)} · ` : ""}
                    {i === 0 ? "代表样本" : `相似度 ${Number(m.similarity || 0).toFixed(2)}`}
                    {" · "}
                    {formatSpeechSeconds(m.speech_ms)}
                  </div>
                </div>
                {m.sample_end_ms > m.sample_start_ms ? (
                  <button
                    type="button"
                    data-playing={mPlaying ? "true" : "false"}
                    onClick={() =>
                      void handleTogglePlayClip(
                        memberPlayKey,
                        m.session_id,
                        m.sample_start_ms,
                        m.sample_end_ms,
                        m.speaker_label,
                      )
                    }
                    className="speakers-audio-pill"
                  >
                    <span className="speakers-audio-dot" aria-hidden="true">
                      {mPlaying ? <Pause size={9} /> : <Play size={9} />}
                    </span>
                    <span>{mPlaying ? "暂停" : "试听"}</span>
                  </button>
                ) : null}
              </div>
            );
          })}
        </div>
      </div>
    );
  }

  return (
    <div className="speakers-split-root" data-testid="speakers-workbench">
      {isDesktop ? (
        <>
          {/* ==================================================================== */}
          {/* Desktop Option B: Left 360px Directory / Unmatched Clusters Switcher */}
          {/* ==================================================================== */}
          <section className="speakers-master-pane" aria-label="人物与声纹簇目录">
            <div className="speakers-master-head">
              <div className="speakers-search-box">
                <Search size={14} className="shrink-0 text-[var(--color-text-muted)]" aria-hidden="true" />
                <input
                  type="text"
                  value={searchQuery}
                  onChange={(e) => setSearchQuery(e.target.value)}
                  placeholder="搜索人物姓名或备注…"
                  aria-label="搜索说话人"
                  className="speakers-search-input"
                />
              </div>

              <div className="speakers-dir-seg" role="tablist" aria-label="目录切换">
                <button
                  type="button"
                  role="tab"
                  aria-selected={dirTab === "people"}
                  data-active={dirTab === "people" ? "true" : "false"}
                  onClick={() => setDirTab("people")}
                  className="speakers-dir-seg-btn tabular-nums"
                >
                  已建档人物 ({speakers.length})
                </button>
                <button
                  type="button"
                  role="tab"
                  aria-selected={dirTab === "clusters"}
                  data-active={dirTab === "clusters" ? "true" : "false"}
                  onClick={() => setDirTab("clusters")}
                  className="speakers-dir-seg-btn tabular-nums"
                >
                  未归属簇 ({allClusters.length})
                </button>
              </div>
            </div>

            <div className="speakers-master-list heard-scroll">
              {loading ? (
                <div className="speakers-empty-box m-2">正在加载说话人档案…</div>
              ) : dirTab === "people" ? (
                filteredSpeakers.length === 0 ? (
                  <div className="speakers-empty-box m-2">
                    {searchQuery.trim()
                      ? "没有匹配的已建档人物。"
                      : "暂无已建档人物。认领未归属声纹簇或确认会话说话人后将自动汇聚于此。"}
                  </div>
                ) : (
                  filteredSpeakers.map((sp) => {
                    const isActive = activeSpeaker?.speaker_id === sp.speaker_id;
                    return (
                      <button
                        key={sp.speaker_id}
                        type="button"
                        data-active={isActive ? "true" : "false"}
                        onClick={() => setActiveSpeakerId(sp.speaker_id)}
                        className="speakers-queue-row"
                      >
                        <div
                          className={cn(
                            "speakers-avatar",
                            sp.is_self && "speakers-avatar-self",
                          )}
                          aria-hidden="true"
                        >
                          {getSpeakerInitial(sp.display_name, sp.is_self)}
                        </div>
                        <div className="min-w-0 flex-1">
                          <div className="flex items-center justify-between gap-1.5">
                            <span className="truncate text-[13px] font-semibold text-[var(--color-text)]">
                              {sp.display_name || "未命名人物"}
                            </span>
                            {sp.is_self ? <span className="speakers-ink-pill">本人</span> : null}
                          </div>
                          <div className="tabular-nums mt-0.5 truncate text-xs text-[var(--color-text-muted)]">
                            {sp.session_count} 场会话 · {sp.verified_embedding_count} 条声纹
                          </div>
                        </div>
                      </button>
                    );
                  })
                )
              ) : filteredClusters.length === 0 ? (
                <div className="speakers-empty-box m-2">
                  {clustersData?.enabled === false
                    ? "跨场声纹尚未启用。"
                    : "暂无未归属声纹簇。"}
                </div>
              ) : (
                filteredClusters.map((c, idx) => {
                  const isActive = activeCluster?.cluster_id === c.cluster_id;
                  const count = c.session_count || c.members.length;
                  return (
                    <button
                      key={c.cluster_id}
                      type="button"
                      data-active={isActive ? "true" : "false"}
                      onClick={() => setActiveClusterId(c.cluster_id)}
                      className="speakers-queue-row"
                    >
                      <div className="min-w-0 flex-1">
                        <div className="flex items-center justify-between gap-1.5">
                          <span className="truncate text-[13px] font-semibold text-[var(--color-text)]">
                            {count >= 2 ? `常出现未命名声音 #${idx + 1}` : "零散未命名声音"}
                          </span>
                          <Badge tone={count >= 2 ? "live" : "neutral"}>{count} 场</Badge>
                        </div>
                        <div className="mt-0.5 truncate text-xs text-[var(--color-text-muted)]">
                          {c.suggested_name?.display_name
                            ? `语义推荐：${c.suggested_name.display_name} · `
                            : ""}
                          {formatClusterSources(c.source_types)}
                        </div>
                      </div>
                    </button>
                  );
                })
              )}
            </div>
          </section>

          {/* ==================================================================== */}
          {/* Desktop Option B: Right Persistent Profile / Cluster Inspector       */}
          {/* ==================================================================== */}
          <section className="speakers-detail-pane" aria-label="人物与声纹详情">
            <div className="speakers-detail-scroll heard-scroll">
              <div className="speakers-detail-inner">
                {dirTab === "people" && activeSpeaker ? (
                  <div>
                    <div className="speakers-inspector-head">
                      <div className="flex min-w-0 items-center gap-3">
                        <div
                          className={cn(
                            "speakers-avatar speakers-avatar-lg",
                            activeSpeaker.is_self && "speakers-avatar-self",
                          )}
                          aria-hidden="true"
                        >
                          {getSpeakerInitial(activeSpeaker.display_name, activeSpeaker.is_self)}
                        </div>
                        <div className="min-w-0">
                          <div className="flex flex-wrap items-center gap-2">
                            <h2 className="m-0 text-[18px] font-semibold tracking-[-0.02em] text-[var(--color-text)]">
                              {activeSpeaker.display_name || "未命名人物"}
                            </h2>
                            {activeSpeaker.is_self ? (
                              <span className="speakers-ink-pill">本人</span>
                            ) : null}
                          </div>
                          <div className="tabular-nums mt-1 text-[12.5px] text-[var(--color-text-muted)]">
                            {activeSpeaker.session_count} 场会话 ·{" "}
                            {activeSpeaker.verified_embedding_count} 条已确认声纹
                            {formatSourceBreakdown(activeSpeaker.embeddings_by_source_type)
                              ? ` · ${formatSourceBreakdown(activeSpeaker.embeddings_by_source_type)}`
                              : ""}
                          </div>
                        </div>
                      </div>

                      <div className="flex shrink-0 items-center gap-1.5">
                        <Button
                          variant="secondary"
                          size="sm"
                          onClick={() => openEditDialog(activeSpeaker)}
                        >
                          <Pencil size={13} aria-hidden="true" />
                          <span>编辑</span>
                        </Button>
                        {canMergeActiveSpeaker ? (
                          <Button
                            variant="secondary"
                            size="sm"
                            onClick={() => openMergeDialog(activeSpeaker)}
                          >
                            <GitMerge size={13} aria-hidden="true" />
                            <span>合并重复</span>
                          </Button>
                        ) : null}
                      </div>
                    </div>

                    {/* Full Notes (Read-only mode, zero truncation) */}
                    <div className="speakers-profile-card">
                      <div className="speakers-section-label mb-1">人物备注</div>
                      <div className="whitespace-pre-wrap break-words text-[13.5px] leading-[1.6] text-[var(--color-text)]">
                        {activeSpeaker.notes || "暂无备注，点击右上角「编辑」补充团队、职责或常见称呼。"}
                      </div>
                    </div>

                    {/* Sessions Drill-down */}
                    <div className="speakers-section">
                      <div className="speakers-section-head">
                        <span className="speakers-section-label">关联会话记忆</span>
                        <button
                          type="button"
                          onClick={() => drillDownToSpeakerSessions(activeSpeaker)}
                          className="speakers-link-btn tabular-nums text-[12.5px] text-[var(--color-text-secondary)]"
                        >
                          <span>查看 {activeSpeaker.session_count} 场会话</span>
                          <ChevronRight size={13} aria-hidden="true" />
                        </button>
                      </div>

                      {activeUniqueSessions.length > 0 ? (
                        activeUniqueSessions.slice(0, 5).map((s) => (
                          <div key={s.session_id} className="speakers-sample-row">
                            <div className="min-w-0 flex-1">
                              <button
                                type="button"
                                onClick={() =>
                                  void navigate({ route: "sessions", sessionId: s.session_id })
                                }
                                className="speakers-link-btn"
                              >
                                <span className="truncate">{s.session_title}</span>
                              </button>
                              <div className="tabular-nums mt-0.5 text-xs text-[var(--color-text-muted)]">
                                {getSourceTypeLabel(s.source_type)}
                                {s.created_at ? ` · ${formatShortDate(s.created_at)}` : ""}
                              </div>
                            </div>
                            <ExternalLink
                              size={13}
                              className="shrink-0 text-[var(--color-text-muted)]"
                              aria-hidden="true"
                            />
                          </div>
                        ))
                      ) : (
                        <div className="rounded-[var(--radius-md)] border border-[var(--color-separator)] bg-[var(--color-surface-wash)] px-3.5 py-2.5 text-xs text-[var(--color-text-muted)]">
                          点击右上角「查看 {activeSpeaker.session_count} 场会话」在会话记忆中按人物筛选全部记录。
                        </div>
                      )}
                    </div>

                    {/* Voiceprint Samples */}
                    <div className="speakers-section">
                      <div className="speakers-section-head">
                        <span className="speakers-section-label tabular-nums">
                          声纹样本库（{activeEmbeddings.length} 条）
                        </span>
                        <span className="font-mono-code text-[11.5px] text-[var(--color-text-muted)]">
                          {activeEmbeddings[0]?.model_id || modelIdLabel}
                        </span>
                      </div>

                      {loadingEmbeddingsFor === activeSpeaker.speaker_id ? (
                        <div className="speakers-empty-box">正在加载声纹样本…</div>
                      ) : activeEmbeddings.length === 0 ? (
                        <div className="speakers-empty-box">暂无已入库的声纹样本。</div>
                      ) : (
                        activeEmbeddings.map((emb) => {
                          const playKey = `emb-${emb.id}`;
                          const isPlaying = playingAudioKey === playKey;
                          const isLoadingAudio = loadingAudioKey === playKey;
                          return (
                            <div key={emb.id} className="speakers-sample-row">
                              <div className="min-w-0 flex-1">
                                {emb.session_id ? (
                                  <button
                                    type="button"
                                    onClick={() =>
                                      void navigate({
                                        route: "sessions",
                                        sessionId: emb.session_id,
                                      })
                                    }
                                    className="speakers-link-btn"
                                  >
                                    <span className="truncate">
                                      {emb.session_title || "未命名会话"}
                                    </span>
                                  </button>
                                ) : (
                                  <div className="text-[13px] font-medium text-[var(--color-text)]">
                                    已确认声纹样本
                                  </div>
                                )}
                                <div className="tabular-nums mt-0.5 text-xs text-[var(--color-text-muted)]">
                                  {getSourceTypeLabel(emb.source_type)} ·{" "}
                                  {formatClipRangeMs(emb.sample_start_ms, emb.sample_end_ms)} ·{" "}
                                  {formatSpeechSeconds(emb.speech_ms)} · 质量{" "}
                                  {Number(emb.quality_score || 0).toFixed(2)}
                                </div>
                              </div>

                              <div className="flex shrink-0 items-center gap-1.5">
                                {emb.session_id ? (
                                  <button
                                    type="button"
                                    data-playing={isPlaying ? "true" : "false"}
                                    disabled={isLoadingAudio}
                                    onClick={() =>
                                      void handleTogglePlayClip(
                                        playKey,
                                        emb.session_id,
                                        emb.sample_start_ms,
                                        emb.sample_end_ms,
                                        emb.speaker_label,
                                      )
                                    }
                                    className="speakers-audio-pill"
                                  >
                                    <span className="speakers-audio-dot" aria-hidden="true">
                                      {isPlaying ? <Pause size={9} /> : <Play size={9} />}
                                    </span>
                                    <span>
                                      {isLoadingAudio ? "加载…" : isPlaying ? "暂停" : "试听"}
                                    </span>
                                  </button>
                                ) : null}

                                <Button
                                  variant="ghost"
                                  size="xs"
                                  onClick={() =>
                                    setDeleteSampleTarget({
                                      speakerId: activeSpeaker.speaker_id,
                                      sample: emb,
                                    })
                                  }
                                  className="text-[var(--color-danger)] hover:bg-[var(--color-danger-bg)] hover:text-[var(--color-danger)]"
                                >
                                  <Trash2 size={12} aria-hidden="true" />
                                  <span>删除</span>
                                </Button>
                              </div>
                            </div>
                          );
                        })
                      )}
                    </div>
                  </div>
                ) : dirTab === "clusters" && activeCluster ? (
                  renderClusterInspector(activeCluster)
                ) : (
                  <div className="speakers-empty-box mt-12">
                    {loading ? "正在加载说话人信息…" : "请在左侧选择一位说话人或未归属声纹簇。"}
                  </div>
                )}
              </div>
            </div>
          </section>
        </>
      ) : (
        /* ==================================================================== */
        /* Mobile (< 768px): Search + Directory/Clusters Switch + Full Controls */
        /* ==================================================================== */
        <div className="speakers-mobile-view" aria-label="移动端说话人与声纹">
          <div className="speakers-search-box mb-2 h-10 bg-[var(--color-rail)] border-[var(--color-separator)]">
            <Search size={15} className="shrink-0 text-[var(--color-text-muted)]" aria-hidden="true" />
            <input
              type="text"
              value={searchQuery}
              onChange={(e) => setSearchQuery(e.target.value)}
              placeholder="搜索人物姓名或备注…"
              aria-label="搜索说话人"
              className="speakers-search-input text-[13.5px]"
            />
          </div>

          <div className="speakers-dir-seg mb-3 mt-0" role="tablist" aria-label="移动端人物与声纹簇切换">
            <button
              type="button"
              role="tab"
              aria-selected={dirTab === "people"}
              data-active={dirTab === "people" ? "true" : "false"}
              onClick={() => setDirTab("people")}
              className="speakers-dir-seg-btn tabular-nums"
            >
              已建档人物 ({speakers.length})
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={dirTab === "clusters"}
              data-active={dirTab === "clusters" ? "true" : "false"}
              onClick={() => setDirTab("clusters")}
              className="speakers-dir-seg-btn tabular-nums"
            >
              未归属簇 ({allClusters.length})
            </button>
          </div>

          {dirTab === "clusters" ? (
            filteredClusters.length === 0 ? (
              <div className="speakers-empty-box">
                {clustersData?.enabled === false
                  ? "跨场声纹尚未启用。"
                  : searchQuery.trim()
                    ? "没有匹配的未归属声纹簇。"
                    : "暂无未归属声纹簇。"}
              </div>
            ) : (
              filteredClusters.map((cluster, idx) => {
                const members =
                  cluster.members.length > 0
                    ? cluster.members
                    : cluster.representative
                      ? [cluster.representative]
                      : [];
                const playable = members.filter(
                  (m) => Number(m.sample_end_ms) > Number(m.sample_start_ms),
                );
                const clipPool = playable.length > 0 ? playable : members;
                const curIdx =
                  clipPool.length > 0
                    ? (clusterClipIdx[cluster.cluster_id] ?? 0) % clipPool.length
                    : 0;
                const rep = clipPool[curIdx] ?? cluster.representative ?? members[0];
                const playKey = `mob-cl-${cluster.cluster_id}-${curIdx}`;
                const isPlaying = playingAudioKey === playKey;
                const count = cluster.session_count || members.length;
                const draftBind = mobileClusterBind[cluster.cluster_id] ?? {
                  existingId: "",
                  name: "",
                };

                return (
                  <article key={`mob-cl-${cluster.cluster_id}`} className="speakers-mob-cluster-card">
                    <div className="mb-2 flex items-center justify-between gap-2">
                      <span className="text-[13.5px] font-semibold text-[var(--color-text)]">
                        {count >= 2 ? `常出现未命名声音 #${idx + 1}` : `零散未命名声音 #${idx + 1}`}
                      </span>
                      <Badge tone={count >= 2 ? "live" : "neutral"}>跨 {count} 场出现</Badge>
                    </div>

                    <div className="mb-2 text-xs text-[var(--color-text-muted)] tabular-nums">
                      有效语音 {formatSpeechSeconds(cluster.total_speech_ms || rep?.speech_ms)} ·{" "}
                      {formatClusterSources(cluster.source_types)}
                    </div>

                    {rep ? (
                      <div className="mb-2.5 flex flex-wrap items-center gap-2">
                        <button
                          type="button"
                          data-playing={isPlaying ? "true" : "false"}
                          onClick={() =>
                            void handleTogglePlayClip(
                              playKey,
                              rep.session_id,
                              rep.sample_start_ms,
                              rep.sample_end_ms,
                              rep.speaker_label,
                            )
                          }
                          className="speakers-audio-pill h-9"
                        >
                          <span className="speakers-audio-dot" aria-hidden="true">
                            {isPlaying ? <Pause size={9} /> : <Play size={9} />}
                          </span>
                          <span className="tabular-nums">
                            {isPlaying
                              ? `暂停试听 (${curIdx + 1}/${clipPool.length})`
                              : `试听 (${curIdx + 1}/${clipPool.length})`}
                            {" · "}
                            {formatClipRangeMs(rep.sample_start_ms, rep.sample_end_ms)}
                          </span>
                        </button>
                        {clipPool.length > 1 ? (
                          <Button
                            variant="secondary"
                            size="xs"
                            onClick={() =>
                              setClusterClipIdx((prev) => ({
                                ...prev,
                                [cluster.cluster_id]: (curIdx + 1) % clipPool.length,
                              }))
                            }
                          >
                            换一段听
                          </Button>
                        ) : null}
                      </div>
                    ) : null}

                    {cluster.suggested_name?.display_name ? (
                      <div className="speakers-rec-bar mb-2.5 mt-0">
                        <Badge tone="ok">
                          语义推荐：{cluster.suggested_name.display_name}（
                          {cluster.suggested_name.hit_sessions} 场）
                        </Badge>
                        <Button
                          variant="primary"
                          size="xs"
                          disabled={bindSubmitting}
                          onClick={() =>
                            void handleClusterAssign(
                              cluster,
                              { display_name: cluster.suggested_name!.display_name },
                              cluster.suggested_name!.display_name,
                            )
                          }
                          className="h-8"
                        >
                          一键沿用
                        </Button>
                      </div>
                    ) : null}

                    {/* Always keep manual bind / rename / mark-self controls even when a suggestion exists */}
                    <form
                      onSubmit={(e) => {
                        e.preventDefault();
                        const trimmed = draftBind.name.trim();
                        if (draftBind.existingId) {
                          const existing = speakers.find(
                            (s) => s.speaker_id === draftBind.existingId,
                          );
                          void handleClusterAssign(
                            cluster,
                            { speaker_id: draftBind.existingId },
                            existing?.display_name || trimmed || "已有说话人",
                          );
                          return;
                        }
                        if (!trimmed) {
                          notify.warning("请选择已有说话人或输入新人物姓名");
                          return;
                        }
                        void handleClusterAssign(cluster, { display_name: trimmed }, trimmed);
                      }}
                      className="space-y-2 border-t border-[var(--color-separator)] pt-2.5"
                    >
                      <select
                        aria-label={`将未命名声音 #${idx + 1} 绑定到已有说话人`}
                        value={draftBind.existingId}
                        onChange={(e) => {
                          const id = e.target.value;
                          const found = speakers.find((s) => s.speaker_id === id);
                          setMobileClusterBind((prev) => ({
                            ...prev,
                            [cluster.cluster_id]: {
                              existingId: id,
                              name: found ? found.display_name : draftBind.name,
                            },
                          }));
                        }}
                        className="speakers-field-select h-9 text-[13px]"
                      >
                        <option value="">新建或手动输入姓名…</option>
                        {speakers.map((sp) => (
                          <option key={sp.speaker_id} value={sp.speaker_id}>
                            {sp.display_name}
                            {sp.is_self ? "（本人）" : ""}
                          </option>
                        ))}
                      </select>

                      <div className="flex items-center gap-2">
                        <input
                          type="text"
                          value={draftBind.name}
                          onChange={(e) =>
                            setMobileClusterBind((prev) => ({
                              ...prev,
                              [cluster.cluster_id]: {
                                existingId: "",
                                name: e.target.value,
                              },
                            }))
                          }
                          placeholder="输入姓名归属或纠正推荐…"
                          aria-label={`未归属声音 #${idx + 1} 姓名`}
                          className="speakers-field-input h-9 text-[13px]"
                        />
                        <Button
                          variant="secondary"
                          size="xs"
                          disabled={bindSubmitting}
                          onClick={() =>
                            void handleClusterAssign(cluster, { mark_self: true }, "本人")
                          }
                          className="h-9 shrink-0"
                        >
                          标为本人
                        </Button>
                        <Button
                          variant="primary"
                          size="xs"
                          type="submit"
                          disabled={bindSubmitting}
                          className="h-9 shrink-0"
                        >
                          归属
                        </Button>
                      </div>
                    </form>
                  </article>
                );
              })
            )
          ) : (
            <>
              {/* Quick entry banner to all unmatched clusters */}
              {allClusters.length > 0 ? (
                <div className="speakers-mob-cluster-card">
                  <div className="flex items-center justify-between gap-2">
                    <div className="min-w-0">
                      <div className="text-[13.5px] font-semibold text-[var(--color-text)]">
                        未归属高频声音
                      </div>
                      <div className="tabular-nums mt-0.5 text-xs text-[var(--color-text-muted)]">
                        共 {allClusters.length} 个未归属声纹簇待试听认领
                      </div>
                    </div>
                    <Button
                      variant="secondary"
                      size="xs"
                      onClick={() => setDirTab("clusters")}
                      className="h-8 shrink-0"
                    >
                      <span>去认领</span>
                      <ChevronRight size={13} aria-hidden="true" />
                    </Button>
                  </div>
                </div>
              ) : null}

              <div className="mb-2 flex items-center justify-between px-0.5">
                <span className="text-[13px] font-semibold text-[var(--color-text)]">
                  已建档说话人
                </span>
                <span className="tabular-nums text-xs text-[var(--color-text-muted)]">
                  {filteredSpeakers.length} 位
                </span>
              </div>

              {loading ? (
                <div className="speakers-empty-box">正在加载说话人…</div>
              ) : filteredSpeakers.length === 0 ? (
                <div className="speakers-empty-box">暂无匹配的说话人。</div>
              ) : (
                filteredSpeakers.map((sp) => {
                  const expanded = mobileExpandedSamples.has(sp.speaker_id);
                  const embs = embeddingsBySpeaker[sp.speaker_id] ?? [];
                  const canMerge = speakers.some(
                    (o) => o.speaker_id !== sp.speaker_id && !o.is_self,
                  );

                  return (
                    <article key={`mob-${sp.speaker_id}`} className="speakers-mob-card">
                  <div className="mb-2 flex items-center justify-between gap-2.5">
                    <div className="flex min-w-0 items-center gap-2.5">
                      <div
                        className={cn(
                          "speakers-avatar speakers-avatar-md",
                          sp.is_self && "speakers-avatar-self",
                        )}
                        aria-hidden="true"
                      >
                        {getSpeakerInitial(sp.display_name, sp.is_self)}
                      </div>
                      <div className="min-w-0">
                        <div className="flex items-center gap-1.5">
                          <span className="truncate text-[14.5px] font-semibold text-[var(--color-text)]">
                            {sp.display_name || "未命名人物"}
                          </span>
                          {sp.is_self ? <span className="speakers-ink-pill">本人</span> : null}
                        </div>
                        <div className="tabular-nums truncate text-xs text-[var(--color-text-muted)]">
                          {formatSourceBreakdown(sp.embeddings_by_source_type) ||
                            `${sp.verified_embedding_count} 条已确认声纹`}
                        </div>
                      </div>
                    </div>

                    <div className="flex shrink-0 items-center gap-1">
                      <Button variant="secondary" size="xs" onClick={() => openEditDialog(sp)}>
                        编辑
                      </Button>
                      {canMerge ? (
                        <Button variant="ghost" size="xs" onClick={() => openMergeDialog(sp)}>
                          合并
                        </Button>
                      ) : null}
                    </div>
                  </div>

                  {sp.notes ? (
                    <p className="m-0 mb-2.5 whitespace-pre-wrap break-words text-[13px] leading-relaxed text-[var(--color-text-secondary)]">
                      {sp.notes}
                    </p>
                  ) : null}

                  <div className="speakers-mob-card-footer">
                    <button
                      type="button"
                      onClick={() => drillDownToSpeakerSessions(sp)}
                      className="speakers-link-btn tabular-nums min-h-[34px] text-[13px] text-[var(--color-text-secondary)]"
                    >
                      <span>查看 {sp.session_count} 场会话</span>
                      <ChevronRight size={13} aria-hidden="true" />
                    </button>

                    <Button
                      variant="ghost"
                      size="xs"
                      onClick={() => {
                        setMobileExpandedSamples((prev) => {
                          const copy = new Set(prev);
                          if (copy.has(sp.speaker_id)) {
                            copy.delete(sp.speaker_id);
                          } else {
                            copy.add(sp.speaker_id);
                            if (embeddingsBySpeaker[sp.speaker_id] === undefined) {
                              void loadEmbeddingsForSpeaker(sp.speaker_id);
                            }
                          }
                          return copy;
                        });
                      }}
                      className="h-8 tabular-nums"
                    >
                      <AudioWaveform size={13} aria-hidden="true" />
                      <span>声纹 ({sp.verified_embedding_count})</span>
                    </Button>
                  </div>

                  {expanded ? (
                    <div className="mt-2 rounded-[var(--radius-md)] border border-[var(--color-separator)] bg-[var(--color-surface-wash)] p-2.5">
                      {loadingEmbeddingsFor === sp.speaker_id ? (
                        <div className="text-xs text-[var(--color-text-muted)]">正在加载声纹样本…</div>
                      ) : embs.length === 0 ? (
                        <div className="text-xs text-[var(--color-text-muted)]">暂无已入库声纹样本。</div>
                      ) : (
                        embs.map((emb) => {
                          const playKey = `mob-emb-${emb.id}`;
                          const isPlaying = playingAudioKey === playKey;
                          return (
                            <div
                              key={emb.id}
                              className="mb-2 flex items-center justify-between gap-2 border-b border-[var(--color-separator)] pb-2 last:mb-0 last:border-b-0 last:pb-0"
                            >
                              <div className="min-w-0 flex-1">
                                <div className="truncate text-xs font-medium text-[var(--color-text)]">
                                  {emb.session_title || "未命名会话"}
                                </div>
                                <div className="tabular-nums text-[11.5px] text-[var(--color-text-muted)]">
                                  {getSourceTypeLabel(emb.source_type)} ·{" "}
                                  {formatClipRangeMs(emb.sample_start_ms, emb.sample_end_ms)} · 质量{" "}
                                  {Number(emb.quality_score || 0).toFixed(2)}
                                </div>
                              </div>
                              <div className="flex shrink-0 items-center gap-1">
                                {emb.session_id ? (
                                  <button
                                    type="button"
                                    data-playing={isPlaying ? "true" : "false"}
                                    onClick={() =>
                                      void handleTogglePlayClip(
                                        playKey,
                                        emb.session_id,
                                        emb.sample_start_ms,
                                        emb.sample_end_ms,
                                        emb.speaker_label,
                                      )
                                    }
                                    className="speakers-audio-pill"
                                  >
                                    <span className="speakers-audio-dot" aria-hidden="true">
                                      {isPlaying ? <Pause size={9} /> : <Play size={9} />}
                                    </span>
                                    <span>{isPlaying ? "暂停" : "试听"}</span>
                                  </button>
                                ) : null}
                                <Button
                                  variant="ghost"
                                  size="xs"
                                  onClick={() =>
                                    setDeleteSampleTarget({
                                      speakerId: sp.speaker_id,
                                      sample: emb,
                                    })
                                  }
                                  className="text-[var(--color-danger)]"
                                >
                                  删除
                                </Button>
                              </div>
                            </div>
                          );
                        })
                      )}
                      <div className="font-mono-code mt-2 text-[11px] text-[var(--color-text-muted)]">
                        模型：{embs[0]?.model_id || modelIdLabel}
                      </div>
                    </div>
                  ) : null}
                </article>
              );
            })
          )}
            </>
          )}
        </div>
      )}

      {/* ==================================================================== */}
      {/* Shared Edit Speaker Dialog                                           */}
      {/* ==================================================================== */}
      <Dialog
        open={Boolean(editTarget)}
        onOpenChange={(open) => {
          if (!open) setEditTarget(null);
        }}
        title="编辑说话人信息"
        description="修改后的名称将自动同步至关联会话与后续声纹匹配建议。"
      >
        <form onSubmit={(e) => void handleSaveEdit(e)}>
          <div className="mb-3.5">
            <label className="speakers-field-label" htmlFor="edit-speaker-name">
              人物姓名
            </label>
            <input
              id="edit-speaker-name"
              type="text"
              required
              value={editName}
              onChange={(e) => setEditName(e.target.value)}
              className="speakers-field-input"
            />
          </div>
          <div className="mb-4">
            <label className="speakers-field-label" htmlFor="edit-speaker-notes">
              备注信息（团队、职责或常见称呼）
            </label>
            <textarea
              id="edit-speaker-notes"
              value={editNotes}
              onChange={(e) => setEditNotes(e.target.value)}
              placeholder="补充人物背景、部门或常见昵称…"
              className="speakers-field-textarea"
            />
          </div>
          <div className="flex items-center justify-end gap-2">
            <Button
              variant="secondary"
              size="sm"
              disabled={editSaving}
              onClick={() => setEditTarget(null)}
            >
              取消
            </Button>
            <Button variant="primary" size="sm" type="submit" disabled={editSaving}>
              保存修改
            </Button>
          </div>
        </form>
      </Dialog>

      {/* ==================================================================== */}
      {/* Shared Merge Duplicate Speaker Dialog                                */}
      {/* ==================================================================== */}
      <Dialog
        open={Boolean(mergeTarget)}
        onOpenChange={(open) => {
          if (!open) setMergeTarget(null);
        }}
        title="合并重复人物"
        description={
          mergeTarget
            ? `将重复建档的人物合并入「${mergeTarget.display_name}」，历史会话与已确认声纹将自动迁移。`
            : undefined
        }
        footer={
          <>
            <Button
              variant="secondary"
              size="sm"
              disabled={mergeSaving}
              onClick={() => setMergeTarget(null)}
            >
              取消
            </Button>
            <Button
              variant="primary"
              size="sm"
              disabled={mergeSaving || !selectedMergeSource}
              onClick={() => void handleConfirmMerge()}
            >
              <GitMerge size={13} aria-hidden="true" />
              <span>确认合并</span>
            </Button>
          </>
        }
      >
        {mergeTarget ? (
          <div>
            <div className="mb-3.5 flex items-center gap-2.5 rounded-[var(--radius-md)] bg-[var(--color-rail)] px-3 py-2.5">
              <div className="speakers-avatar" aria-hidden="true">
                {getSpeakerInitial(mergeTarget.display_name, mergeTarget.is_self)}
              </div>
              <div className="min-w-0">
                <div className="truncate text-[13.5px] font-semibold text-[var(--color-text)]">
                  保留目标：{mergeTarget.display_name}
                </div>
                <div className="tabular-nums text-xs text-[var(--color-text-muted)]">
                  当前 {mergeTarget.session_count} 场会话 · {mergeTarget.verified_embedding_count}{" "}
                  条声纹
                </div>
              </div>
            </div>

            <div className="mb-3">
              <label className="speakers-field-label" htmlFor="merge-source-speaker">
                选择要被并入的重复人物
              </label>
              <select
                id="merge-source-speaker"
                value={selectedMergeSource?.speaker_id ?? ""}
                onChange={(e) => setMergeSourceId(e.target.value)}
                className="speakers-field-select"
              >
                {mergeCandidates.map((cand) => (
                  <option key={cand.speaker_id} value={cand.speaker_id}>
                    {cand.display_name}（{cand.session_count} 场会话 · {cand.verified_embedding_count} 条声纹）
                  </option>
                ))}
              </select>
            </div>

            {selectedMergeSource ? (
              <div className="speakers-merge-preview">
                <div className="mb-1 font-semibold text-[var(--color-text)]">合并预览</div>
                <div className="tabular-nums">
                  将迁移 <strong>{selectedMergeSource.session_count} 场会话</strong> 与{" "}
                  <strong>{selectedMergeSource.verified_embedding_count} 条声纹样本</strong> 至「
                  {mergeTarget.display_name}」，原人物「{selectedMergeSource.display_name}」将被归档移除。
                </div>
              </div>
            ) : null}
          </div>
        ) : null}
      </Dialog>

      {/* ==================================================================== */}
      {/* Shared Delete Voiceprint Sample ConfirmDialog                        */}
      {/* ==================================================================== */}
      <ConfirmDialog
        open={Boolean(deleteSampleTarget)}
        onOpenChange={(open) => {
          if (!open) setDeleteSampleTarget(null);
        }}
        title="确认删除该声纹样本？"
        description={
          deleteSampleTarget
            ? `删除后将从人物声纹底库移除来自「${deleteSampleTarget.sample.session_title || "未命名会话"}」的这条样本，不会删除原会议逐字稿。`
            : undefined
        }
        confirmLabel="确认删除"
        cancelLabel="取消"
        tone="danger"
        onConfirm={handleConfirmDeleteSample}
        onCancel={() => setDeleteSampleTarget(null)}
      />
    </div>
  );
}
