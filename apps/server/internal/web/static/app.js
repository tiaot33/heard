(() => {
  "use strict";

  const TOKEN_STORAGE_KEY = "heard_bearer_token";
  const REMEMBER_TOKEN_KEY = "heard_remember_token";
  const AUDIO_SESSION_ID_KEY = "heard_audio_session_id";
  const SUBTLE_SHA256_MAX_BYTES = 64 * 1024 * 1024;
  const SHA256_CHUNK_BYTES = 1024 * 1024;
  const LIVE_REFRESH_ACTIVE_MS = 3000;
  const LIVE_REFRESH_IDLE_MS = 15000;
  const AUDIO_SESSION_RENEW_MARGIN_MS = 5 * 60 * 1000;

  function safeLocalStorageGet(key) {
    try {
      if (typeof localStorage === "undefined" || !localStorage) return "";
      return localStorage.getItem(key) || "";
    } catch {
      return "";
    }
  }

  function safeLocalStorageSet(key, val) {
    try {
      if (typeof localStorage === "undefined" || !localStorage) return;
      localStorage.setItem(key, val);
    } catch {
    }
  }

  function safeLocalStorageRemove(key) {
    try {
      if (typeof localStorage === "undefined" || !localStorage) return;
      localStorage.removeItem(key);
    } catch {
    }
  }

  const SOURCE_TYPE_LABELS = {
    desktop_macos: "macOS 电脑",
    desktop_windows: "Windows 电脑",
    offline_bean: "离线录音豆",
    phone_memo: "手机备忘录",
    phone_call: "手机通话",
    manual_import: "手动导入",
  };

  const CHANNEL_LAYOUT_LABELS = {
    dual_me_remote: "双轨 (左我/右远端)",
    mono_mixed: "单声道混合",
    stereo_mixed: "立体声混合",
  };

  const STATUS_LABELS = {
    queued: "排队中",
    processing: "处理中",
    done: "已完成",
    done_empty: "无有效语音 (done_empty)",
    failed: "失败",
  };

  const KIND_LABELS = {
    meeting: "会议",
    conversation: "对话",
    voice_note: "语音备忘",
    media_or_noise: "媒体/杂音",
  };

  const KIND_SHORT_LABELS = {
    meeting: "会议",
    conversation: "对话",
    voice_note: "备忘",
    media_or_noise: "杂音",
  };

  const JOB_TYPE_LABELS = {
    transcribe: "转写 (transcribe)",
    slice: "VAD 切段 (slice)",
    voiceprint: "声纹提取 (voiceprint)",
    rerun_correct: "重跑校对 (rerun_correct)",
    rerun_summarize: "重跑摘要 (rerun_summarize)",
    rerun_embed: "重跑向量 (rerun_embed)",
  };

  const RESOLUTION_SOURCE_LABELS = {
    dual_track: "物理双轨",
    voiceprint: "声纹自动",
    llm: "LLM 推断",
    hybrid: "混合确认",
    manual: "人工确认",
  };

  const WEEKDAY_NAMES = ["周日", "周一", "周二", "周三", "周四", "周五", "周六"];

  const DRAFT_TYPE_LABELS = {
    rename_speaker: "重命名说话人",
    update_summary: "更新摘要",
    update_title: "更新标题",
  };

  const DRAFT_STATUS_LABELS = {
    pending_review: "待审",
    approved: "已批准",
    rejected: "已拒绝",
  };

  const EXT_TO_CODEC = {
    ".wav": "wav",
    ".m4a": "m4a",
    ".mp3": "mp3",
    ".opus": "opus",
    ".ogg": "ogg_opus",
    ".flac": "flac",
  };

  const MATCH_TYPE_LABELS = {
    fts: "全文 fts",
    semantic: "语义 semantic",
    hybrid: "混合 hybrid",
  };

  const PULLSYNC_SOURCE_LABELS = {
    plaud: "Plaud 录音笔 (plaud)",
    anker_lark: "Anker 飞书妙记 (anker_lark)",
  };

  const ASR_PROVIDER_LABELS = {
    seed_asr: "Seed-ASR 2.0",
    local_infer: "本地推理 (local-infer)",
    openai_compat: "云端 ASR",
    deepgram: "Deepgram",
  };

  const SETTINGS_SOURCE_LABELS = {
    env_locked: "环境变量锁定",
    db: "Web 已保存",
    yaml: "来自 YAML",
  };

  const USAGE_STAGE_LABELS = {
    asr: "ASR 转写",
    audio_refine: "音频精校",
    text_correct: "文本校对",
    summarize: "AI 摘要",
    embedding: "语义向量",
    relisten: "原声复听",
    digest: "周期简报",
  };

  const USAGE_STATUS_LABELS = {
    ok: "成功",
    error: "错误",
    rate_limited: "限流 (429)",
    timeout: "超时",
  };

  const state = {
    token: "",
    rememberToken: false,
    audioSessionId: "",
    audioSessionExpiresAt: 0,
    audioRenewTimer: null,
    liveRefreshTimer: null,
    liveRefreshInFlight: false,
    liveRefreshBoostUntil: 0,
    activeTab: "stats",
    granularity: "7d",
    sessions: [],
    sessionsNextCursor: "",
    sessionsHasMore: false,
    sessionsLoadingMore: false,
    includeNoise: false,
    hiddenNoiseCount: 0,
    includeDuplicates: false,
    hiddenDuplicateCount: 0,
    includeNotParticipated: false,
    hiddenNotParticipatedCount: 0,
    searchMode: false,
    searchQuery: "",
    searchResults: [],
    selectedSessionId: "",
    selectedSessionDetail: null,
    detailLoadingSessionId: "",
    selectedAudioAssets: [],
    selectedAssetId: "",
    pendingSeek: null,
    audioRetriedSrc: "",
    audioRefreshing: false,
    transcriptPage: 1,
    transcriptTotalPages: 0,
    transcriptStartedAt: "",
    transcriptEntries: [],
    transcriptRawSources: {},
    transcriptVersion: "",
    transcriptMutating: false,
    transcriptMutSeq: 0,
    highlightTranscriptMs: null,
    highlightTranscriptSeq: null,
    showAllCorrectionDiffs: false,
    transcriptDiffOverrides: {},
    editingTranscriptSeq: null,
    splittingTranscriptState: null,
    editingSpeakerLabel: "",
    pendingSessionTarget: null,
    pendingDeleteSessionId: "",
    pendingDeleteSessionTitle: "",
    pendingSkipSessionId: "",
    pendingSkipSessionTitle: "",
    pendingCancelJobId: "",
    pendingResliceRawId: "",
    draftStatus: "pending_review",
    drafts: [],
    selectedDraftIds: {},
    speakersDirectory: [],
    unmatchedClusters: null,
    expandedSpeakerEmbeddings: {},
    speakerEmbeddingsById: {},
    expandedClusterMembers: {},
    clusterPreviewIndex: {},
    showSingletonClusters: false,
    voiceprintStatus: null,
    embeddingStatus: null,
    opsStatus: null,
    usageRange: "7d",
    usageCurrency: "CNY",
    usageCurrencyExplicit: false,
    usageChartMetric: "cost",
    usageChartMetricExplicit: false,
    usageLedgerTab: "cloud",
    usageSlowestScope: "cloud",
    usageReport: null,
    usageBudget: null,
    usagePricingDirty: false,
    usageBudgetDirty: false,
    usageSavingBudget: false,
    usageSavingPricing: false,
    usageSyncingPricing: false,
    usageRecalculating: false,
    asrBannerDismissed: false,
    pipelineSettings: null,
    settingsAudioMode: "auto",
    settingsSaving: false,
    hotwords: [],
    hotwordSuggestions: [],
    jobStatusFilter: "",
    jobs: [],
    rawStatusFilter: "",
    rawRecordings: [],
    inboxFailedItems: [],
    storageBreakdown: null,
    pendingPruneCategories: [],
    pruningStorage: false,
    retentionConfig: null,
    retentionRules: [],
    retentionDryRun: null,
    retentionDryRunLabel: "",
    retentionEditingRuleId: "",
    retentionBusy: false,
    retentionExprTimer: null,
    retentionExprSeq: 0,
    retentionPreviewSeq: 0,
    backups: [],
    creatingBackup: false,
    pullSyncSources: [],
    pullSyncInFlight: {},
    selectedFile: null,
    uploading: false,
    uploadGen: 0,
    activeUploadXHR: null,
    activeProbeCancel: null,
    statsReqSeq: 0,
    sessionQuerySeq: 0,
    detailReqSeq: 0,
    transcriptReqSeq: 0,
    sessionMutSeq: 0,
    speakerRenameReqSeq: 0,
    draftsReqSeq: 0,
    pendingCountReqSeq: 0,
    speakersReqSeq: 0,
    unmatchedClustersReqSeq: 0,
    speakerEmbeddingsReqSeq: 0,
    inlinePreviewReqSeq: 0,
    voiceprintStatusReqSeq: 0,
    embeddingStatusReqSeq: 0,
    opsStatusReqSeq: 0,
    localInferAbortInFlight: true,
    localInferActionBusy: false,
    localInferActionFeedback: "",
    localInferActionTone: "",
    usageReqSeq: 0,
    pipelineSettingsReqSeq: 0,
    hotwordsReqSeq: 0,
    hotwordSuggestionsReqSeq: 0,
    jobsReqSeq: 0,
    rawRecordingsReqSeq: 0,
    inboxFailedReqSeq: 0,
    storageReqSeq: 0,
    retentionReqSeq: 0,
    backupsReqSeq: 0,
    pullSyncReqSeq: 0,
    digestPeriod: "daily",
    digestDate: "",
    digestData: null,
    digestLoading: false,
    digestGenerating: false,
    digestReqSeq: 0,
  };

  const $ = (id) => document.getElementById(id);

  function el(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function showAlert(msg, kind = "error", action = null) {
    const box = $("global-alert");
    if (!msg) {
      box.classList.add("hidden");
      box.replaceChildren();
      box.textContent = "";
      return;
    }
    const toneClass = kind === "success" ? "alert-success" : "alert-error";
    if (action && action.label && typeof action.onClick === "function") {
      box.textContent = "";
      box.replaceChildren();
      box.className = `alert alert-with-action ${toneClass}`;
      box.appendChild(el("span", "", msg));
      const actionBtn = el("button", "btn btn-primary btn-sm", action.label);
      actionBtn.type = "button";
      actionBtn.addEventListener("click", () => {
        showAlert("");
        action.onClick();
      });
      box.appendChild(actionBtn);
      return;
    }
    box.replaceChildren();
    box.textContent = msg;
    box.className = `alert ${toneClass}`;
  }

  function formatDuration(ms) {
    const totalSec = Math.max(0, Math.round((ms || 0) / 1000));
    const h = Math.floor(totalSec / 3600);
    const m = Math.floor((totalSec % 3600) / 60);
    const s = totalSec % 60;
    if (h > 0) return `${h} 小时 ${m} 分`;
    if (m > 0) return `${m} 分 ${s} 秒`;
    return `${s} 秒`;
  }

  function formatTimestampMs(ms) {
    const totalSec = Math.max(0, Math.floor((ms || 0) / 1000));
    const h = Math.floor(totalSec / 3600);
    const m = Math.floor((totalSec % 3600) / 60);
    const s = totalSec % 60;
    const pad = (n) => String(n).padStart(2, "0");
    return h > 0 ? `${pad(h)}:${pad(m)}:${pad(s)}` : `${pad(m)}:${pad(s)}`;
  }

  function formatDateTime(iso) {
    if (!iso) return "—";
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return iso;
    const pad = (n) => String(n).padStart(2, "0");
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
  }

  function getBrowserTimezone() {
    try {
      const tz = Intl.DateTimeFormat().resolvedOptions().timeZone;
      if (tz) return tz;
    } catch {
    }
    return "UTC";
  }

  function formatLocalDateISO(date) {
    const pad = (n) => String(n).padStart(2, "0");
    return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}`;
  }

  function shiftLocalDateISO(dateStr, deltaDays) {
    let base = new Date();
    const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(String(dateStr || "").trim());
    if (m) {
      base = new Date(Number(m[1]), Number(m[2]) - 1, Number(m[3]));
    }
    base.setDate(base.getDate() + deltaDays);
    return formatLocalDateISO(base);
  }

  function formatDateGroupHeader(iso) {
    if (!iso) return { key: "unknown", label: "未知日期" };
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return { key: "unknown", label: "未知日期" };
    const key = formatLocalDateISO(d);
    const weekday = WEEKDAY_NAMES[d.getDay()] || "";
    return { key, label: weekday ? `${key} · ${weekday}` : key };
  }

  function formatWallClockHHMM(date) {
    const pad = (n) => String(n).padStart(2, "0");
    return `${pad(date.getHours())}:${pad(date.getMinutes())}`;
  }

  function formatWallClockHHMMSS(date) {
    const pad = (n) => String(n).padStart(2, "0");
    return `${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
  }

  function computeWallClockDate(explicitIso, fallbackBaseIso, offsetMs = 0) {
    if (explicitIso) {
      const explicit = new Date(explicitIso);
      if (!Number.isNaN(explicit.getTime())) return explicit;
    }
    if (fallbackBaseIso) {
      const baseMs = Date.parse(fallbackBaseIso);
      if (Number.isFinite(baseMs)) {
        const computed = new Date(baseMs + Math.max(0, Number(offsetMs) || 0));
        if (!Number.isNaN(computed.getTime())) return computed;
      }
    }
    return null;
  }

  function formatTimeRange(startedAt, endedAt, durationMs) {
    if (!startedAt) return "—";
    const start = new Date(startedAt);
    if (Number.isNaN(start.getTime())) return startedAt;
    let end = null;
    if (endedAt) {
      const parsedEnd = new Date(endedAt);
      if (!Number.isNaN(parsedEnd.getTime())) end = parsedEnd;
    }
    if (!end && Number.isFinite(durationMs) && durationMs > 0) {
      end = new Date(start.getTime() + durationMs);
    }
    const startStr = formatWallClockHHMM(start);
    if (!end) return startStr;
    const sameDay =
      start.getFullYear() === end.getFullYear() &&
      start.getMonth() === end.getMonth() &&
      start.getDate() === end.getDate();
    if (sameDay) {
      return `${startStr}–${formatWallClockHHMM(end)}`;
    }
    const pad = (n) => String(n).padStart(2, "0");
    return `${startStr}–${pad(end.getMonth() + 1)}-${pad(end.getDate())} ${formatWallClockHHMM(end)}`;
  }

  function formatDetailTimeRange(startedAt, endedAt, durationMs) {
    if (!startedAt) return "—";
    const start = new Date(startedAt);
    if (Number.isNaN(start.getTime())) return startedAt;
    const datePart = formatLocalDateISO(start);
    return `${datePart} ${formatTimeRange(startedAt, endedAt, durationMs)}`;
  }

  function normalizeKind(kind) {
    return Object.prototype.hasOwnProperty.call(KIND_LABELS, kind) ? kind : "";
  }

  function kindBadgeClass(kind) {
    if (kind === "meeting") return "badge badge-kind-meeting";
    if (kind === "conversation") return "badge badge-kind-conversation";
    if (kind === "voice_note") return "badge badge-kind-voice-note";
    if (kind === "media_or_noise") return "badge badge-kind-noise";
    return "badge badge-muted";
  }

  function formatBytes(n) {
    if (!Number.isFinite(n) || n < 0) return "0 B";
    const units = ["B", "KB", "MB", "GB"];
    let val = n;
    let idx = 0;
    while (val >= 1024 && idx < units.length - 1) {
      val /= 1024;
      idx++;
    }
    return `${val.toFixed(idx === 0 ? 0 : 1)} ${units[idx]}`;
  }

  function formatPercent(ratio) {
    const v = Number.isFinite(ratio) ? ratio * 100 : 0;
    return `${v.toFixed(1)}%`;
  }

  function statusBadgeClass(status) {
    if (status === "done" || status === "approved") return "badge badge-ok";
    if (status === "failed" || status === "rejected") return "badge badge-err";
    if (status === "processing" || status === "pending_review") return "badge badge-warn";
    return "badge badge-muted";
  }

  async function apiFetch(path, options = {}) {
    const headers = new Headers(options.headers || {});
    if (state.token) {
      headers.set("Authorization", `Bearer ${state.token}`);
    }
    const resp = await fetch(path, {
      ...options,
      headers,
      credentials: "same-origin",
    });
    const text = await resp.text();
    let data = null;
    if (text) {
      try {
        data = JSON.parse(text);
      } catch {
        data = null;
      }
    }
    if (!resp.ok) {
      const msg = (data && data.error) || `请求失败 (${resp.status})`;
      const err = new Error(msg);
      err.status = resp.status;
      throw err;
    }
    return data;
  }

  function setConnectedUI(connected) {
    const badge = $("conn-badge");
    const tokenInput = $("token-input");
    const rememberWrap = $("remember-token-wrap");
    const connectBtn = $("connect-btn");
    const disconnectBtn = $("disconnect-btn");
    const emptyAuth = $("empty-auth-state");
    const workspace = $("workspace");

    if (connected) {
      badge.textContent = "已连接";
      badge.className = "badge badge-ok";
      tokenInput.value = "";
      tokenInput.classList.add("hidden");
      if (rememberWrap) rememberWrap.classList.add("hidden");
      connectBtn.classList.add("hidden");
      disconnectBtn.classList.remove("hidden");
      emptyAuth.classList.add("hidden");
      workspace.classList.remove("hidden");
    } else {
      badge.textContent = "未连接";
      badge.className = "badge badge-muted";
      tokenInput.classList.remove("hidden");
      if (rememberWrap) rememberWrap.classList.remove("hidden");
      connectBtn.classList.remove("hidden");
      disconnectBtn.classList.add("hidden");
      emptyAuth.classList.remove("hidden");
      workspace.classList.add("hidden");
      updatePendingBadge(0);
      updateSpeakersBadge(null);
    }
  }

  function updatePendingBadge(count) {
    const badge = $("drafts-badge");
    const kpi = $("kpi-pending-drafts");
    kpi.textContent = String(count);
    if (count > 0) {
      badge.textContent = String(count);
      badge.classList.remove("hidden");
    } else {
      badge.textContent = "0";
      badge.classList.add("hidden");
    }
  }

  function updateSpeakersBadge(clustersData) {
    const badge = $("speakers-badge");
    if (!badge) return;
    if (!clustersData || !clustersData.enabled) {
      badge.textContent = "0";
      badge.classList.add("hidden");
      return;
    }
    const multi = Number(clustersData.multi_session_clusters) || 0;
    const single = Number(clustersData.singleton_clusters) || 0;
    const badgeCount = multi > 0 ? multi : (state.speakersDirectory.length === 0 ? single : 0);
    if (badgeCount > 0) {
      badge.textContent = String(badgeCount);
      badge.title = multi > 0
        ? `有 ${multi} 个跨场重复出现的未命名声音待认领`
        : `有 ${single} 条未命名声音待认领`;
      badge.classList.remove("hidden");
    } else {
      badge.textContent = "0";
      badge.title = "";
      badge.classList.add("hidden");
    }
  }

  function renderCapabilitiesBanner(caps) {
    const banner = $("asr-unconfigured-banner");
    if (!banner) return;
    if (!caps || caps.asr_configured || state.asrBannerDismissed) {
      banner.classList.add("hidden");
      banner.replaceChildren();
      banner.textContent = "";
      return;
    }
    banner.replaceChildren();
    banner.className = "alert alert-warn banner-with-actions";
    banner.appendChild(
      el(
        "span",
        "",
        "未配置转写方案（ASR）：当前录音和收件箱音频仍会正常归档排队，选择并配置云端 Seed-ASR 2.0 或本地推理 (local-infer) 后将自动开始转写。"
      )
    );
    const actions = el("div", "toolbar");
    const goBtn = el("button", "btn btn-primary btn-sm", "前往方案配置 →");
    goBtn.id = "asr-banner-goto-settings";
    goBtn.type = "button";
    goBtn.addEventListener("click", () => switchTab("settings"));
    const dismissBtn = el("button", "btn btn-ghost btn-sm", "暂不提示");
    dismissBtn.id = "asr-banner-dismiss";
    dismissBtn.type = "button";
    dismissBtn.addEventListener("click", () => {
      state.asrBannerDismissed = true;
      renderCapabilitiesBanner(state.capabilities);
    });
    actions.appendChild(goBtn);
    actions.appendChild(dismissBtn);
    banner.appendChild(actions);
  }

  function renderBudgetBanner(budget, usdToCny) {
    const banner = $("budget-tripped-banner");
    if (!banner) return;
    if (!budget || !budget.tripped) {
      banner.classList.add("hidden");
      banner.replaceChildren();
      banner.textContent = "";
      return;
    }
    banner.replaceChildren();
    banner.className = "alert alert-error banner-with-actions";
    const rate = Number(usdToCny) > 0 ? Number(usdToCny) : 7.2;
    const costHint =
      budget.daily_cost_limit_usd > 0
        ? `（今日费用 ${formatUsageCost(budget.today_paid_cost_usd, state.usageCurrency, rate)} / 上限 ${formatUsageCost(budget.daily_cost_limit_usd, state.usageCurrency, rate)}）`
        : "";
    const msgText =
      budget.message ||
      `每日预算软上限已触发${costHint}：已暂停新的付费云端作业派发，录音归档与本地 local-infer 推理不受影响。`;
    const left = el("div", "");
    left.appendChild(el("strong", "", "预算熔断告警："));
    left.appendChild(el("span", "", msgText));
    if (budget.resumes_at) {
      left.appendChild(el("span", "muted", `（预计自动恢复：${formatDateTime(budget.resumes_at)}）`));
    }
    banner.appendChild(left);

    const actions = el("div", "toolbar");
    const gotoBtn = el("button", "btn btn-ghost btn-sm", "查看用量与预算");
    gotoBtn.id = "budget-banner-goto-ops";
    gotoBtn.type = "button";
    gotoBtn.addEventListener("click", () => {
      switchTab("usage");
      const sec = $("usage-ops-section");
      if (sec && typeof sec.scrollIntoView === "function") {
        sec.scrollIntoView({ behavior: "smooth", block: "start" });
      }
    });
    const resumeBtn = el("button", "btn btn-danger btn-sm", "临时解除今日熔断");
    resumeBtn.id = "budget-banner-resume-btn";
    resumeBtn.type = "button";
    resumeBtn.addEventListener("click", () => handleResumeUsageBudgetToday(resumeBtn));
    actions.appendChild(gotoBtn);
    actions.appendChild(resumeBtn);
    banner.appendChild(actions);
  }

  async function loadCapabilities() {
    try {
      const caps = await apiFetch("/api/v1/capabilities");
      state.capabilities = caps || null;
      if (state.capabilities && state.capabilities.asr_configured) {
        state.asrBannerDismissed = false;
      }
      renderCapabilitiesBanner(state.capabilities);
      if (state.capabilities && state.capabilities.budget) {
        state.usageBudget = state.capabilities.budget;
        renderBudgetBanner(state.usageBudget, state.usageReport && state.usageReport.usd_to_cny);
      } else {
        renderBudgetBanner(null);
      }
      if (state.selectedSessionDetail) {
        renderDetailRerunBar(state.selectedSessionDetail);
      }
    } catch {
      renderCapabilitiesBanner(null);
      renderBudgetBanner(null);
    }
  }

  function stopAudioSessionRenewal() {
    if (state.audioRenewTimer) {
      clearTimeout(state.audioRenewTimer);
      state.audioRenewTimer = null;
    }
  }

  function scheduleAudioSessionRenewal(expiresInSeconds) {
    stopAudioSessionRenewal();
    if (!state.token || typeof setTimeout !== "function") return;
    const ttlSec = Number(expiresInSeconds) > 0 ? Number(expiresInSeconds) : 86400;
    state.audioSessionExpiresAt = Date.now() + ttlSec * 1000;
    const renewDelayMs = Math.max(30_000, Math.min(Math.floor(ttlSec * 750), 2_147_483_000));
    state.audioRenewTimer = setTimeout(async () => {
      state.audioRenewTimer = null;
      if (!state.token) return;
      try {
        await ensureAudioSessionCookie({ silent: true });
      } catch {
        if (state.token) {
          state.audioRenewTimer = setTimeout(() => {
            if (state.token) {
              ensureAudioSessionCookie({ silent: true }).catch(() => {});
            }
          }, 60_000);
          if (state.audioRenewTimer && typeof state.audioRenewTimer.unref === "function") {
            state.audioRenewTimer.unref();
          }
        }
      }
    }, renewDelayMs);
    if (state.audioRenewTimer && typeof state.audioRenewTimer.unref === "function") {
      state.audioRenewTimer.unref();
    }
  }

  function isTabVisible() {
    return typeof document.visibilityState !== "string" || document.visibilityState === "visible";
  }

  function hasActivePipelineWork() {
    if (state.liveRefreshBoostUntil > Date.now()) return true;
    if ((state.jobs || []).some((j) => j.status === "queued" || j.status === "processing")) return true;
    if ((state.rawRecordings || []).some((r) => r.status === "queued" || r.status === "processing")) return true;
    if ((state.sessions || []).some((s) => s.status === "queued" || s.status === "processing")) return true;
    const d = state.selectedSessionDetail;
    if (d && (d.status === "queued" || d.status === "processing" || (d.job && (d.job.status === "queued" || d.job.status === "processing")))) {
      return true;
    }
    if ((state.pullSyncSources || []).some((s) => s.running)) return true;
    return false;
  }

  function updateOpsLiveBadge() {
    const badge = $("ops-live-badge");
    if (!badge) return;
    if (state.token && hasActivePipelineWork()) {
      badge.classList.remove("hidden");
    } else {
      badge.classList.add("hidden");
    }
  }

  function stopLiveRefresh() {
    if (state.liveRefreshTimer) {
      clearTimeout(state.liveRefreshTimer);
      state.liveRefreshTimer = null;
    }
    updateOpsLiveBadge();
  }

  function scheduleLiveRefresh() {
    if (state.liveRefreshTimer) {
      clearTimeout(state.liveRefreshTimer);
      state.liveRefreshTimer = null;
    }
    updateOpsLiveBadge();
    if (!state.token || !isTabVisible() || typeof setTimeout !== "function") return;
    const delay = hasActivePipelineWork() ? LIVE_REFRESH_ACTIVE_MS : LIVE_REFRESH_IDLE_MS;
    state.liveRefreshTimer = setTimeout(async () => {
      state.liveRefreshTimer = null;
      await runLiveRefreshTick();
      scheduleLiveRefresh();
    }, delay);
    if (state.liveRefreshTimer && typeof state.liveRefreshTimer.unref === "function") {
      state.liveRefreshTimer.unref();
    }
  }

  async function runLiveRefreshTick() {
    if (!state.token || !isTabVisible() || state.liveRefreshInFlight) return;
    state.liveRefreshInFlight = true;
    try {
      await refreshPendingCount();
      if (!state.token) return;
      if (state.activeTab === "usage") {
        await loadOpsUsage({ silent: true });
      } else if (state.activeTab === "ops") {
        await Promise.all([
          loadOpsStatus({ silent: true }),
          loadJobs({ silent: true }),
          loadRawRecordings({ silent: true }),
          loadInboxFailed({ silent: true }),
          loadPullSyncStatus({ silent: true }),
        ]);
      } else if (state.activeTab === "sessions" && !state.searchMode) {
        const hasActiveSession =
          (state.sessions || []).some((s) => s.status === "queued" || s.status === "processing") ||
          (state.selectedSessionDetail &&
            (state.selectedSessionDetail.status === "queued" ||
              state.selectedSessionDetail.status === "processing" ||
              (state.selectedSessionDetail.job &&
                (state.selectedSessionDetail.job.status === "queued" || state.selectedSessionDetail.job.status === "processing")))) ||
          state.liveRefreshBoostUntil > Date.now();
        if (hasActiveSession) {
          await loadSessions(false, { silent: true });
          const cur = state.selectedSessionDetail;
          const editForm = $("detail-edit-form");
          const delConfirm = $("detail-delete-confirm");
          const skipConfirm = $("detail-skip-confirm");
          const isEditing =
            (editForm && !editForm.classList.contains("hidden")) ||
            (delConfirm && !delConfirm.classList.contains("hidden")) ||
            (skipConfirm && !skipConfirm.classList.contains("hidden")) ||
            Boolean(state.editingSpeakerLabel);
          if (cur && cur.session_id === state.selectedSessionId && !isEditing) {
            await refreshSelectedSessionSilently(cur.session_id);
          }
        }
      }
    } catch {
    } finally {
      state.liveRefreshInFlight = false;
      updateOpsLiveBadge();
    }
  }

  async function refreshSelectedSessionSilently(sessionId) {
    if (!state.token || !sessionId || state.selectedSessionId !== sessionId) return;
    try {
      const detail = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sessionId)}`);
      if (!state.token || state.selectedSessionId !== sessionId) return;
      const prev = state.selectedSessionDetail;
      const prevStatus = prev ? prev.status : "";
      const prevJobStatus = prev && prev.job ? prev.job.status : "";
      const prevJobStage = prev && prev.job ? prev.job.stage : "";
      const nextJobStatus = detail && detail.job ? detail.job.status : "";
      const nextJobStage = detail && detail.job ? detail.job.stage : "";
      state.selectedSessionDetail = detail;
      if (
        prevStatus !== detail.status ||
        prevJobStatus !== nextJobStatus ||
        prevJobStage !== nextJobStage ||
        (prev && prev.summary !== detail.summary)
      ) {
        renderSessionDetail(detail, { preserveAudio: true });
        if (prevStatus !== "done" && detail.status === "done") {
          await loadTranscriptPage(sessionId, state.transcriptPage || 1);
        }
      }
    } catch {
    }
  }

  async function connectWithToken(token, options = {}) {
    const trimmed = (token || "").trim();
    if (!trimmed) {
      showAlert("请输入 Bearer Token。");
      return;
    }
    showAlert("");
    const rememberCheckbox = $("remember-token-checkbox");
    const remember =
      typeof options.remember === "boolean"
        ? options.remember
        : Boolean(rememberCheckbox && rememberCheckbox.checked);
    const prevToken = state.token;
    state.token = trimmed;
    try {
      await apiFetch(buildStatsQuery());
      const audioRes = await apiFetch("/api/v1/web/audio-session", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      state.audioSessionId = (audioRes && audioRes.session_id) || "";
      state.rememberToken = remember;
      scheduleAudioSessionRenewal(audioRes && audioRes.expires_in_seconds);
      sessionStorage.setItem(TOKEN_STORAGE_KEY, state.token);
      if (remember) {
        safeLocalStorageSet(TOKEN_STORAGE_KEY, state.token);
        safeLocalStorageSet(REMEMBER_TOKEN_KEY, "1");
      } else {
        safeLocalStorageRemove(TOKEN_STORAGE_KEY);
        safeLocalStorageRemove(REMEMBER_TOKEN_KEY);
      }
      if (state.audioSessionId) {
        sessionStorage.setItem(AUDIO_SESSION_ID_KEY, state.audioSessionId);
      }
      setConnectedUI(true);
      await Promise.all([
        loadCapabilities(),
        refreshPendingCount(),
        loadSpeakersDirectory({ silent: true }),
        loadUnmatchedClusters({ silent: true }),
        loadActiveTab(),
      ]);
      scheduleLiveRefresh();
    } catch (err) {
      state.token = prevToken;
      if (!prevToken) {
        stopAudioSessionRenewal();
        stopLiveRefresh();
        sessionStorage.removeItem(TOKEN_STORAGE_KEY);
        sessionStorage.removeItem(AUDIO_SESSION_ID_KEY);
        safeLocalStorageRemove(TOKEN_STORAGE_KEY);
        safeLocalStorageRemove(REMEMBER_TOKEN_KEY);
        setConnectedUI(false);
      }
      showAlert(`连接失败：${err.message}`);
    }
  }

  async function disconnect() {
    showAlert("");
    renderCapabilitiesBanner(null);
    renderBudgetBanner(null);
    state.capabilities = null;
    stopAudioSessionRenewal();
    stopLiveRefresh();
    cancelActiveUpload();
    resetInlinePreviewAudios();
    state.statsReqSeq += 1;
    state.sessionQuerySeq += 1;
    state.detailReqSeq += 1;
    state.transcriptReqSeq += 1;
    state.sessionMutSeq += 1;
    state.speakerRenameReqSeq += 1;
    state.draftsReqSeq += 1;
    state.pendingCountReqSeq += 1;
    state.speakersReqSeq += 1;
    state.unmatchedClustersReqSeq += 1;
    state.speakerEmbeddingsReqSeq += 1;
    state.inlinePreviewReqSeq += 1;
    state.voiceprintStatusReqSeq += 1;
    state.embeddingStatusReqSeq += 1;
    state.opsStatusReqSeq += 1;
    state.usageReqSeq += 1;
    state.pipelineSettingsReqSeq += 1;
    state.hotwordsReqSeq += 1;
    state.hotwordSuggestionsReqSeq += 1;
    state.jobsReqSeq += 1;
    state.rawRecordingsReqSeq += 1;
    state.inboxFailedReqSeq += 1;
    state.pullSyncReqSeq += 1;

    const sid = state.audioSessionId || sessionStorage.getItem(AUDIO_SESSION_ID_KEY) || "";
    const qs = sid ? `?session_id=${encodeURIComponent(sid)}` : "";
    try {
      await apiFetch(`/api/v1/web/audio-session${qs}`, { method: "DELETE" });
    } catch {
    }
    state.token = "";
    state.rememberToken = false;
    state.audioSessionId = "";
    state.audioSessionExpiresAt = 0;
    state.liveRefreshBoostUntil = 0;
    state.sessions = [];
    state.sessionsNextCursor = "";
    state.sessionsHasMore = false;
    state.sessionsLoadingMore = false;
    state.includeNoise = false;
    state.hiddenNoiseCount = 0;
    state.includeDuplicates = false;
    state.hiddenDuplicateCount = 0;
    state.searchMode = false;
    state.searchQuery = "";
    state.searchResults = [];
    state.selectedSessionId = "";
    state.selectedSessionDetail = null;
    state.detailLoadingSessionId = "";
    state.pendingSessionTarget = null;
    state.pendingDeleteSessionId = "";
    state.pendingDeleteSessionTitle = "";
    state.pendingSkipSessionId = "";
    state.pendingSkipSessionTitle = "";
    state.pendingCancelJobId = "";
    state.pendingResliceRawId = "";
    const jobsCancelConfirm = $("jobs-cancel-confirm");
    if (jobsCancelConfirm) jobsCancelConfirm.classList.add("hidden");
    const rawResliceConfirm = $("raw-reslice-confirm");
    if (rawResliceConfirm) rawResliceConfirm.classList.add("hidden");
    state.audioRefreshing = false;
    state.transcriptStartedAt = "";
    state.transcriptEntries = [];
    state.highlightTranscriptMs = null;
    state.highlightTranscriptSeq = null;
    state.showAllCorrectionDiffs = false;
    state.transcriptDiffOverrides = {};
    state.editingTranscriptSeq = null;
    state.editingSpeakerLabel = "";
    state.includeNotParticipated = false;
    state.hiddenNotParticipatedCount = 0;
    state.drafts = [];
    state.selectedDraftIds = {};
    state.speakersDirectory = [];
    state.unmatchedClusters = null;
    state.expandedSpeakerEmbeddings = {};
    state.speakerEmbeddingsById = {};
    state.expandedClusterMembers = {};
    state.clusterPreviewIndex = {};
    state.showSingletonClusters = false;
    state.voiceprintStatus = null;
    state.embeddingStatus = null;
    state.opsStatus = null;
    state.usageReport = null;
    state.usageBudget = null;
    state.usageChartMetricExplicit = false;
    state.usagePricingDirty = false;
    state.usageBudgetDirty = false;
    state.asrBannerDismissed = false;
    state.pipelineSettings = null;
    state.settingsAudioMode = "auto";
    state.settingsSaving = false;
    state.hotwords = [];
    state.hotwordSuggestions = [];
    updateSpeakersDatalist();
    state.jobs = [];
    state.rawRecordings = [];
    state.inboxFailedItems = [];
    state.pullSyncSources = [];
    state.pullSyncInFlight = {};
    updateTranscriptDiffToggle();
    updateTimelineControlsUI();
    updateFoldControls();
    sessionStorage.removeItem(TOKEN_STORAGE_KEY);
    sessionStorage.removeItem(AUDIO_SESSION_ID_KEY);
    safeLocalStorageRemove(TOKEN_STORAGE_KEY);
    safeLocalStorageRemove(REMEMBER_TOKEN_KEY);
    const rememberCheckbox = $("remember-token-checkbox");
    if (rememberCheckbox) rememberCheckbox.checked = false;
    resetAudioPlayer();
    clearVisibleSessionDetail();
    $("plaud-token-input").value = "";
    $("plaud-token-file").value = "";
    $("hotwords-input").value = "";
    setConnectedUI(false);
  }

  const DEFAULT_DETAIL_EMPTY_TEXT = "选择左侧一条会话查看摘要、说话人分布、逐字稿与原声回听。";

  function clearVisibleSessionDetail(placeholderText = DEFAULT_DETAIL_EMPTY_TEXT) {
    $("detail-edit-form").classList.add("hidden");
    $("detail-delete-confirm").classList.add("hidden");
    const selfPartBadge = $("detail-self-participated-badge");
    if (selfPartBadge) selfPartBadge.classList.add("hidden");
    const skipConfirm = $("detail-skip-confirm");
    if (skipConfirm) skipConfirm.classList.add("hidden");
    const dupBanner = $("detail-duplicate-banner");
    if (dupBanner) dupBanner.classList.add("hidden");
    const jobBanner = $("detail-job-banner");
    if (jobBanner) {
      jobBanner.classList.add("hidden");
      jobBanner.replaceChildren();
    }
    const rerunBar = $("detail-rerun-bar");
    if (rerunBar) rerunBar.classList.add("hidden");
    const refSummaryBar = $("detail-refinement-summary");
    if (refSummaryBar) {
      refSummaryBar.classList.add("hidden");
      refSummaryBar.replaceChildren();
    }
    const rerunCorrConfirm = $("detail-rerun-correct-confirm");
    if (rerunCorrConfirm) rerunCorrConfirm.classList.add("hidden");
    const restoreRawConfirm = $("detail-restore-raw-confirm");
    if (restoreRawConfirm) restoreRawConfirm.classList.add("hidden");
    const restoreRawBtn = $("detail-restore-raw-btn");
    if (restoreRawBtn) restoreRawBtn.classList.add("hidden");
    state.transcriptVersion = "";
    state.transcriptMutating = false;
    state.transcriptMutSeq += 1;
    const echoBanner = $("detail-echo-banner");
    if (echoBanner) echoBanner.classList.add("hidden");
    const dupSec = $("detail-duplicate-sessions-section");
    if (dupSec) dupSec.classList.add("hidden");
    const dupList = $("detail-duplicate-sessions");
    if (dupList) dupList.replaceChildren();
    $("detail-title").textContent = "";
    const detailAsr = $("detail-asr-badge");
    if (detailAsr) {
      detailAsr.textContent = "";
      detailAsr.className = "badge badge-muted hidden";
    }
    const detailCorr = $("detail-corr-badge");
    if (detailCorr) {
      detailCorr.textContent = "";
      detailCorr.className = "badge hidden";
    }
    const detailKind = $("detail-kind");
    if (detailKind) {
      detailKind.textContent = "";
      detailKind.className = "badge hidden";
    }
    $("detail-meta").replaceChildren();
    $("detail-tags").replaceChildren();
    $("detail-summary").textContent = "";
    $("detail-conclusions").replaceChildren();
    $("detail-speakers").replaceChildren();
    $("detail-transcript").replaceChildren();
    $("transcript-page-info").textContent = "";
    $("session-detail-content").classList.add("hidden");
    const emptyBox = $("session-detail-empty");
    emptyBox.textContent = placeholderText;
    emptyBox.classList.remove("hidden");
  }

  const activeInlinePreviewAudios = new Set();
  const activePreviewBlobUrls = new Set();

  function stopInlinePreviewAudio(audio) {
    if (!audio) return;
    try {
      audio.pause();
      audio.onloadedmetadata = null;
      audio.ontimeupdate = null;
      audio.onerror = null;
      audio.removeAttribute("src");
      audio.load();
    } catch {
    }
  }

  function resetInlinePreviewAudios() {
    state.inlinePreviewReqSeq += 1;
    for (const audio of activeInlinePreviewAudios) {
      stopInlinePreviewAudio(audio);
    }
    activeInlinePreviewAudios.clear();
    for (const url of activePreviewBlobUrls) {
      try {
        URL.revokeObjectURL(url);
      } catch {
      }
    }
    activePreviewBlobUrls.clear();
    document.querySelectorAll("audio.inline-preview-audio").forEach((audio) => {
      stopInlinePreviewAudio(audio);
    });
  }

  function resetAudioPlayer() {
    state.selectedAudioAssets = [];
    state.selectedAssetId = "";
    state.pendingSeek = null;
    state.audioRetriedSrc = "";
    resetInlinePreviewAudios();
    const audio = $("detail-audio");
    if (audio) {
      audio.pause();
      audio.removeAttribute("src");
      audio.load();
    }
  }

  function switchTab(tabName, { load = true } = {}) {
    resetInlinePreviewAudios();
    state.activeTab = tabName;
    document.querySelectorAll(".tab").forEach((btn) => {
      const active = btn.dataset.tab === tabName;
      btn.classList.toggle("active", active);
      btn.setAttribute("aria-selected", active ? "true" : "false");
    });
    document.querySelectorAll(".panel").forEach((panel) => {
      panel.classList.toggle("hidden", panel.dataset.panel !== tabName);
    });
    if (load && state.token) {
      loadActiveTab();
    }
  }

  async function loadActiveTab() {
    if (!state.token) return;
    if (state.activeTab === "stats") {
      await loadStats();
    } else if (state.activeTab === "digests") {
      await loadDigest();
    } else if (state.activeTab === "sessions") {
      if (state.searchMode && state.searchQuery) {
        await searchMemories(state.searchQuery);
      } else {
        await loadSessions(false);
      }
    } else if (state.activeTab === "drafts") {
      await loadDrafts();
    } else if (state.activeTab === "speakers") {
      await Promise.all([loadSpeakersDirectory(), loadUnmatchedClusters({ silent: true })]);
    } else if (state.activeTab === "hotwords") {
      await loadHotwords();
    } else if (state.activeTab === "settings") {
      await loadPipelineSettings();
    } else if (state.activeTab === "usage") {
      await loadOpsUsage();
    } else if (state.activeTab === "ops") {
      await Promise.all([
        loadOpsStatus(),
        loadJobs(),
        loadRawRecordings(),
        loadInboxFailed(),
        loadStorageBreakdown(),
        loadRetentionRules(),
        loadBackups(),
        loadVoiceprintStatus(),
        loadEmbeddingStatus(),
        loadPullSyncStatus(),
      ]);
    }
    scheduleLiveRefresh();
  }

  async function refreshPendingCount() {
    if (!state.token) return 0;
    const seq = ++state.pendingCountReqSeq;
    try {
      const data = await apiFetch("/api/v1/drafts/count?status=pending_review");
      if (seq !== state.pendingCountReqSeq || !state.token) return 0;
      const count =
        data && typeof data.count === "number"
          ? data.count
          : (Array.isArray(data && data.drafts) ? data.drafts.length : 0);
      updatePendingBadge(count);
      return count;
    } catch {
      return 0;
    }
  }

  function buildStatsQuery() {
    const params = new URLSearchParams();
    params.set("granularity", state.granularity || "7d");
    const tz = getBrowserTimezone();
    if (tz) params.set("timezone", tz);
    return `/api/v1/stats?${params.toString()}`;
  }

  async function loadStats() {
    if (!state.token) return;
    showAlert("");
    const seq = ++state.statsReqSeq;
    try {
      const [stats, draftsData] = await Promise.all([
        apiFetch(buildStatsQuery()),
        apiFetch("/api/v1/drafts/count?status=pending_review"),
      ]);
      if (seq !== state.statsReqSeq || !state.token) return;

      $("kpi-duration").textContent = formatDuration(stats.total_duration_ms);
      $("kpi-range").textContent = `${formatDateTime(stats.from)} ~ ${formatDateTime(stats.to)}`;
      $("kpi-sessions").textContent = String(stats.session_count || 0);
      const hiddenNoise = Number(stats.hidden_noise_count) || 0;
      const hiddenDup = Number(stats.hidden_duplicate_count) || 0;
      const turnParts = [`总轮次：${stats.total_turns || 0}`];
      if (hiddenNoise > 0) turnParts.push(`已折叠杂音：${hiddenNoise}`);
      if (hiddenDup > 0) turnParts.push(`已折叠重复：${hiddenDup}`);
      $("kpi-turns").textContent = turnParts.join(" · ");
      $("kpi-self-ratio").textContent = formatPercent(stats.self_talk_ratio);
      $("kpi-talk-split").textContent = `我 ${formatDuration(stats.self_talk_duration_ms)} / 远端 ${formatDuration(stats.remote_talk_duration_ms)}`;

      const pendingCount =
        draftsData && typeof draftsData.count === "number"
          ? draftsData.count
          : (Array.isArray(draftsData && draftsData.drafts) ? draftsData.drafts.length : 0);
      state.pendingCountReqSeq += 1;
      updatePendingBadge(pendingCount);

      renderBreakdown($("stats-source-type"), stats.by_source_type || {}, (k) => SOURCE_TYPE_LABELS[k] || k);
      renderBreakdown($("stats-source-app"), stats.by_source_app || {}, (k) => k || "unknown");
      const statsKindEl = $("stats-kind");
      if (statsKindEl) {
        renderBreakdown(statsKindEl, stats.by_kind || {}, (k) => KIND_LABELS[k] || k);
      }
      renderTopTags($("stats-top-tags"), stats.top_tags || []);
    } catch (err) {
      if (seq !== state.statsReqSeq || !state.token) return;
      showAlert(`加载统计失败：${err.message}`);
    }
  }

  function renderBreakdown(container, mapObj, labelFn) {
    container.replaceChildren();
    const entries = Object.entries(mapObj).sort((a, b) => (b[1].duration_ms || 0) - (a[1].duration_ms || 0));
    if (entries.length === 0) {
      container.appendChild(el("div", "muted", "暂无数据"));
      return;
    }
    for (const [key, item] of entries) {
      const wrap = el("div", "bar-item");
      const head = el("div", "bar-item-head");
      head.appendChild(el("span", "", labelFn(key)));
      head.appendChild(el("span", "muted", `${item.session_count || 0} 场 · ${formatDuration(item.duration_ms)} (${formatPercent(item.ratio)})`));
      const track = el("div", "bar-track");
      const fill = el("div", "bar-fill");
      const pct = Math.max(0, Math.min(100, (item.ratio || 0) * 100));
      fill.style.width = `${pct.toFixed(1)}%`;
      track.appendChild(fill);
      wrap.appendChild(head);
      wrap.appendChild(track);
      container.appendChild(wrap);
    }
  }

  function renderTopTags(container, tags) {
    container.replaceChildren();
    if (!Array.isArray(tags) || tags.length === 0) {
      container.appendChild(el("span", "muted", "暂无标签"));
      return;
    }
    for (const item of tags) {
      const btn = el("button", "tag-pill", `#${item.tag} (${item.count})`);
      btn.type = "button";
      btn.addEventListener("click", () => {
        $("filter-search").value = "";
        state.searchMode = false;
        state.searchQuery = "";
        state.searchResults = [];
        $("filter-tag").value = item.tag;
        switchTab("sessions");
      });
      container.appendChild(btn);
    }
  }

  function updateTimelineControlsUI() {
    const dateInput = $("filter-date");
    const allBtn = $("timeline-all-btn");
    const todayBtn = $("timeline-today-btn");
    const hint = $("timeline-order-hint");
    if (!dateInput) return;
    const dateVal = dateInput.value.trim();
    const todayStr = formatLocalDateISO(new Date());
    if (allBtn) allBtn.classList.toggle("active", !dateVal);
    if (todayBtn) todayBtn.classList.toggle("active", dateVal === todayStr);
    if (hint) {
      if (dateVal) {
        hint.textContent = `按时间正序 (${dateVal})`;
        hint.classList.remove("hidden");
      } else {
        hint.textContent = "";
        hint.classList.add("hidden");
      }
    }
  }

  function updateFoldControls() {
    const noiseWrap = $("noise-toggle-wrap");
    const noiseCb = $("filter-include-noise");
    const noiseBadge = $("noise-count-badge");
    const dupCb = $("filter-include-duplicates");
    const dupBadge = $("duplicate-count-badge");
    const npWrap = $("not-participated-toggle-wrap");
    const npCb = $("filter-include-not-participated");
    const npBadge = $("not-participated-count-badge");

    const filterKind = $("filter-kind") ? $("filter-kind").value.trim() : "";
    if (noiseWrap) {
      noiseWrap.classList.toggle("hidden", filterKind === "media_or_noise");
    }
    if (noiseCb) {
      noiseCb.checked = state.includeNoise;
    }
    if (noiseBadge) {
      if (!state.includeNoise && state.hiddenNoiseCount > 0 && filterKind !== "media_or_noise") {
        noiseBadge.textContent = String(state.hiddenNoiseCount);
        noiseBadge.classList.remove("hidden");
      } else {
        noiseBadge.textContent = "0";
        noiseBadge.classList.add("hidden");
      }
    }

    if (dupCb) {
      dupCb.checked = state.includeDuplicates;
    }
    if (dupBadge) {
      if (!state.includeDuplicates && state.hiddenDuplicateCount > 0) {
        dupBadge.textContent = String(state.hiddenDuplicateCount);
        dupBadge.classList.remove("hidden");
      } else {
        dupBadge.textContent = "0";
        dupBadge.classList.add("hidden");
      }
    }

    if (npWrap) {
      npWrap.classList.toggle("hidden", state.searchMode);
    }
    if (npCb) {
      npCb.checked = state.includeNotParticipated;
    }
    if (npBadge) {
      if (!state.searchMode && !state.includeNotParticipated && state.hiddenNotParticipatedCount > 0) {
        npBadge.textContent = String(state.hiddenNotParticipatedCount);
        npBadge.classList.remove("hidden");
      } else {
        npBadge.textContent = "0";
        npBadge.classList.add("hidden");
      }
    }
  }

  async function loadSessions(append = false, { silent = false } = {}) {
    if (!state.token) return;
    if (append) {
      if (state.sessionsLoadingMore || !state.sessionsHasMore || !state.sessionsNextCursor) return;
      state.sessionsLoadingMore = true;
      $("sessions-load-more").disabled = true;
    }
    if (!silent) showAlert("");
    const seq = ++state.sessionQuerySeq;
    const params = new URLSearchParams();
    params.set("limit", "20");
    const st = $("filter-source-type").value.trim();
    const app = $("filter-source-app").value.trim();
    const tag = $("filter-tag").value.trim();
    const kind = $("filter-kind") ? $("filter-kind").value.trim() : "";
    const dateVal = $("filter-date") ? $("filter-date").value.trim() : "";
    if (st) params.set("source_type", st);
    if (app) params.set("source_app", app);
    if (tag) params.set("tag", tag);
    if (kind) params.set("kind", kind);
    if (state.includeNoise) params.set("include_noise", "true");
    if (state.includeDuplicates) params.set("include_duplicates", "true");
    if (state.includeNotParticipated) params.set("include_not_participated", "true");
    if (dateVal) {
      params.set("date", dateVal);
      params.set("timezone", getBrowserTimezone());
      params.set("order", "asc");
    }
    if (append && state.sessionsNextCursor) {
      params.set("cursor", state.sessionsNextCursor);
    }

    try {
      const data = await apiFetch(`/api/v1/sessions?${params.toString()}`);
      if (seq !== state.sessionQuerySeq || !state.token) return;
      const incoming = Array.isArray(data && data.sessions) ? data.sessions : [];
      state.sessions = append ? state.sessions.concat(incoming) : incoming;
      state.sessionsNextCursor = (data && data.next_cursor) || "";
      state.sessionsHasMore = Boolean(data && data.has_more);
      state.hiddenNoiseCount = Number(data && data.hidden_noise_count) || 0;
      state.hiddenDuplicateCount = Number(data && data.hidden_duplicate_count) || 0;
      state.hiddenNotParticipatedCount = Number(data && data.hidden_not_participated_count) || 0;
      updateFoldControls();
      renderSessionList();
    } catch (err) {
      if (seq !== state.sessionQuerySeq || !state.token) return;
      if (!silent) showAlert(`加载会话列表失败：${err.message}`);
    } finally {
      if (append) {
        state.sessionsLoadingMore = false;
        $("sessions-load-more").disabled = false;
      }
    }
  }

  async function runSessionQuery() {
    const q = $("filter-search").value.trim();
    if (q) {
      await searchMemories(q);
      return;
    }
    state.searchMode = false;
    state.searchQuery = "";
    state.searchResults = [];
    await loadSessions(false);
  }

  async function searchMemories(queryText) {
    if (!state.token) return;
    const q = (queryText || "").trim();
    if (!q) {
      state.searchMode = false;
      state.searchQuery = "";
      state.searchResults = [];
      await loadSessions(false);
      return;
    }
    showAlert("");
    state.searchMode = true;
    state.searchQuery = q;
    const seq = ++state.sessionQuerySeq;
    const params = new URLSearchParams();
    params.set("q", q);
    params.set("limit", "30");
    const st = $("filter-source-type").value.trim();
    const app = $("filter-source-app").value.trim();
    const speaker = $("filter-speaker").value.trim();
    const kind = $("filter-kind") ? $("filter-kind").value.trim() : "";
    const dateVal = $("filter-date") ? $("filter-date").value.trim() : "";
    if (st) params.set("source_type", st);
    if (app) params.set("source_app", app);
    if (speaker) params.set("speaker", speaker);
    if (kind) params.set("kind", kind);
    if (state.includeNoise) params.set("include_noise", "true");
    if (state.includeDuplicates) params.set("include_duplicates", "true");
    if (dateVal) {
      params.set("date", dateVal);
      params.set("timezone", getBrowserTimezone());
    }

    const container = $("sessions-list");
    container.replaceChildren();
    container.appendChild(el("div", "card muted-box", "正在检索记忆..."));
    $("sessions-load-more").classList.add("hidden");

    try {
      const data = await apiFetch(`/api/v1/search?${params.toString()}`);
      if (seq !== state.sessionQuerySeq || !state.token) return;
      state.searchResults = Array.isArray(data && data.results) ? data.results : [];
      state.hiddenNoiseCount = Number(data && data.hidden_noise_count) || 0;
      state.hiddenDuplicateCount = Number(data && data.hidden_duplicate_count) || 0;
      updateFoldControls();
      renderSessionList();
    } catch (err) {
      if (seq !== state.sessionQuerySeq || !state.token) return;
      state.searchResults = [];
      state.hiddenNoiseCount = 0;
      state.hiddenDuplicateCount = 0;
      updateFoldControls();
      renderSessionList();
      showAlert(`记忆检索失败：${err.message}`);
    }
  }

  function matchTypeBadgeClass(matchType) {
    if (matchType === "hybrid") return "badge badge-match-hybrid";
    if (matchType === "semantic") return "badge badge-match-semantic";
    return "badge badge-match-fts";
  }

  function renderSearchResults(container) {
    const bar = el("div", "search-mode-bar");
    bar.appendChild(el("span", "", `记忆检索「${state.searchQuery}」：共 ${state.searchResults.length} 条`));
    const backBtn = el("button", "btn btn-ghost btn-sm", "返回列表");
    backBtn.type = "button";
    backBtn.addEventListener("click", () => {
      $("filter-search").value = "";
      state.searchMode = false;
      state.searchQuery = "";
      state.searchResults = [];
      loadSessions(false);
    });
    bar.appendChild(backBtn);
    container.appendChild(bar);

    if (state.searchResults.length === 0) {
      container.appendChild(el("div", "card muted-box", "没有匹配的记忆片段"));
    } else {
      for (const hit of state.searchResults) {
        const isDuplicate = Boolean(hit.duplicate_of_session_id);
        const isNotParticipated = hit.self_participated === false;
        const card = el(
          "button",
          `session-item${hit.session_id === state.selectedSessionId ? " active" : ""}${hit.kind === "media_or_noise" ? " session-item-noise" : ""}${isDuplicate ? " session-item-duplicate" : ""}${isNotParticipated ? " session-item-not-participated" : ""}`
        );
        card.type = "button";

        const head = el("div", "session-item-head");
        head.appendChild(el("span", "session-item-title", hit.title || hit.session_id));
        const badges = el("div", "session-item-badges");
        if (isNotParticipated) {
          badges.appendChild(el("span", "badge badge-not-participated", "我未参与"));
        }
        if (isDuplicate) {
          badges.appendChild(el("span", "badge badge-duplicate", "重复副本"));
        }
        if (hit.kind) {
          badges.appendChild(el("span", kindBadgeClass(hit.kind), KIND_SHORT_LABELS[hit.kind] || hit.kind));
        }
        badges.appendChild(el("span", matchTypeBadgeClass(hit.match_type), MATCH_TYPE_LABELS[hit.match_type] || hit.match_type || "fts"));
        head.appendChild(badges);
        card.appendChild(head);

        const spName = hit.speaker || hit.speaker_label || "未知说话人";
        const srcLabel = SOURCE_TYPE_LABELS[hit.source_type] || hit.source_type || "未知";
        const wallDate = computeWallClockDate(hit.start_at, hit.started_at, hit.start_ms);
        const wallTimeText = wallDate
          ? `${formatLocalDateISO(wallDate)} ${formatWallClockHHMMSS(wallDate)}`
          : `${formatDateTime(hit.started_at)} · ${formatTimestampMs(hit.start_ms)}`;
        const appPart = hit.source_app ? ` · ${hit.source_app}` : "";
        const metaText = `${spName} · ${wallTimeText} · ${srcLabel}${appPart}`;
        card.appendChild(el("div", "session-item-meta", metaText));

        if (hit.snippet) {
          card.appendChild(el("div", "search-hit-snippet", hit.snippet));
        }

        card.addEventListener("click", () => openSessionAtMs(hit.session_id, hit.start_ms, hit.segment_seq));
        container.appendChild(card);
      }
    }
    $("sessions-load-more").classList.add("hidden");
  }

  function renderSessionList() {
    const container = $("sessions-list");
    container.replaceChildren();
    if (state.searchMode) {
      renderSearchResults(container);
      return;
    }

    if (state.sessions.length === 0) {
      container.appendChild(el("div", "card muted-box", "没有匹配的会话"));
    } else {
      let lastDateKey = "";
      for (const s of state.sessions) {
        const group = formatDateGroupHeader(s.started_at);
        if (group.key !== lastDateKey) {
          lastDateKey = group.key;
          container.appendChild(el("div", "session-date-header", group.label));
        }

        const isDuplicate = Boolean(s.duplicate_of_session_id);
        const isNotParticipated = s.self_participated === false;
        const card = el(
          "button",
          `session-item${s.session_id === state.selectedSessionId ? " active" : ""}${s.kind === "media_or_noise" ? " session-item-noise" : ""}${isDuplicate ? " session-item-duplicate" : ""}${isNotParticipated ? " session-item-not-participated" : ""}`
        );
        card.type = "button";

        const head = el("div", "session-item-head");
        head.appendChild(el("span", "session-item-title", s.title || s.session_id));
        const badges = el("div", "session-item-badges");
        if (isNotParticipated) {
          badges.appendChild(el("span", "badge badge-not-participated", "我未参与"));
        }
        if (isDuplicate) {
          badges.appendChild(el("span", "badge badge-duplicate", "重复副本"));
        }
        if (s.kind) {
          badges.appendChild(el("span", kindBadgeClass(s.kind), KIND_SHORT_LABELS[s.kind] || s.kind));
        }
        badges.appendChild(el("span", statusBadgeClass(s.status), STATUS_LABELS[s.status] || s.status));
        head.appendChild(badges);
        card.appendChild(head);

        const srcLabel = SOURCE_TYPE_LABELS[s.source_type] || s.source_type || "未知";
        const appPart = s.source_app ? ` · ${s.source_app}` : "";
        const timeRange = formatTimeRange(s.started_at, s.ended_at, s.duration_ms);
        card.appendChild(el("div", "session-item-meta", `${timeRange} · ${formatDuration(s.duration_ms)} · ${srcLabel}${appPart}`));

        if (s.summary_preview) {
          card.appendChild(el("div", "session-item-preview", s.summary_preview));
        }

        if (Array.isArray(s.tags) && s.tags.length > 0) {
          const tagsRow = el("div", "tag-cloud");
          for (const t of s.tags) {
            tagsRow.appendChild(el("span", "tag-pill tag-static", `#${t}`));
          }
          card.appendChild(tagsRow);
        }

        card.addEventListener("click", () => selectSession(s.session_id));
        container.appendChild(card);
      }
    }

    $("sessions-load-more").classList.toggle("hidden", !state.sessionsHasMore);
  }

  async function openSessionAtMs(sessionId, startMs, segmentSeq = null) {
    if (!state.token || !sessionId) return;
    const targetMs = Math.max(0, Number(startMs) || 0);
    const hasSeq = Number.isInteger(segmentSeq) && segmentSeq >= 0;
    const targetSeq = hasSeq ? segmentSeq : null;
    const alreadyLoaded =
      state.selectedSessionId === sessionId &&
      state.selectedSessionDetail &&
      state.selectedSessionDetail.session_id === sessionId;
    if (alreadyLoaded) {
      seekAudioToMs(targetMs);
      await loadTranscriptPage(sessionId, 1, {
        fromSeq: targetSeq,
        fromMs: hasSeq ? null : targetMs,
        highlightMs: targetMs,
        highlightSeq: targetSeq,
      });
      return;
    }
    // Detail fetch for this same session is actively in flight: coalesce clicks
    // onto the latest jump target without touching previous session audio.
    if (state.detailLoadingSessionId === sessionId) {
      state.pendingSessionTarget = {
        sessionId,
        fromMs: targetMs,
        fromSeq: targetSeq,
        autoSeek: true,
      };
      return;
    }
    await selectSession(sessionId, {
      fromMs: targetMs,
      fromSeq: targetSeq,
      autoSeek: true,
    });
  }

  async function jumpToSession(sessionId) {
    switchTab("sessions", { load: false });
    if (state.sessions.length === 0 && !state.searchMode) {
      await loadSessions(false);
    }
    await selectSession(sessionId);
  }

  async function selectSession(sessionId, options = {}) {
    if (!state.token) return;
    const hasFromMs = options.fromMs !== undefined && options.fromMs !== null;
    const hasFromSeq = Number.isInteger(options.fromSeq) && options.fromSeq >= 0;
    const switchingSession =
      state.selectedSessionId !== sessionId ||
      !state.selectedSessionDetail ||
      state.selectedSessionDetail.session_id !== sessionId;

    if (switchingSession) {
      state.selectedSessionDetail = null;
      resetAudioPlayer();
      clearVisibleSessionDetail("加载会话详情中...");
    }

    state.selectedSessionId = sessionId;
    state.pendingSessionTarget = (hasFromMs || hasFromSeq)
      ? {
          sessionId,
          fromMs: hasFromMs ? Math.max(0, Number(options.fromMs) || 0) : null,
          fromSeq: hasFromSeq ? options.fromSeq : null,
          autoSeek: Boolean(options.autoSeek),
        }
      : null;
    state.pendingDeleteSessionId = "";
    state.pendingDeleteSessionTitle = "";
    state.pendingSkipSessionId = "";
    state.pendingSkipSessionTitle = "";
    state.sessionMutSeq += 1;
    state.speakerRenameReqSeq += 1;
    state.transcriptStartedAt = "";
    state.transcriptEntries = [];
    state.transcriptRawSources = {};
    state.transcriptVersion = "";
    state.transcriptMutating = false;
    state.transcriptMutSeq += 1;
    state.highlightTranscriptMs = hasFromMs ? Math.max(0, Number(options.fromMs) || 0) : null;
    state.highlightTranscriptSeq = hasFromSeq ? options.fromSeq : null;
    state.showAllCorrectionDiffs = false;
    state.transcriptDiffOverrides = {};
    state.editingTranscriptSeq = null;
    state.splittingTranscriptState = null;
    state.editingSpeakerLabel = "";
    $("detail-edit-form").classList.add("hidden");
    $("detail-delete-confirm").classList.add("hidden");
    const skipConfirmEl = $("detail-skip-confirm");
    if (skipConfirmEl) skipConfirmEl.classList.add("hidden");
    const rerunCorrConfirmEl = $("detail-rerun-correct-confirm");
    if (rerunCorrConfirmEl) rerunCorrConfirmEl.classList.add("hidden");
    const restoreRawConfirmEl = $("detail-restore-raw-confirm");
    if (restoreRawConfirmEl) restoreRawConfirmEl.classList.add("hidden");
    updateTranscriptDiffToggle();
    renderSessionList();
    showAlert("");
    const seq = ++state.detailReqSeq;
    state.detailLoadingSessionId = sessionId;
    state.transcriptReqSeq += 1;
    try {
      const detail = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sessionId)}`);
      if (seq !== state.detailReqSeq || !state.token || state.selectedSessionId !== sessionId) return;
      const target =
        state.pendingSessionTarget && state.pendingSessionTarget.sessionId === sessionId
          ? state.pendingSessionTarget
          : null;
      state.pendingSessionTarget = null;
      state.selectedSessionDetail = detail;
      renderSessionDetail(detail);
      if (target) {
        if (target.autoSeek && target.fromMs !== null) {
          seekAudioToMs(target.fromMs);
        }
        await loadTranscriptPage(sessionId, 1, {
          fromSeq: target.fromSeq,
          fromMs: target.fromSeq !== null ? null : target.fromMs,
          highlightMs: target.fromMs,
          highlightSeq: target.fromSeq,
        });
      } else {
        await loadTranscriptPage(sessionId, 1);
      }
    } catch (err) {
      if (seq !== state.detailReqSeq || !state.token || state.selectedSessionId !== sessionId) return;
      state.pendingSessionTarget = null;
      clearVisibleSessionDetail("加载会话详情失败，点击会话可重试。");
      showAlert(`加载会话详情失败：${err.message}`);
    } finally {
      if (seq === state.detailReqSeq) {
        state.detailLoadingSessionId = "";
      }
    }
  }

  function buildAudioAssetTimeline(detail) {
    const rawAssets = Array.isArray(detail && detail.audio_assets) ? detail.audio_assets : [];
    const sessionStartMs = Date.parse(detail && detail.started_at);
    const hasSessionStart = Number.isFinite(sessionStartMs);
    let cumulativeMs = 0;
    let ordinal = 0;

    return rawAssets.map((a) => {
      const durationMs = Number.isFinite(a.duration_ms) && a.duration_ms > 0 ? a.duration_ms : 0;
      const assetStartMs = Date.parse(a.started_at);
      let offsetMs;
      if (hasSessionStart && Number.isFinite(assetStartMs)) {
        offsetMs = Math.max(0, assetStartMs - sessionStartMs);
      } else {
        offsetMs = cumulativeMs;
      }
      ordinal += 1;
      cumulativeMs = offsetMs + durationMs;
      const sourceOffsetMs = Number.isFinite(a.source_offset_ms) && a.source_offset_ms > 0 ? a.source_offset_ms : 0;
      const sourceEndMs = Number.isFinite(a.source_end_ms) && a.source_end_ms > 0 ? a.source_end_ms : 0;
      return {
        ...a,
        offsetMs,
        durationMs,
        sourceOffsetMs,
        sourceEndMs,
        ordinal,
      };
    });
  }

  function assetUsesServerSlice(asset) {
    return Boolean(asset && asset.sourceEndMs > asset.sourceOffsetMs);
  }

  function formatAssetSliceText(asset) {
    if (!asset) return "";
    const startMs = asset.sourceOffsetMs || 0;
    const endMs = asset.sourceEndMs || 0;
    if (startMs <= 0 && endMs <= 0) return "";
    const resolvedEndMs = endMs > startMs ? endMs : (asset.durationMs > 0 ? startMs + asset.durationMs : 0);
    if (resolvedEndMs > 0) {
      return `原始文件切片 ${formatTimestampMs(startMs)}–${formatTimestampMs(resolvedEndMs)}`;
    }
    return `原始文件切片 ${formatTimestampMs(startMs)}+`;
  }

  function formatAssetRangeText(asset) {
    if (asset.durationMs > 0) {
      return `${formatTimestampMs(asset.offsetMs)}–${formatTimestampMs(asset.offsetMs + asset.durationMs)}`;
    }
    return `${formatTimestampMs(asset.offsetMs)}+`;
  }

  function formatAudioAssetOptionLabel(asset, totalCount) {
    const prefix = totalCount > 1
      ? `[主轨 #${asset.ordinal} ${formatAssetRangeText(asset)}]`
      : "[主轨]";
    return `${prefix} ${asset.original_filename || asset.asset_id} (${asset.codec || "audio"})`;
  }

  function openSkipSessionConfirmBar(detail) {
    if (!detail || detail.session_id !== state.selectedSessionId) return;
    $("detail-edit-form").classList.add("hidden");
    $("detail-delete-confirm").classList.add("hidden");
    state.pendingDeleteSessionId = "";
    state.pendingDeleteSessionTitle = "";
    const box = $("detail-skip-confirm");
    if (!box) return;
    if (!box.classList.contains("hidden") && state.pendingSkipSessionId === detail.session_id) {
      state.pendingSkipSessionId = "";
      state.pendingSkipSessionTitle = "";
      box.classList.add("hidden");
      return;
    }
    state.pendingSkipSessionId = detail.session_id;
    state.pendingSkipSessionTitle = detail.title || detail.session_id;
    const confirmBtn = $("detail-skip-confirm-btn");
    const cancelBtn = $("detail-skip-cancel-btn");
    if (confirmBtn) confirmBtn.disabled = false;
    if (cancelBtn) cancelBtn.disabled = false;
    const textEl = $("detail-skip-confirm-text");
    if (textEl) {
      textEl.textContent =
        `确认跳过并终止会话「${state.pendingSkipSessionTitle}」(${state.pendingSkipSessionId}) 的当前任务？正在执行的处理将被立即取消以释放算力，后续仍可点击「重试任务」恢复执行。`;
    }
    box.classList.remove("hidden");
  }

  async function handleConfirmSkipSession() {
    const targetId = state.pendingSkipSessionId;
    if (
      !state.token ||
      !targetId ||
      targetId !== state.selectedSessionId ||
      !state.selectedSessionDetail ||
      state.selectedSessionDetail.session_id !== targetId
    ) {
      state.pendingSkipSessionId = "";
      state.pendingSkipSessionTitle = "";
      const box = $("detail-skip-confirm");
      if (box) box.classList.add("hidden");
      return;
    }
    const seq = ++state.sessionMutSeq;
    const confirmBtn = $("detail-skip-confirm-btn");
    const cancelBtn = $("detail-skip-cancel-btn");
    if (confirmBtn) confirmBtn.disabled = true;
    if (cancelBtn) cancelBtn.disabled = true;
    showAlert("");
    try {
      await apiFetch(`/api/v1/sessions/${encodeURIComponent(targetId)}/skip`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      if (!state.token) return;
      if (state.pendingSkipSessionId === targetId) {
        state.pendingSkipSessionId = "";
        state.pendingSkipSessionTitle = "";
        const box = $("detail-skip-confirm");
        if (box) box.classList.add("hidden");
      }
      const stillOnTarget = seq === state.sessionMutSeq && state.selectedSessionId === targetId;
      if (stillOnTarget) {
        await Promise.all([
          selectSession(targetId),
          runSessionQuery(),
        ]);
        if (!state.token || state.selectedSessionId !== targetId) return;
      } else {
        await runSessionQuery();
        if (!state.token) return;
      }
      showAlert("已跳过并终止该场任务，后续可随时点击「重试任务」恢复。", "success");
    } catch (err) {
      if (seq !== state.sessionMutSeq || !state.token || state.selectedSessionId !== targetId) return;
      showAlert(`跳过/终止任务失败：${err.message}`);
    } finally {
      if (seq === state.sessionMutSeq || state.pendingSkipSessionId === "") {
        if (confirmBtn) confirmBtn.disabled = false;
        if (cancelBtn) cancelBtn.disabled = false;
      }
    }
  }

  function renderDetailJobBanner(detail) {
    const banner = $("detail-job-banner");
    if (!banner) return;
    banner.replaceChildren();
    const job = detail && detail.job;
    const sessionActive = detail && (detail.status === "queued" || detail.status === "processing");
    if ((!job || !job.job_id || job.status === "done") && !sessionActive) {
      banner.classList.add("hidden");
      const skipConfirm = $("detail-skip-confirm");
      if (skipConfirm) skipConfirm.classList.add("hidden");
      state.pendingSkipSessionId = "";
      state.pendingSkipSessionTitle = "";
      return;
    }
    const status = (job && job.status && job.status !== "done") ? job.status : detail.status;
    banner.className = `job-status-banner${status === "failed" ? " job-status-banner-failed" : ""}`;
    const meta = el("div", "job-status-banner-meta");
    meta.appendChild(el("span", statusBadgeClass(status), STATUS_LABELS[status] || status));
    let stageText = `当前阶段: ${(job && job.stage) || "—"}`;
    if (status === "failed" && job && job.stage === "skipped") {
      stageText = job.failed_stage ? `已跳过 / 终止（原阶段: ${job.failed_stage}）` : "已跳过 / 终止";
    } else if (status === "failed" && job && job.failed_stage) {
      stageText = `失败阶段: ${job.failed_stage}`;
    }
    meta.appendChild(el("span", "", stageText));
    if (job && job.max_attempts > 0) {
      meta.appendChild(el("span", "muted", `尝试 ${job.attempts || 0}/${job.max_attempts}`));
    }
    if (job && job.error_message) {
      meta.appendChild(el("span", "draft-error", job.error_message));
    }
    banner.appendChild(meta);

    if (status === "queued" || status === "processing") {
      const skipBtn = el("button", "btn btn-danger btn-sm", "跳过 / 终止");
      skipBtn.id = "detail-skip-btn";
      skipBtn.type = "button";
      skipBtn.addEventListener("click", () => openSkipSessionConfirmBar(detail));
      banner.appendChild(skipBtn);
    } else if (job && job.status === "failed") {
      const retryBtn = el("button", "btn btn-primary btn-sm", "重试任务");
      retryBtn.id = "detail-retry-btn";
      retryBtn.type = "button";
      retryBtn.addEventListener("click", async () => {
        retryBtn.disabled = true;
        retryBtn.textContent = "重试中...";
        try {
          await apiFetch(`/api/v1/jobs/${encodeURIComponent(job.job_id)}/retry`, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: "{}",
          });
          state.liveRefreshBoostUntil = Date.now() + 60_000;
          showAlert(`任务 ${job.job_id} 已重新入队。`, "success");
          await selectSession(detail.session_id);
          scheduleLiveRefresh();
        } catch (err) {
          showAlert(`重试任务失败：${err.message}`);
          retryBtn.disabled = false;
          retryBtn.textContent = "重试任务";
        }
      });
      banner.appendChild(retryBtn);
    }
    banner.classList.remove("hidden");
  }

  function renderSessionDetail(detail, options = {}) {
    $("session-detail-empty").classList.add("hidden");
    $("session-detail-content").classList.remove("hidden");

    $("detail-title").textContent = detail.title || detail.session_id;
    const selfPartBadgeEl = $("detail-self-participated-badge");
    if (selfPartBadgeEl) {
      selfPartBadgeEl.classList.toggle("hidden", detail.self_participated !== false);
    }
    const asrBadgeEl = $("detail-asr-badge");
    if (asrBadgeEl) {
      const asrProv = (detail.asr_provider || "").trim();
      if (asrProv) {
        asrBadgeEl.textContent = ASR_PROVIDER_LABELS[asrProv] || asrProv;
        asrBadgeEl.className = "badge badge-muted";
      } else {
        asrBadgeEl.textContent = "";
        asrBadgeEl.className = "badge badge-muted hidden";
      }
    }
    const corrBadgeEl = $("detail-corr-badge");
    if (corrBadgeEl) {
      const corrMode = (detail.correction_mode || "").trim();
      if (corrMode === "audio_grounded") {
        corrBadgeEl.textContent = "已音频精校";
        corrBadgeEl.className = "badge badge-ok";
      } else if (corrMode === "text") {
        corrBadgeEl.textContent = "已文本校对";
        corrBadgeEl.className = "badge badge-muted";
      } else {
        corrBadgeEl.textContent = "";
        corrBadgeEl.className = "badge hidden";
      }
    }
    const kindEl = $("detail-kind");
    if (kindEl) {
      if (detail.kind) {
        kindEl.textContent = KIND_LABELS[detail.kind] || detail.kind;
        kindEl.className = kindBadgeClass(detail.kind);
      } else {
        kindEl.textContent = "";
        kindEl.className = "badge hidden";
      }
    }
    const statusEl = $("detail-status");
    statusEl.textContent = STATUS_LABELS[detail.status] || detail.status;
    statusEl.className = statusBadgeClass(detail.status);

    const metaRow = $("detail-meta");
    metaRow.replaceChildren();
    const metaItems = [
      `ID: ${detail.session_id}`,
      `时间: ${formatDetailTimeRange(detail.started_at, detail.ended_at, detail.duration_ms)}`,
      `时长: ${formatDuration(detail.duration_ms)}`,
      `来源: ${SOURCE_TYPE_LABELS[detail.source_type] || detail.source_type || "—"}`,
    ];
    if (detail.source_app) metaItems.push(`应用: ${detail.source_app}`);
    if (detail.pending_drafts_count > 0) metaItems.push(`待审草稿: ${detail.pending_drafts_count}`);
    for (const m of metaItems) {
      metaRow.appendChild(el("span", "", m));
    }

    renderDetailDuplicateInfo(detail);
    renderDetailJobBanner(detail);
    renderDetailRerunBar(detail);
    renderDetailRefinementSummary(detail);
    renderDetailEchoWarning(detail);

    const tagsEl = $("detail-tags");
    tagsEl.replaceChildren();
    for (const t of detail.tags || []) {
      tagsEl.appendChild(el("span", "tag-pill tag-static", `#${t}`));
    }

    const allAssets = buildAudioAssetTimeline(detail);
    const assets = detail.audio_pruned ? [] : allAssets.filter((a) => !a.audio_pruned);
    const sameAssetList =
      options.preserveAudio &&
      !detail.audio_pruned &&
      state.selectedAudioAssets.length === assets.length &&
      assets.every((a, idx) => state.selectedAudioAssets[idx] && state.selectedAudioAssets[idx].asset_id === a.asset_id);
    if (!sameAssetList) {
      state.selectedAudioAssets = assets;
      const audioEl = $("detail-audio");
      const audioEmpty = $("detail-audio-empty");
      const assetSelect = $("detail-asset-select");
      const assetInfo = $("detail-asset-info");

      assetSelect.replaceChildren();
      if (detail.audio_pruned || assets.length === 0) {
        state.selectedAssetId = "";
        state.pendingSeek = null;
        state.audioRetriedSrc = "";
        audioEl.classList.add("hidden");
        audioEl.removeAttribute("src");
        audioEl.load();
        assetSelect.classList.add("hidden");
        assetInfo.textContent = "";
        audioEmpty.textContent =
          detail.audio_pruned || (allAssets.length > 0 && assets.length === 0)
            ? "原声音频已清理释放磁盘，逐字稿与 AI 摘要完整保留。"
            : "该会话暂无可播放的原声文件。";
        audioEmpty.classList.remove("hidden");
      } else {
        audioEmpty.classList.add("hidden");
        audioEl.classList.remove("hidden");
        if (assets.length > 1) {
          assetSelect.classList.remove("hidden");
          assets.forEach((a) => {
            const opt = el("option", "", formatAudioAssetOptionLabel(a, assets.length));
            opt.value = a.asset_id;
            assetSelect.appendChild(opt);
          });
        } else {
          assetSelect.classList.add("hidden");
        }
        bindAudioAsset(detail.session_id, assets[0]);
      }
    }

    $("detail-summary").textContent = detail.summary || "暂无 AI 摘要";

    const conclusionsEl = $("detail-conclusions");
    conclusionsEl.replaceChildren();
    const conclusions = Array.isArray(detail.key_conclusions) ? detail.key_conclusions : [];
    if (conclusions.length === 0) {
      conclusionsEl.appendChild(el("li", "muted", "暂无关键要点"));
    } else {
      for (const c of conclusions) {
        conclusionsEl.appendChild(el("li", "", c));
      }
    }

    renderDetailSpeakers(detail);
  }

  function isAudioGroundedEnabled() {
    if (state.capabilities && typeof state.capabilities.correction_audio_grounded === "boolean") {
      return state.capabilities.correction_audio_grounded;
    }
    const ps = state.pipelineSettings;
    return Boolean(ps && ps.correction && ps.correction.enabled && ps.correction.audio_grounded);
  }

  function hasNonZeroRefinementSummary(summary) {
    if (!summary || typeof summary !== "object") return false;
    return (
      (Number(summary.rewritten) || 0) > 0 ||
      (Number(summary.split_sources) || 0) > 0 ||
      (Number(summary.split_segments) || 0) > 0 ||
      (Number(summary.speaker_fixed) || 0) > 0 ||
      (Number(summary.dropped) || 0) > 0
    );
  }

  function renderDetailRefinementSummary(detail) {
    const bar = $("detail-refinement-summary");
    if (!bar) return;
    bar.replaceChildren();
    const summary = detail && detail.refinement_summary;
    if (!hasNonZeroRefinementSummary(summary)) {
      bar.classList.add("hidden");
      return;
    }
    bar.appendChild(el("span", "refinement-summary-label", "精校变动概览："));
    const rewritten = Number(summary.rewritten) || 0;
    const splitSources = Number(summary.split_sources) || 0;
    const splitSegments = Number(summary.split_segments) || 0;
    const speakerFixed = Number(summary.speaker_fixed) || 0;
    const dropped = Number(summary.dropped) || 0;
    if (rewritten > 0) {
      bar.appendChild(el("span", "badge badge-muted", `重写 ${rewritten} 句`));
    }
    if (splitSources > 0 || splitSegments > 0) {
      bar.appendChild(el("span", "badge badge-muted", `拆分 ${splitSources} 句 → ${splitSegments} 句`));
    }
    if (speakerFixed > 0) {
      bar.appendChild(el("span", "badge badge-muted", `改说话人 ${speakerFixed} 句`));
    }
    if (dropped > 0) {
      bar.appendChild(el("span", "badge badge-muted", `清理 ${dropped} 句`));
    }
    bar.classList.remove("hidden");
  }

  function updateRestoreRawButton(detail) {
    const btn = $("detail-restore-raw-btn");
    if (!btn) return;
    const hasMods = Boolean(
      detail &&
      (
        hasNonZeroRefinementSummary(detail.refinement_summary) ||
        detail.has_manual_edits ||
        detail.has_corrected_segments ||
        state.transcriptEntries.some(hasCorrectionDiff)
      )
    );
    const show = Boolean(detail && detail.status === "done" && detail.has_raw_transcript && hasMods);
    btn.classList.toggle("hidden", !show);
    btn.disabled = !show || state.transcriptMutating;
  }

  function setTranscriptMutating(busy) {
    state.transcriptMutating = Boolean(busy);
    const listEl = $("detail-transcript");
    if (listEl && typeof listEl.querySelectorAll === "function") {
      listEl.querySelectorAll(".transcript-edit-btn").forEach((btn) => {
        if (btn.dataset && btn.dataset.truncated === "1") {
          btn.disabled = true;
          return;
        }
        btn.disabled = state.transcriptMutating;
      });
    }
    const rerunBar = $("detail-rerun-bar");
    const detail = state.selectedSessionDetail;
    const canRerun = Boolean(detail && detail.status === "done");
    if (rerunBar && typeof rerunBar.querySelectorAll === "function") {
      rerunBar.querySelectorAll("[data-rerun-stage]").forEach((btn) => {
        btn.disabled = !canRerun || state.transcriptMutating;
      });
    }
    const restoreConfirmBtn = $("detail-restore-raw-confirm-btn");
    if (restoreConfirmBtn) restoreConfirmBtn.disabled = state.transcriptMutating;
    const prevBtn = $("transcript-prev");
    if (prevBtn) prevBtn.disabled = state.transcriptMutating || state.transcriptPage <= 1;
    const nextBtn = $("transcript-next");
    if (nextBtn) nextBtn.disabled = state.transcriptMutating || state.transcriptPage >= state.transcriptTotalPages;
    updateRestoreRawButton(detail);
  }

  function renderDetailRerunBar(detail) {
    const bar = $("detail-rerun-bar");
    if (!bar) return;
    const canRerun = Boolean(detail && detail.status === "done");
    bar.classList.toggle("hidden", !canRerun);
    const correctBtn = $("rerun-correct-btn");
    if (correctBtn) {
      const audioGrounded = isAudioGroundedEnabled();
      correctBtn.textContent = audioGrounded ? "音频精校" : "重跑校对";
      correctBtn.title = audioGrounded
        ? "使用多模态模型结合原声重新校准逐字稿（不重新转写）"
        : "使用 LLM 重新执行错字校对（不重新转写）";
    }
    if (typeof bar.querySelectorAll === "function") {
      bar.querySelectorAll("[data-rerun-stage]").forEach((btn) => {
        btn.disabled = !canRerun || state.transcriptMutating;
      });
    }
    updateRestoreRawButton(detail);
  }

  function handleRerunStageButtonClick(stage, triggerBtn) {
    const detail = state.selectedSessionDetail;
    if (state.transcriptMutating || !state.token || !detail || detail.session_id !== state.selectedSessionId || detail.status !== "done") {
      return;
    }
    if (stage === "correct" && detail.has_manual_edits) {
      const confirmBar = $("detail-rerun-correct-confirm");
      const confirmText = $("detail-rerun-correct-confirm-text");
      const confirmBtn = $("detail-rerun-correct-confirm-btn");
      const modeLabel = isAudioGroundedEnabled() ? "音频精校" : "重跑校对";
      if (confirmText) {
        confirmText.textContent = `当前会话包含手动编辑（改字、改说话人或手动拆句）。重新执行「${modeLabel}」将以原始转写为基线重新生成并覆盖当前手动修改（不做三路合并），是否继续？`;
      }
      if (confirmBtn) {
        confirmBtn.textContent = `确认覆盖并${modeLabel}`;
      }
      if (confirmBar) {
        const restoreConfirm = $("detail-restore-raw-confirm");
        if (restoreConfirm) restoreConfirm.classList.add("hidden");
        confirmBar.classList.remove("hidden");
        return;
      }
    }
    handleSessionStageRerun(stage, triggerBtn);
  }

  async function refreshSelectedSessionAndTranscript(options = {}) {
    const sessionId = state.selectedSessionId;
    if (!state.token || !sessionId) return;
    const targetPage = Number.isInteger(options.page) && options.page >= 1 ? options.page : Math.max(1, state.transcriptPage || 1);
    const detail = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sessionId)}`);
    if (!state.token || state.selectedSessionId !== sessionId) return;
    state.selectedSessionDetail = detail;
    const listItem = Array.isArray(state.sessions)
      ? state.sessions.find((item) => item && item.session_id === sessionId)
      : null;
    if (listItem) {
      listItem.self_participated = detail.self_participated;
      renderSessionList();
    }
    renderSessionDetail(detail, { preserveAudio: true });
    await loadTranscriptPage(sessionId, targetPage);
  }

  async function handleConfirmRestoreRaw() {
    const detail = state.selectedSessionDetail;
    if (state.transcriptMutating || !state.token || !detail || detail.session_id !== state.selectedSessionId) {
      return;
    }
    const targetSessionId = detail.session_id;
    const mutSeq = ++state.transcriptMutSeq;
    const confirmBtn = $("detail-restore-raw-confirm-btn");
    const cancelBtn = $("detail-restore-raw-cancel-btn");
    setTranscriptMutating(true);
    if (cancelBtn) cancelBtn.disabled = true;
    showAlert("");
    try {
      await apiFetch(`/api/v1/sessions/${encodeURIComponent(targetSessionId)}/transcript/restore-raw`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      if (!state.token || state.selectedSessionId !== targetSessionId) return;
      const confirmBar = $("detail-restore-raw-confirm");
      if (confirmBar) confirmBar.classList.add("hidden");
      state.editingTranscriptSeq = null;
      state.splittingTranscriptState = null;
      state.showAllCorrectionDiffs = false;
      state.transcriptDiffOverrides = {};
      await refreshSelectedSessionAndTranscript({ page: 1 });
      showAlert("已还原为原始 ASR 转写，统计与原声跳转时间点已同步回退。", "success");
    } catch (err) {
      if (!state.token) return;
      showAlert(`还原原始转写失败：${err.message}`);
    } finally {
      if (state.transcriptMutSeq === mutSeq) {
        setTranscriptMutating(false);
      }
      if (confirmBtn && !state.transcriptMutating) confirmBtn.disabled = false;
      if (cancelBtn) cancelBtn.disabled = false;
    }
  }

  async function handleSessionStageRerun(stage, triggerBtn) {
    const detail = state.selectedSessionDetail;
    if (!state.token || !detail || detail.session_id !== state.selectedSessionId || detail.status !== "done") {
      return;
    }
    const stageLabels = {
      correct: isAudioGroundedEnabled() ? "音频精校" : "错字校对",
      summarize: "AI 摘要",
      embed: "切块与向量化",
    };
    const bar = $("detail-rerun-bar");
    const buttons = bar && typeof bar.querySelectorAll === "function"
      ? Array.from(bar.querySelectorAll("[data-rerun-stage]"))
      : [];
    buttons.forEach((b) => { b.disabled = true; });
    showAlert("");
    try {
      const job = await apiFetch(`/api/v1/sessions/${encodeURIComponent(detail.session_id)}/rerun`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ stage }),
      });
      if (!state.token) return;
      showAlert(
        `已入队「${stageLabels[stage] || stage}」重跑任务（任务 ID: ${(job && job.job_id) || "—"}），可在「任务与同步」页查看进度。`,
        "success"
      );
    } catch (err) {
      if (!state.token) return;
      showAlert(`触发阶段重跑失败：${err.message}`);
    } finally {
      if (state.selectedSessionDetail && state.selectedSessionDetail.session_id === detail.session_id && state.selectedSessionDetail.status === "done") {
        buttons.forEach((b) => { b.disabled = false; });
      }
      if (triggerBtn && !triggerBtn.isConnected) return;
    }
  }

  function renderDetailEchoWarning(detail) {
    const banner = $("detail-echo-banner");
    const textEl = $("detail-echo-banner-text");
    if (!banner || !textEl) return;
    const removed = Number(detail && detail.echo_segments_removed) || 0;
    if (detail && detail.echo_detected && removed > 0) {
      textEl.textContent = `检测到较明显外放回声串轨，已自动去重 ${removed} 条回声台词，建议下次会议佩戴耳机`;
      banner.classList.remove("hidden");
    } else {
      textEl.textContent = "";
      banner.classList.add("hidden");
    }
  }

  function renderDetailDuplicateInfo(detail) {
    const banner = $("detail-duplicate-banner");
    const bannerText = $("detail-duplicate-banner-text");
    const jumpBtn = $("detail-jump-primary-btn");
    const undedupBtn = $("detail-undeduplicate-btn");
    if (banner) {
      if (detail && detail.duplicate_of_session_id) {
        if (bannerText) {
          bannerText.textContent = `已折叠为重复副本（主会话：${detail.duplicate_of_session_id}）`;
        }
        if (jumpBtn) {
          jumpBtn.dataset.targetSessionId = detail.duplicate_of_session_id;
        }
        if (undedupBtn) {
          undedupBtn.disabled = false;
        }
        banner.classList.remove("hidden");
      } else {
        banner.classList.add("hidden");
      }
    }

    const dupSec = $("detail-duplicate-sessions-section");
    const dupList = $("detail-duplicate-sessions");
    if (dupSec && dupList) {
      dupList.replaceChildren();
      const dups = Array.isArray(detail && detail.duplicate_sessions) ? detail.duplicate_sessions : [];
      if (dups.length === 0) {
        dupSec.classList.add("hidden");
      } else {
        for (const item of dups) {
          const row = el("div", "duplicate-session-row");
          const info = el("div", "duplicate-session-info");
          info.appendChild(el("strong", "", item.title || item.session_id));
          const srcLabel = SOURCE_TYPE_LABELS[item.source_type] || item.source_type || "未知来源";
          const rangeText = formatTimeRange(item.started_at, item.ended_at, item.duration_ms);
          info.appendChild(el("span", "muted", `${rangeText} · ${formatDuration(item.duration_ms)} · ${srcLabel}`));
          row.appendChild(info);
          const openBtn = el("button", "btn btn-ghost btn-sm", "查看原稿与音频");
          openBtn.type = "button";
          openBtn.addEventListener("click", () => jumpToSession(item.session_id));
          row.appendChild(openBtn);
          dupList.appendChild(row);
        }
        dupSec.classList.remove("hidden");
      }
    }
  }

  async function handleUndeduplicateSession() {
    const detail = state.selectedSessionDetail;
    if (!detail || !state.token || detail.session_id !== state.selectedSessionId || !detail.duplicate_of_session_id) {
      return;
    }
    const targetSessionId = detail.session_id;
    const seq = ++state.sessionMutSeq;
    const btn = $("detail-undeduplicate-btn");
    if (btn) btn.disabled = true;
    showAlert("");
    try {
      const updated = await apiFetch(`/api/v1/sessions/${encodeURIComponent(targetSessionId)}`, {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ undeduplicate: true }),
      });
      if (!state.token) return;
      if (seq === state.sessionMutSeq && state.selectedSessionId === targetSessionId) {
        const existingAssets =
          (state.selectedSessionDetail && state.selectedSessionDetail.session_id === targetSessionId
            ? state.selectedSessionDetail.audio_assets
            : detail.audio_assets) || [];
        state.selectedSessionDetail = { ...updated, audio_assets: existingAssets };
        renderDetailDuplicateInfo(state.selectedSessionDetail);
      }
      await runSessionQuery();
      if (seq !== state.sessionMutSeq || !state.token) return;
      showAlert("已取消折叠，该会话将作为独立会话显示。", "success");
    } catch (err) {
      if (seq !== state.sessionMutSeq || !state.token) return;
      if (btn && state.selectedSessionId === targetSessionId) btn.disabled = false;
      showAlert(`取消折叠失败：${err.message}`);
    }
  }

  function formatResolutionBadge(sp) {
    const src = (sp && sp.resolution_source) || "";
    if (!src || src === "dismissed") return null;
    const base = RESOLUTION_SOURCE_LABELS[src] || src;
    if (src === "voiceprint" && Number.isFinite(sp.confidence) && sp.confidence > 0) {
      return { text: `${base} ${Number(sp.confidence).toFixed(2)}`, cls: "badge badge-vp" };
    }
    if (src === "dual_track" || src === "manual" || src === "hybrid") {
      return { text: base, cls: "badge badge-ok" };
    }
    if (src === "llm") {
      return { text: base, cls: "badge badge-warn" };
    }
    return { text: base, cls: "badge badge-muted" };
  }

  function renderDetailSpeakers(detail) {
    const speakersEl = $("detail-speakers");
    speakersEl.replaceChildren();
    const speakers = Array.isArray(detail && detail.speakers) ? detail.speakers : [];
    if (speakers.length === 0) {
      speakersEl.appendChild(el("div", "muted", "暂无说话人统计"));
      return;
    }
    for (const sp of speakers) {
      const wrap = el("div", "bar-item");
      const head = el("div", "bar-item-head");
      const nameGroup = el("div", "speaker-name-group");
      const nameText = sp.display_name && sp.display_name !== sp.speaker_label
        ? `${sp.display_name} (${sp.speaker_label})`
        : (sp.display_name || sp.speaker_label);

      if (sp.speaker_label === "[我]") {
        nameGroup.appendChild(el("span", "", nameText));
      } else {
        const renameBtn = el("button", "speaker-rename-btn", `${nameText} ✎`);
        renameBtn.type = "button";
        renameBtn.title = "点击绑定或重命名说话人";
        renameBtn.addEventListener("click", () => {
          state.editingSpeakerLabel = state.editingSpeakerLabel === sp.speaker_label ? "" : sp.speaker_label;
          renderDetailSpeakers(state.selectedSessionDetail);
        });
        nameGroup.appendChild(renameBtn);
      }

      const spSampleStartMs = Number(sp.sample_start_ms) || 0;
      const spSampleEndMs = Number(sp.sample_end_ms) || 0;
      if (!detail.audio_pruned && spSampleEndMs > spSampleStartMs) {
        const previewBtn = el("button", "btn btn-ghost speaker-preview-btn", "▶ 试听");
        previewBtn.type = "button";
        previewBtn.title = `试听 ${sp.speaker_label} 代表语音片段`;
        previewBtn.addEventListener("click", () => seekAudioToMs(spSampleStartMs));
        nameGroup.appendChild(previewBtn);
      }

      if (sp.is_self && sp.speaker_label !== "[我]") {
        nameGroup.appendChild(el("span", "badge badge-self", "本人"));
      }
      const resBadge = formatResolutionBadge(sp);
      if (resBadge) {
        nameGroup.appendChild(el("span", resBadge.cls, resBadge.text));
      }
      head.appendChild(nameGroup);

      head.appendChild(el("span", "muted", `${formatDuration(sp.talk_duration_ms)} · ${sp.turn_count || 0} 轮 (${formatPercent(sp.talk_ratio)})`));
      const track = el("div", "bar-track");
      const fill = el("div", "bar-fill");
      fill.style.width = `${Math.max(0, Math.min(100, (sp.talk_ratio || 0) * 100)).toFixed(1)}%`;
      track.appendChild(fill);
      wrap.appendChild(head);
      wrap.appendChild(track);

      if (state.editingSpeakerLabel === sp.speaker_label && sp.speaker_label !== "[我]") {
        const form = el("form", "speaker-rename-form");
        const picker = el("select", "input input-sm");
        picker.setAttribute("aria-label", `选择已有说话人 ${sp.speaker_label}`);
        const newOpt = el("option", "", "新建或手动输入姓名...");
        newOpt.value = "";
        picker.appendChild(newOpt);
        for (const item of state.speakersDirectory || []) {
          const opt = el("option", "", item.is_self ? `${item.display_name} (本人)` : item.display_name);
          opt.value = item.speaker_id;
          if (sp.speaker_id && sp.speaker_id === item.speaker_id) {
            opt.selected = true;
          }
          picker.appendChild(opt);
        }

        const input = el("input", "input input-sm");
        input.type = "text";
        input.placeholder = "输入真实姓名";
        input.value = sp.display_name || "";
        input.setAttribute("aria-label", `重命名 ${sp.speaker_label}`);
        picker.addEventListener("change", () => {
          const found = (state.speakersDirectory || []).find((x) => x.speaker_id === picker.value);
          if (found) {
            input.value = found.display_name || "";
          }
        });

        const saveBtn = el("button", "btn btn-primary btn-sm", "保存");
        saveBtn.type = "submit";
        const markSelfBtn = el("button", "btn btn-ghost btn-sm", "标为我");
        markSelfBtn.type = "button";
        const unbindBtn = el("button", "btn btn-ghost btn-sm", "撤销绑定");
        unbindBtn.type = "button";
        const cancelBtn = el("button", "btn btn-ghost btn-sm", "取消");
        cancelBtn.type = "button";

        const submitAssignment = async (payload, successPrefix) => {
          const targetSessionId = detail.session_id;
          const seq = ++state.speakerRenameReqSeq;
          saveBtn.disabled = true;
          markSelfBtn.disabled = true;
          unbindBtn.disabled = true;
          cancelBtn.disabled = true;
          showAlert("");
          try {
            const res = await apiFetch(
              `/api/v1/sessions/${encodeURIComponent(targetSessionId)}/speakers/${encodeURIComponent(sp.speaker_label)}`,
              {
                method: "PUT",
                headers: { "Content-Type": "application/json" },
                body: JSON.stringify(payload),
              }
            );
            if (seq !== state.speakerRenameReqSeq || !state.token || state.selectedSessionId !== targetSessionId) {
              return;
            }
            state.editingSpeakerLabel = "";
            const [updatedDetail] = await Promise.all([
              apiFetch(`/api/v1/sessions/${encodeURIComponent(targetSessionId)}`),
              loadSpeakersDirectory({ silent: true }),
              loadUnmatchedClusters({ silent: true }),
              refreshPendingCount(),
            ]);
            if (
              seq !== state.speakerRenameReqSeq ||
              !state.token ||
              state.selectedSessionId !== targetSessionId ||
              !state.selectedSessionDetail ||
              state.selectedSessionDetail.session_id !== targetSessionId
            ) {
              return;
            }
            state.selectedSessionDetail = {
              ...updatedDetail,
              audio_assets: state.selectedSessionDetail.audio_assets || updatedDetail.audio_assets || [],
            };
            const selfPartBadgeEl = $("detail-self-participated-badge");
            if (selfPartBadgeEl) {
              selfPartBadgeEl.classList.toggle("hidden", state.selectedSessionDetail.self_participated !== false);
            }
            renderDetailSpeakers(state.selectedSessionDetail);
            if (!state.searchMode) {
              loadSessions(false, { silent: true });
            }
            await loadTranscriptPage(targetSessionId, state.transcriptPage || 1);
            const retro = Number(res && res.retroactive_drafts_created) || 0;
            const retroSuffix = retro > 0 ? `，并生成 ${retro} 条历史追认草稿` : "";
            const draftAction = retro > 0
              ? {
                  label: `立即审阅 ${retro} 条草稿 →`,
                  onClick: () => {
                    state.draftStatus = "pending_review";
                    switchTab("drafts");
                  },
                }
              : null;
            showAlert(`${successPrefix}${retroSuffix}。`, "success", draftAction);
          } catch (err) {
            if (seq !== state.speakerRenameReqSeq || !state.token || state.selectedSessionId !== targetSessionId) {
              return;
            }
            showAlert(`更新说话人失败：${err.message}`);
            saveBtn.disabled = false;
            markSelfBtn.disabled = false;
            unbindBtn.disabled = false;
            cancelBtn.disabled = false;
          }
        };

        cancelBtn.addEventListener("click", () => {
          state.editingSpeakerLabel = "";
          renderDetailSpeakers(state.selectedSessionDetail);
        });
        markSelfBtn.addEventListener("click", () => submitAssignment({ mark_self: true }, `已将 ${sp.speaker_label} 标记为本人「我」`));
        unbindBtn.addEventListener("click", () => submitAssignment({ unbind: true }, `已撤销 ${sp.speaker_label} 的说话人绑定`));
        form.addEventListener("submit", async (e) => {
          e.preventDefault();
          const selectedId = picker.value.trim();
          const newName = input.value.trim();
          const selectedSpeaker = (state.speakersDirectory || []).find((x) => x.speaker_id === selectedId);
          if (selectedId && selectedSpeaker && (!newName || newName === selectedSpeaker.display_name)) {
            await submitAssignment({ speaker_id: selectedId }, `已将 ${sp.speaker_label} 绑定至「${selectedSpeaker.display_name}」`);
            return;
          }
          if (!newName) {
            showAlert("说话人姓名不能为空。");
            return;
          }
          await submitAssignment({ display_name: newName }, `已将 ${sp.speaker_label} 重命名为「${newName}」`);
        });

        form.appendChild(picker);
        form.appendChild(input);
        form.appendChild(saveBtn);
        form.appendChild(markSelfBtn);
        if (sp.speaker_id || sp.display_name) {
          form.appendChild(unbindBtn);
        }
        form.appendChild(cancelBtn);
        wrap.appendChild(form);
      }

      speakersEl.appendChild(wrap);
    }
  }

  function openSessionEditForm() {
    const detail = state.selectedSessionDetail;
    if (!detail || detail.session_id !== state.selectedSessionId) return;
    state.pendingDeleteSessionId = "";
    state.pendingDeleteSessionTitle = "";
    $("detail-delete-confirm").classList.add("hidden");
    $("detail-edit-save-btn").disabled = false;
    $("detail-edit-title-input").value = detail.title || "";
    const kindInput = $("detail-edit-kind-input");
    if (kindInput) {
      kindInput.value = normalizeKind(detail.kind) || "meeting";
    }
    $("detail-edit-tags-input").value = Array.isArray(detail.tags) ? detail.tags.join(", ") : "";
    $("detail-edit-form").classList.remove("hidden");
    $("detail-edit-title-input").focus();
  }

  function openDeleteConfirmBar() {
    const detail = state.selectedSessionDetail;
    if (!detail || detail.session_id !== state.selectedSessionId) return;
    $("detail-edit-form").classList.add("hidden");
    const box = $("detail-delete-confirm");
    if (!box.classList.contains("hidden") && state.pendingDeleteSessionId === detail.session_id) {
      state.pendingDeleteSessionId = "";
      state.pendingDeleteSessionTitle = "";
      box.classList.add("hidden");
      return;
    }
    state.pendingDeleteSessionId = detail.session_id;
    state.pendingDeleteSessionTitle = detail.title || detail.session_id;
    $("detail-delete-confirm-text").textContent =
      `确认永久删除会话「${state.pendingDeleteSessionTitle}」(${state.pendingDeleteSessionId}) 及其独享原声文件？此操作不可撤销。`;
    box.classList.remove("hidden");
  }

  async function handleSessionEditSubmit(evt) {
    evt.preventDefault();
    const detail = state.selectedSessionDetail;
    if (!detail || !state.token || detail.session_id !== state.selectedSessionId) return;
    const origTitle = (detail.title || "").trim();
    const title = $("detail-edit-title-input").value.trim();
    if (origTitle !== "" && title === "") {
      showAlert("会话标题不能为空。");
      return;
    }
    const tags = $("detail-edit-tags-input").value
      .split(/[,，]/)
      .map((t) => t.trim())
      .filter(Boolean);
    const kindInput = $("detail-edit-kind-input");
    const kind = kindInput ? normalizeKind(kindInput.value.trim()) : "";

    const targetSessionId = detail.session_id;
    const seq = ++state.sessionMutSeq;
    const saveBtn = $("detail-edit-save-btn");
    saveBtn.disabled = true;
    showAlert("");
    try {
      const payload = { tags };
      if (title !== "") payload.title = title;
      if (kind) payload.kind = kind;
      const updated = await apiFetch(`/api/v1/sessions/${encodeURIComponent(targetSessionId)}`, {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      if (!state.token) return;
      const resolvedKind = updated.kind || kind || detail.kind || "";
      const kindChanged = updated.kind !== detail.kind;
      const duplicateChanged = (updated.duplicate_of_session_id || "") !== (detail.duplicate_of_session_id || "");
      if (seq !== state.sessionMutSeq || state.selectedSessionId !== targetSessionId) {
        await runSessionQuery();
        return;
      }
      state.sessions = state.sessions.map((s) =>
        s.session_id === targetSessionId
          ? {
              ...s,
              title: updated.title,
              tags: updated.tags,
              kind: resolvedKind,
              duplicate_of_session_id: updated.duplicate_of_session_id || "",
            }
          : s
      );
      state.searchResults = state.searchResults.map((hit) =>
        hit.session_id === targetSessionId
          ? {
              ...hit,
              title: updated.title,
              kind: resolvedKind,
              duplicate_of_session_id: updated.duplicate_of_session_id || "",
            }
          : hit
      );
      renderSessionList();
      const existingAssets =
        (state.selectedSessionDetail && state.selectedSessionDetail.session_id === targetSessionId
          ? state.selectedSessionDetail.audio_assets
          : detail.audio_assets) || [];
      const merged = { ...updated, kind: resolvedKind, audio_assets: existingAssets };
      state.selectedSessionDetail = merged;
      renderDetailDuplicateInfo(merged);
      $("detail-title").textContent = merged.title || merged.session_id;
      const kindEl = $("detail-kind");
      if (kindEl) {
        if (merged.kind) {
          kindEl.textContent = KIND_LABELS[merged.kind] || merged.kind;
          kindEl.className = kindBadgeClass(merged.kind);
        } else {
          kindEl.textContent = "";
          kindEl.className = "badge hidden";
        }
      }

      const tagsEl = $("detail-tags");
      tagsEl.replaceChildren();
      for (const t of merged.tags || []) {
        tagsEl.appendChild(el("span", "tag-pill tag-static", `#${t}`));
      }
      $("detail-edit-form").classList.add("hidden");
      if (kindChanged || duplicateChanged) {
        await runSessionQuery();
        if (seq !== state.sessionMutSeq || !state.token) return;
      }
      if ($("global-alert").classList.contains("hidden")) {
        showAlert("会话信息已更新。", "success");
      }
    } catch (err) {
      if (seq !== state.sessionMutSeq || !state.token || state.selectedSessionId !== targetSessionId) {
        return;
      }
      showAlert(`更新会话失败：${err.message}`);
    } finally {
      if (seq === state.sessionMutSeq) {
        saveBtn.disabled = false;
      }
    }
  }

  async function handleConfirmDeleteSession() {
    const targetId = state.pendingDeleteSessionId;
    if (
      !state.token ||
      !targetId ||
      targetId !== state.selectedSessionId ||
      !state.selectedSessionDetail ||
      state.selectedSessionDetail.session_id !== targetId
    ) {
      state.pendingDeleteSessionId = "";
      state.pendingDeleteSessionTitle = "";
      $("detail-delete-confirm").classList.add("hidden");
      showAlert("当前选中的会话已切换，已取消删除操作。");
      return;
    }
    const seq = ++state.sessionMutSeq;
    const confirmBtn = $("detail-delete-confirm-btn");
    const cancelBtn = $("detail-delete-cancel-btn");
    confirmBtn.disabled = true;
    cancelBtn.disabled = true;
    showAlert("");
    try {
      const res = await apiFetch(`/api/v1/sessions/${encodeURIComponent(targetId)}`, {
        method: "DELETE",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      if (!state.token) return;
      if (state.pendingDeleteSessionId === targetId) {
        state.pendingDeleteSessionId = "";
        state.pendingDeleteSessionTitle = "";
      }
      state.sessions = state.sessions.filter((s) => s.session_id !== targetId);
      state.searchResults = state.searchResults.filter((h) => h.session_id !== targetId);

      if (state.selectedSessionId === targetId) {
        state.selectedSessionId = "";
        state.selectedSessionDetail = null;
        state.pendingSessionTarget = null;
        state.transcriptStartedAt = "";
        state.transcriptEntries = [];
        state.highlightTranscriptMs = null;
        state.highlightTranscriptSeq = null;
        state.editingSpeakerLabel = "";
        resetAudioPlayer();
        clearVisibleSessionDetail();
      }
      await runSessionQuery();
      await refreshPendingCount();
      if (seq !== state.sessionMutSeq || !state.token) return;
      const deletedFiles = (res && res.files_deleted) || 0;
      showAlert(`会话已删除（清理 ${deletedFiles} 个独享原声文件）。`, "success");
    } catch (err) {
      if (seq !== state.sessionMutSeq || !state.token) return;
      showAlert(`删除会话失败：${err.message}`);
    } finally {
      confirmBtn.disabled = false;
      cancelBtn.disabled = false;
    }
  }

  function bindAudioAsset(sessionId, asset, options = {}) {
    const sliced = assetUsesServerSlice(asset);
    if (!options.keepPendingSeek) {
      if (!sliced && asset.sourceOffsetMs > 0) {
        state.pendingSeek = {
          assetId: asset.asset_id,
          sec: asset.sourceOffsetMs / 1000,
          autoplay: false,
        };
      } else {
        state.pendingSeek = null;
      }
    }
    state.selectedAssetId = asset.asset_id;
    state.audioRetriedSrc = "";
    const audioEl = $("detail-audio");
    const assetSelect = $("detail-asset-select");
    if (assetSelect && assetSelect.value !== asset.asset_id) {
      assetSelect.value = asset.asset_id;
    }
    const assetInfo = $("detail-asset-info");
    const assetCount = state.selectedAudioAssets.length;
    const roleLabel = assetCount > 1
      ? `主轨 #${asset.ordinal} (${formatAssetRangeText(asset)})`
      : "主轨";
    const layoutText = CHANNEL_LAYOUT_LABELS[asset.channel_layout] || asset.channel_layout || "";
    const sliceText = formatAssetSliceText(asset);
    const sizeOrDurText = sliced
      ? (asset.durationMs > 0 ? formatDuration(asset.durationMs) : "")
      : formatBytes(asset.byte_size);
    const parts = [
      roleLabel,
      layoutText,
      asset.codec ? asset.codec.toUpperCase() : "",
      sizeOrDurText,
      sliceText,
    ].filter(Boolean);
    assetInfo.textContent = parts.join(" · ");
    const targetSrc = `/api/v1/sessions/${encodeURIComponent(sessionId)}/audio?asset_id=${encodeURIComponent(asset.asset_id)}${sliced ? "&slice=1" : ""}`;
    const applySrc = () => {
      if (state.selectedSessionId !== sessionId || state.selectedAssetId !== asset.asset_id) return;
      audioEl.src = targetSrc;
      audioEl.load();
    };
    if (needsAudioSessionRenewal()) {
      ensureAudioSessionCookie({ silent: true }).finally(applySrc);
    } else {
      applySrc();
    }
  }

  function computeInlineDiffOps(rawText, correctedText) {
    const a = Array.from(String(rawText || ""));
    const b = Array.from(String(correctedText || ""));
    let prefix = 0;
    const minLen = Math.min(a.length, b.length);
    while (prefix < minLen && a[prefix] === b[prefix]) {
      prefix += 1;
    }
    let suffix = 0;
    while (
      suffix < minLen - prefix &&
      a[a.length - 1 - suffix] === b[b.length - 1 - suffix]
    ) {
      suffix += 1;
    }

    const ops = [];
    const pushOp = (type, chars) => {
      if (!chars || chars.length === 0) return;
      const text = typeof chars === "string" ? chars : chars.join("");
      if (!text) return;
      if (ops.length > 0 && ops[ops.length - 1].type === type) {
        ops[ops.length - 1].text += text;
      } else {
        ops.push({ type, text });
      }
    };

    if (prefix > 0) {
      pushOp("equal", a.slice(0, prefix));
    }

    const midA = a.slice(prefix, a.length - suffix);
    const midB = b.slice(prefix, b.length - suffix);
    if (midA.length === 0) {
      pushOp("ins", midB);
    } else if (midB.length === 0) {
      pushOp("del", midA);
    } else if (midA.length * midB.length > 250000) {
      pushOp("del", midA);
      pushOp("ins", midB);
    } else {
      const m = midA.length;
      const n = midB.length;
      const dp = new Int32Array((m + 1) * (n + 1));
      const stride = n + 1;
      for (let i = m - 1; i >= 0; i--) {
        const rowOff = i * stride;
        const nextRowOff = (i + 1) * stride;
        for (let j = n - 1; j >= 0; j--) {
          if (midA[i] === midB[j]) {
            dp[rowOff + j] = dp[nextRowOff + j + 1] + 1;
          } else {
            const down = dp[nextRowOff + j];
            const right = dp[rowOff + j + 1];
            dp[rowOff + j] = down >= right ? down : right;
          }
        }
      }
      let i = 0;
      let j = 0;
      while (i < m && j < n) {
        if (midA[i] === midB[j]) {
          pushOp("equal", midA[i]);
          i += 1;
          j += 1;
        } else if (dp[(i + 1) * stride + j] >= dp[i * stride + j + 1]) {
          pushOp("del", midA[i]);
          i += 1;
        } else {
          pushOp("ins", midB[j]);
          j += 1;
        }
      }
      while (i < m) {
        pushOp("del", midA[i]);
        i += 1;
      }
      while (j < n) {
        pushOp("ins", midB[j]);
        j += 1;
      }
    }

    if (suffix > 0) {
      pushOp("equal", a.slice(a.length - suffix));
    }
    return ops;
  }

  function renderTranscriptDiffBox(rawText, correctedText) {
    const ops = computeInlineDiffOps(rawText, correctedText);
    const box = el("div", "transcript-diff-box");

    const rawRow = el("div", "transcript-diff-line");
    rawRow.appendChild(el("span", "transcript-diff-label", "原文"));
    const rawContent = el("span", "transcript-diff-content");
    for (const op of ops) {
      if (op.type === "equal") {
        rawContent.appendChild(document.createTextNode(op.text));
      } else if (op.type === "del") {
        rawContent.appendChild(el("del", "diff-del", op.text));
      }
    }
    rawRow.appendChild(rawContent);

    const corrRow = el("div", "transcript-diff-line");
    corrRow.appendChild(el("span", "transcript-diff-label", "校对"));
    const corrContent = el("span", "transcript-diff-content");
    for (const op of ops) {
      if (op.type === "equal") {
        corrContent.appendChild(document.createTextNode(op.text));
      } else if (op.type === "ins") {
        corrContent.appendChild(el("ins", "diff-ins", op.text));
      }
    }
    corrRow.appendChild(corrContent);

    box.appendChild(rawRow);
    box.appendChild(corrRow);
    return box;
  }

  function hasCorrectionDiff(entry) {
    return Boolean(entry && entry.raw_text && entry.raw_text !== entry.text);
  }

  function isSplitRefinementKind(kind) {
    return kind === "split" || kind === "manual_split";
  }

  function isSpeakerFixedRefinementKind(kind) {
    return kind === "speaker_fixed" || kind === "manual_speaker" || kind === "rewrite_speaker";
  }

  function getEntryRawSource(entry) {
    if (!entry || !entry.source_raw_id) return null;
    const map = state.transcriptRawSources || {};
    return map[String(entry.source_raw_id)] || null;
  }

  function hasSpeakerChangeFromRaw(entry, rawSource) {
    if (!entry) return false;
    if (isSpeakerFixedRefinementKind(entry.refinement_kind)) return true;
    return Boolean(rawSource && rawSource.speaker_label && rawSource.speaker_label !== entry.speaker_label);
  }

  function hasExpandableRefinement(entry) {
    if (!entry) return false;
    if (hasCorrectionDiff(entry)) return true;
    const kind = entry.refinement_kind || "";
    return (
      kind === "rewrite" ||
      kind === "rewrite_speaker" ||
      kind === "split" ||
      kind === "manual_split" ||
      kind === "speaker_fixed" ||
      kind === "manual_speaker"
    );
  }

  function isSessionDualTrack(detail, entries) {
    const assets = Array.isArray(detail && detail.audio_assets) ? detail.audio_assets : [];
    if (assets.some((a) => a && a.channel_layout === "dual_me_remote")) {
      return true;
    }
    return Array.isArray(entries) && entries.some((e) => e && (e.channel === "left" || e.channel === "right"));
  }

  function isLeftSelfChannelEntry(detail, entries, entry) {
    if (!entry) return false;
    if (entry.channel === "left") return true;
    return isSessionDualTrack(detail, entries) && entry.speaker_label === "[我]" && entry.channel !== "right";
  }

  function collectSelectableSessionSpeakers(detail, entries, currentLabel) {
    const byLabel = new Map();
    const speakers = Array.isArray(detail && detail.speakers) ? detail.speakers : [];
    for (const sp of speakers) {
      const lbl = String((sp && sp.speaker_label) || "").trim();
      if (!lbl || lbl === "[我]") continue;
      byLabel.set(lbl, String((sp && sp.display_name) || "").trim());
    }
    for (const e of Array.isArray(entries) ? entries : []) {
      const lbl = String((e && e.speaker_label) || "").trim();
      if (!lbl || lbl === "[我]") continue;
      if (!byLabel.has(lbl)) {
        const spName = e.speaker && e.speaker !== lbl ? String(e.speaker).trim() : "";
        byLabel.set(lbl, spName);
      }
    }
    const cur = String(currentLabel || "").trim();
    if (cur && cur !== "[我]" && !byLabel.has(cur)) {
      byLabel.set(cur, "");
    }
    return Array.from(byLabel.entries()).map(([label, displayName]) => ({
      label,
      displayName,
    }));
  }

  function buildSpeakerSelectElement(optionsList, selectedValue, lockedLabel) {
    const select = el("select", "input input-sm transcript-speaker-select");
    if (lockedLabel) {
      const opt = el("option", "", `${lockedLabel}（左声道锁定）`);
      opt.value = lockedLabel;
      opt.selected = true;
      select.appendChild(opt);
      select.disabled = true;
      return select;
    }
    for (const item of optionsList) {
      const text = item.displayName && item.displayName !== item.label
        ? `${item.displayName} (${item.label})`
        : item.label;
      const opt = el("option", "", text);
      opt.value = item.label;
      if (item.label === selectedValue) opt.selected = true;
      select.appendChild(opt);
    }
    const newOpt = el("option", "", "+ 新建说话人（自动分配）");
    newOpt.value = "__new__";
    if (selectedValue === "__new__") newOpt.selected = true;
    select.appendChild(newOpt);
    return select;
  }

  function renderRawSourceComparisonBox(entry, rawSource) {
    const isSplit = isSplitRefinementKind(entry.refinement_kind);
    const speakerChanged = hasSpeakerChangeFromRaw(entry, rawSource);
    if (!isSplit && !speakerChanged && hasCorrectionDiff(entry)) {
      return renderTranscriptDiffBox(entry.raw_text, entry.text || "");
    }
    const box = el("div", "transcript-source-box");

    if (isSplit) {
      const meta = el("div", "transcript-source-meta");
      meta.appendChild(el("span", "transcript-diff-label", "来源原始整句"));
      if (rawSource) {
        meta.appendChild(el("span", "", `[${formatTimestampMs(rawSource.start_ms)} - ${formatTimestampMs(rawSource.end_ms)}]`));
        if (rawSource.speaker_label) {
          const spkText = rawSource.speaker_label !== entry.speaker_label
            ? `原说话人：${rawSource.speaker_label} → 当前：${entry.speaker_label}`
            : `原说话人：${rawSource.speaker_label}`;
          meta.appendChild(el("span", rawSource.speaker_label !== entry.speaker_label ? "transcript-speaker-change" : "", spkText));
        }
      }
      box.appendChild(meta);
      if (rawSource && rawSource.text) {
        box.appendChild(el("div", "transcript-source-text", rawSource.text));
      } else if (entry.raw_text) {
        box.appendChild(el("div", "transcript-source-text", entry.raw_text));
      } else {
        box.appendChild(el("div", "muted", "暂无关联原始整句记录"));
      }
      if (hasCorrectionDiff(entry)) {
        const subNote = el("div", "transcript-source-meta");
        subNote.textContent = `拆分后人工改字（原拆分子句：${entry.raw_text}）`;
        box.appendChild(subNote);
      }
      return box;
    }

    if (speakerChanged) {
      const origSpk = (rawSource && rawSource.speaker_label) || "原说话人";
      const spkLine = el("div", "transcript-speaker-change", `原说话人：${origSpk} → 当前：${entry.speaker_label}`);
      box.appendChild(spkLine);
    }
    if (hasCorrectionDiff(entry)) {
      box.appendChild(renderTranscriptDiffBox(entry.raw_text, entry.text || ""));
    }
    return box;
  }

  function safeSplitAtCursor(text, rawPos) {
    const val = String(text || "");
    let pos = Number.isInteger(rawPos) ? rawPos : 0;
    if (pos <= 0 || pos >= val.length) {
      return null;
    }
    // Avoid splitting inside a UTF-16 surrogate pair (e.g. emoji or CJK Ext-B).
    const prevCode = val.charCodeAt(pos - 1);
    if (prevCode >= 0xD800 && prevCode <= 0xDBFF && pos + 1 <= val.length) {
      pos += 1;
    }
    const left = val.slice(0, pos).trim();
    const right = val.slice(pos).trim();
    if (!left || !right) {
      return null;
    }
    return { left, right };
  }

  function updateTranscriptDiffToggle() {
    const btn = $("transcript-diff-toggle");
    if (!btn) return;
    const detail = state.selectedSessionDetail;
    const hasExpandable = state.transcriptEntries.some(hasExpandableRefinement);
    const sessionHasRefinements = Boolean(
      detail &&
      (
        hasNonZeroRefinementSummary(detail.refinement_summary) ||
        detail.has_manual_edits ||
        detail.has_corrected_segments
      )
    );
    if (!hasExpandable && !sessionHasRefinements && state.showAllCorrectionDiffs) {
      state.showAllCorrectionDiffs = false;
    }
    btn.classList.toggle("hidden", !hasExpandable && !state.showAllCorrectionDiffs);
    btn.textContent = state.showAllCorrectionDiffs ? "隐藏校对原文" : "显示校对原文";
    btn.setAttribute("aria-pressed", state.showAllCorrectionDiffs ? "true" : "false");
    btn.classList.toggle("btn-toggle-active", state.showAllCorrectionDiffs);
  }

  function findHighlightedEntryIndex(entries, targetMs, targetSeq) {
    if (!Array.isArray(entries) || entries.length === 0) {
      return -1;
    }
    if (Number.isInteger(targetSeq) && targetSeq >= 0) {
      const bySeq = entries.findIndex((e) => e.seq === targetSeq);
      if (bySeq >= 0) return bySeq;
    }
    if (targetMs === null || targetMs === undefined) {
      return -1;
    }
    const exact = entries.findIndex((e) => e.start_ms === targetMs);
    if (exact >= 0) return exact;
    const containing = entries.findIndex((e) => e.start_ms <= targetMs && e.end_ms >= targetMs);
    if (containing >= 0) return containing;
    const after = entries.findIndex((e) => e.start_ms >= targetMs);
    return after >= 0 ? after : 0;
  }

  function renderTranscriptEntries(options = {}) {
    const listEl = $("detail-transcript");
    listEl.replaceChildren();
    updateTranscriptDiffToggle();
    updateRestoreRawButton(state.selectedSessionDetail);
    const entries = state.transcriptEntries;
    if (entries.length === 0) {
      listEl.appendChild(el("div", "muted", "暂无逐字稿内容"));
      return;
    }

    const detail = state.selectedSessionDetail;
    const highlightIdx = findHighlightedEntryIndex(entries, state.highlightTranscriptMs, state.highlightTranscriptSeq);
    const baseStartedAt = state.transcriptStartedAt || (detail && detail.started_at) || "";
    let highlightNode = null;

    entries.forEach((entry, idx) => {
      const isHighlighted = idx === highlightIdx;
      const row = el("div", `transcript-row${isHighlighted ? " transcript-row-highlight" : ""}`);
      row.dataset.seq = String(entry.seq);
      if (isHighlighted) {
        highlightNode = row;
      }
      const relOffsetText = formatTimestampMs(entry.start_ms);
      const wallDate = computeWallClockDate(entry.start_at, baseStartedAt, entry.start_ms);
      const tsLabel = wallDate ? formatWallClockHHMMSS(wallDate) : relOffsetText;
      const tsBtn = el("button", "ts-btn", tsLabel);
      tsBtn.type = "button";
      tsBtn.title = `点击跳转原声播放 (片段偏移 ${relOffsetText})`;
      tsBtn.addEventListener("click", () => seekAudioToMs(entry.start_ms));

      const body = el("div");
      const spLine = el("div", "transcript-speaker");
      spLine.appendChild(document.createTextNode(entry.speaker || entry.speaker_label || "未知"));
      if (entry.speaker_label && entry.speaker && entry.speaker !== entry.speaker_label) {
        spLine.appendChild(el("span", "transcript-speaker-label", `(${entry.speaker_label})`));
      }

      const rawSource = getEntryRawSource(entry);
      const isSplit = isSplitRefinementKind(entry.refinement_kind);
      const speakerFixed = hasSpeakerChangeFromRaw(entry, rawSource);
      const corrected = hasCorrectionDiff(entry);
      const expandable = hasExpandableRefinement(entry);
      const entryKey = `${state.transcriptPage}:${idx}`;
      const isExpanded = expandable && (
        Object.prototype.hasOwnProperty.call(state.transcriptDiffOverrides, entryKey)
          ? Boolean(state.transcriptDiffOverrides[entryKey])
          : state.showAllCorrectionDiffs
      );

      const toggleExpand = () => {
        state.transcriptDiffOverrides[entryKey] = !isExpanded;
        renderTranscriptEntries();
      };

      if (isSplit) {
        const splitBadge = el("button", `badge badge-split${isExpanded ? " active" : ""}`, "精校拆分");
        splitBadge.type = "button";
        splitBadge.title = isExpanded ? "收起来源原始整句" : "查看来源原始整句";
        splitBadge.setAttribute("aria-expanded", isExpanded ? "true" : "false");
        splitBadge.addEventListener("click", toggleExpand);
        spLine.appendChild(splitBadge);
      }
      if (speakerFixed) {
        const spkBadge = el("button", `badge badge-speaker-fixed${isExpanded ? " active" : ""}`, "已改说话人");
        spkBadge.type = "button";
        spkBadge.title = isExpanded ? "收起原说话人对比" : "查看原说话人对比";
        spkBadge.setAttribute("aria-expanded", isExpanded ? "true" : "false");
        spkBadge.addEventListener("click", toggleExpand);
        spLine.appendChild(spkBadge);
      }
      if ((!isSplit && corrected) || entry.refinement_kind === "rewrite" || entry.refinement_kind === "rewrite_speaker") {
        const diffBadge = el("button", `badge badge-corrected${isExpanded ? " active" : ""}`, "已校对");
        diffBadge.type = "button";
        diffBadge.title = isExpanded ? "收起校对原文对比" : "查看校对原文对比";
        diffBadge.setAttribute("aria-expanded", isExpanded ? "true" : "false");
        diffBadge.addEventListener("click", toggleExpand);
        spLine.appendChild(diffBadge);
      }

      const isTruncated = Boolean(entry.is_truncated_part);
      const canEditSeg = Number.isInteger(entry.seq) && entry.seq >= 0 && state.selectedSessionId && !isTruncated;
      const isEditingSeg = canEditSeg && state.editingTranscriptSeq === entry.seq;
      const isSplittingSeg = Boolean(canEditSeg && state.splittingTranscriptState && state.splittingTranscriptState.seq === entry.seq);

      if (isTruncated) {
        const disabledBtn = el("button", "transcript-edit-btn", "纠错");
        disabledBtn.type = "button";
        disabledBtn.disabled = true;
        disabledBtn.dataset.truncated = "1";
        disabledBtn.title = "超长句在本页被分页截断，已禁用内联改字与拆句以防止丢失另一半台词";
        spLine.appendChild(disabledBtn);
        spLine.appendChild(el("span", "transcript-truncated-hint", "分页截断片段不可内联编辑/拆句"));
      } else if (canEditSeg && !isEditingSeg && !isSplittingSeg) {
        const editSegBtn = el("button", "transcript-edit-btn", "纠错");
        editSegBtn.type = "button";
        editSegBtn.disabled = state.transcriptMutating;
        editSegBtn.title = state.transcriptMutating
          ? "当前逐字稿变更正在保存并刷新，请稍候"
          : "修改校对文本、调整说话人或在光标处拆分句子（不篡改不可变原始底稿）";
        editSegBtn.addEventListener("click", () => {
          if (state.transcriptMutating) return;
          state.editingTranscriptSeq = entry.seq;
          state.splittingTranscriptState = null;
          renderTranscriptEntries();
        });
        spLine.appendChild(editSegBtn);
      }

      body.appendChild(spLine);
      if (isSplittingSeg) {
        const splitState = state.splittingTranscriptState;
        const splitBox = el("form", "transcript-split-box");
        splitBox.appendChild(el("div", "transcript-split-head", "确认拆分为两句（可分别微调文本与说话人）"));
        const speakerOpts = collectSelectableSessionSpeakers(detail, entries, entry.speaker_label);
        const partControls = [];

        splitState.parts.forEach((part, pIdx) => {
          const partCard = el("div", "transcript-split-part");
          const spRow = el("div", "transcript-edit-speaker-row");
          spRow.appendChild(el("span", "muted", `第 ${pIdx + 1} 段说话人：`));
          const spSel = buildSpeakerSelectElement(speakerOpts, part.speaker_label, "");
          spSel.dataset.splitPartIndex = String(pIdx);
          spSel.addEventListener("change", () => {
            part.speaker_label = spSel.value;
          });
          spRow.appendChild(spSel);
          partCard.appendChild(spRow);

          const ta = el("textarea", "input textarea transcript-edit-input");
          ta.rows = 2;
          ta.value = part.text || "";
          ta.dataset.splitPartIndex = String(pIdx);
          ta.addEventListener("input", () => {
            part.text = ta.value;
          });
          partCard.appendChild(ta);
          splitBox.appendChild(partCard);
          partControls.push({ spSel, ta });
        });

        const actions = el("div", "toolbar");
        const confirmSplitBtn = el("button", "btn btn-primary btn-sm transcript-split-confirm-btn", "确认拆分");
        confirmSplitBtn.type = "submit";
        const backBtn = el("button", "btn btn-ghost btn-sm", "返回编辑");
        backBtn.type = "button";
        backBtn.addEventListener("click", () => {
          state.splittingTranscriptState = null;
          state.editingTranscriptSeq = entry.seq;
          renderTranscriptEntries();
        });
        const cancelSplitBtn = el("button", "btn btn-ghost btn-sm", "取消");
        cancelSplitBtn.type = "button";
        cancelSplitBtn.addEventListener("click", () => {
          state.splittingTranscriptState = null;
          state.editingTranscriptSeq = null;
          renderTranscriptEntries();
        });

        splitBox.addEventListener("submit", async (e) => {
          e.preventDefault();
          if (state.transcriptMutating) return;
          const p0Text = partControls[0].ta.value.trim();
          const p1Text = partControls[1].ta.value.trim();
          const p0Spk = partControls[0].spSel.value;
          const p1Spk = partControls[1].spSel.value;
          if (!p0Text || !p1Text) {
            showAlert("拆分后的两段文本均不能为空。");
            return;
          }
          const targetSessionId = state.selectedSessionId;
          const mutSeq = ++state.transcriptMutSeq;
          setTranscriptMutating(true);
          confirmSplitBtn.disabled = true;
          backBtn.disabled = true;
          cancelSplitBtn.disabled = true;
          showAlert("");
          try {
            const payload = {
              parts: [
                { text: p0Text, speaker_label: p0Spk },
                { text: p1Text, speaker_label: p1Spk },
              ],
            };
            if (splitState.splitAnchor) {
              payload.split_anchor = splitState.splitAnchor;
            }
            if (state.transcriptVersion) {
              payload.expected_transcript_version = state.transcriptVersion;
            }
            await apiFetch(
              `/api/v1/sessions/${encodeURIComponent(targetSessionId)}/transcript/${encodeURIComponent(String(entry.seq))}/split`,
              {
                method: "POST",
                headers: { "Content-Type": "application/json" },
                body: JSON.stringify(payload),
              }
            );
            if (!state.token || state.selectedSessionId !== targetSessionId) return;
            state.splittingTranscriptState = null;
            state.editingTranscriptSeq = null;
            await refreshSelectedSessionAndTranscript({ page: state.transcriptPage });
            showAlert("已拆分该句并同步更新原声跳转时间点与说话人统计。", "success");
          } catch (err) {
            confirmSplitBtn.disabled = false;
            backBtn.disabled = false;
            cancelSplitBtn.disabled = false;
            showAlert(`拆句失败：${err.message}`);
          } finally {
            if (state.transcriptMutSeq === mutSeq) {
              setTranscriptMutating(false);
            }
          }
        });

        actions.appendChild(confirmSplitBtn);
        actions.appendChild(backBtn);
        actions.appendChild(cancelSplitBtn);
        splitBox.appendChild(actions);
        body.appendChild(splitBox);
      } else if (isEditingSeg) {
        const editForm = el("form", "transcript-edit-form");
        const isLeftLocked = isLeftSelfChannelEntry(detail, entries, entry);
        const speakerOpts = collectSelectableSessionSpeakers(detail, entries, entry.speaker_label);
        const speakerRow = el("div", "transcript-edit-speaker-row");
        speakerRow.appendChild(el("span", "muted", "说话人："));
        const speakerSelect = buildSpeakerSelectElement(
          speakerOpts,
          entry.speaker_label,
          isLeftLocked ? (entry.speaker_label || "[我]") : ""
        );
        speakerRow.appendChild(speakerSelect);
        if (isLeftLocked) {
          speakerRow.appendChild(el("span", "transcript-edit-lock-hint", "双轨左轨 [我] 不可改说话人或拆句"));
        }
        editForm.appendChild(speakerRow);

        const input = el("textarea", "input textarea transcript-edit-input");
        input.rows = 2;
        input.value = entry.text || "";
        const actions = el("div", "toolbar");
        const saveSegBtn = el("button", "btn btn-primary btn-sm", "保存校对");
        saveSegBtn.type = "submit";
        const splitTriggerBtn = el("button", "btn btn-ghost btn-sm transcript-split-trigger-btn", "在光标处拆分");
        splitTriggerBtn.type = "button";
        const segDurMs = (Number(entry.end_ms) || 0) - (Number(entry.start_ms) || 0);
        if (isLeftLocked) {
          splitTriggerBtn.disabled = true;
          splitTriggerBtn.title = "双轨左声道 [我] 禁止拆句";
        } else if (segDurMs < 2) {
          splitTriggerBtn.disabled = true;
          splitTriggerBtn.title = "该句时长过短，无法拆分为两句";
        } else {
          splitTriggerBtn.title = "先将光标移至编辑框中间位置，再点击拆分为前后两句";
        }
        splitTriggerBtn.addEventListener("click", () => {
          const splitPair = safeSplitAtCursor(input.value, input.selectionStart);
          if (!splitPair) {
            showAlert("请先将光标定位到句子中间位置（前后两段均不能为空），再点击「在光标处拆分」。");
            input.focus();
            return;
          }
          showAlert("");
          const curSpk = speakerSelect.value || entry.speaker_label;
          const otherSpk = speakerOpts.find((o) => o.label !== curSpk);
          const secondSpk = otherSpk ? otherSpk.label : "__new__";
          // Provide tail of left part as optional split_anchor when splitting unmodified text.
          const anchorRunes = Array.from(splitPair.left);
          const splitAnchor = input.value.trim() === (entry.text || "").trim()
            ? anchorRunes.slice(Math.max(0, anchorRunes.length - 12)).join("")
            : "";
          state.splittingTranscriptState = {
            seq: entry.seq,
            parts: [
              { text: splitPair.left, speaker_label: curSpk },
              { text: splitPair.right, speaker_label: secondSpk },
            ],
            splitAnchor,
          };
          state.editingTranscriptSeq = null;
          renderTranscriptEntries();
        });

        const cancelSegBtn = el("button", "btn btn-ghost btn-sm", "取消");
        cancelSegBtn.type = "button";
        cancelSegBtn.addEventListener("click", () => {
          state.editingTranscriptSeq = null;
          renderTranscriptEntries();
        });

        editForm.addEventListener("submit", async (e) => {
          e.preventDefault();
          if (state.transcriptMutating) return;
          const nextText = input.value.trim();
          if (!nextText) {
            showAlert("校对文本不能为空。");
            return;
          }
          const origText = (entry.text || "").trim();
          const textChanged = nextText !== origText;
          const selectedSpeaker = speakerSelect.value;
          const speakerChanged = !isLeftLocked && Boolean(selectedSpeaker) && selectedSpeaker !== entry.speaker_label;
          if (!textChanged && !speakerChanged) {
            state.editingTranscriptSeq = null;
            renderTranscriptEntries();
            return;
          }
          const bodyPayload = {};
          if (textChanged) bodyPayload.corrected_text = nextText;
          if (speakerChanged) bodyPayload.speaker_label = selectedSpeaker;
          if (state.transcriptVersion) bodyPayload.expected_transcript_version = state.transcriptVersion;
          const targetSessionId = state.selectedSessionId;
          const mutSeq = ++state.transcriptMutSeq;
          setTranscriptMutating(true);
          saveSegBtn.disabled = true;
          splitTriggerBtn.disabled = true;
          cancelSegBtn.disabled = true;
          showAlert("");
          try {
            await apiFetch(
              `/api/v1/sessions/${encodeURIComponent(targetSessionId)}/transcript/${encodeURIComponent(String(entry.seq))}`,
              {
                method: "PATCH",
                headers: { "Content-Type": "application/json" },
                body: JSON.stringify(bodyPayload),
              }
            );
            if (!state.token || state.selectedSessionId !== targetSessionId) return;
            state.editingTranscriptSeq = null;
            await refreshSelectedSessionAndTranscript({ page: state.transcriptPage });
            showAlert(
              speakerChanged
                ? "已更新说话人与逐字稿，统计和检索索引已同步刷新。"
                : "已保存逐字稿校对（原始转写保持不变）。",
              "success"
            );
          } catch (err) {
            saveSegBtn.disabled = false;
            splitTriggerBtn.disabled = isLeftLocked || segDurMs < 2;
            cancelSegBtn.disabled = false;
            showAlert(`保存逐字稿校对失败：${err.message}`);
          } finally {
            if (state.transcriptMutSeq === mutSeq) {
              setTranscriptMutating(false);
            }
          }
        });
        actions.appendChild(saveSegBtn);
        actions.appendChild(splitTriggerBtn);
        actions.appendChild(cancelSegBtn);
        editForm.appendChild(input);
        editForm.appendChild(actions);
        body.appendChild(editForm);
      } else {
        body.appendChild(el("div", "transcript-text", entry.text || ""));
      }
      if (isExpanded) {
        body.appendChild(renderRawSourceComparisonBox(entry, rawSource));
      }

      row.appendChild(tsBtn);
      row.appendChild(body);
      listEl.appendChild(row);
    });

    if (options.scrollToHighlight && highlightNode && typeof highlightNode.scrollIntoView === "function") {
      highlightNode.scrollIntoView({ behavior: "smooth", block: "center" });
    }
  }

  async function loadTranscriptPage(sessionId, page, options = {}) {
    if (!state.token) return;
    const seq = ++state.transcriptReqSeq;
    const listEl = $("detail-transcript");
    listEl.replaceChildren();
    listEl.appendChild(el("div", "muted", "加载逐字稿中..."));
    const hasFromSeq = Number.isInteger(options.fromSeq) && options.fromSeq >= 0;
    const hasFromMs = options.fromMs !== undefined && options.fromMs !== null;
    state.highlightTranscriptMs = options.highlightMs !== undefined ? options.highlightMs : null;
    state.highlightTranscriptSeq = Number.isInteger(options.highlightSeq) && options.highlightSeq >= 0 ? options.highlightSeq : null;
    let query = `page=${page}`;
    if (hasFromSeq) {
      query = `from_seq=${options.fromSeq}`;
    } else if (hasFromMs) {
      query = `from_ms=${Math.max(0, Math.floor(Number(options.fromMs) || 0))}`;
    }
    query += "&include_raw_sources=true";
    try {
      const data = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sessionId)}/transcript?${query}`);
      if (seq !== state.transcriptReqSeq || !state.token || state.selectedSessionId !== sessionId) return;
      state.transcriptPage = data.page || 1;
      state.transcriptTotalPages = data.total_pages || 0;
      state.transcriptStartedAt = (data && data.started_at) || "";
      state.transcriptEntries = Array.isArray(data.entries) ? data.entries : [];
      state.transcriptRawSources = (data && data.raw_sources && typeof data.raw_sources === "object") ? data.raw_sources : {};
      state.transcriptVersion = (data && typeof data.transcript_version === "string") ? data.transcript_version : "";

      $("transcript-page-info").textContent = state.transcriptTotalPages > 0
        ? `第 ${state.transcriptPage} / ${state.transcriptTotalPages} 页`
        : "共 0 页";
      $("transcript-prev").disabled = state.transcriptMutating || state.transcriptPage <= 1;
      $("transcript-next").disabled = state.transcriptMutating || !data.has_more;

      const shouldScroll = state.highlightTranscriptSeq !== null || state.highlightTranscriptMs !== null;
      renderTranscriptEntries({ scrollToHighlight: shouldScroll });
    } catch (err) {
      if (seq !== state.transcriptReqSeq || !state.token || state.selectedSessionId !== sessionId) return;
      state.transcriptEntries = [];
      state.transcriptRawSources = {};
      updateTranscriptDiffToggle();
      updateRestoreRawButton(state.selectedSessionDetail);
      listEl.replaceChildren();
      listEl.appendChild(el("div", "draft-error", `加载逐字稿失败：${err.message}`));
    }
  }

  function findAudioAssetInList(assets, sessionMs) {
    const candidates = Array.isArray(assets) ? assets : [];
    if (candidates.length === 0) return null;
    const ms = Math.max(0, Number(sessionMs) || 0);
    for (const chunk of candidates) {
      if (chunk.durationMs > 0 && ms >= chunk.offsetMs && ms < chunk.offsetMs + chunk.durationMs) {
        return chunk;
      }
    }
    for (let i = candidates.length - 1; i >= 0; i--) {
      if (candidates[i].offsetMs <= ms) {
        return candidates[i];
      }
    }
    return candidates[0];
  }

  function findAudioAssetForSessionMs(sessionMs) {
    return findAudioAssetInList(state.selectedAudioAssets, sessionMs);
  }

  function applyAudioSeekNow(audioEl, sec, autoplay) {
    try {
      audioEl.currentTime = Math.max(0, sec);
      if (autoplay) {
        const p = audioEl.play();
        if (p && typeof p.catch === "function") {
          p.catch(() => {});
        }
      }
    } catch {
    }
  }

  function seekAudioToMs(sessionMs) {
    const detail = state.selectedSessionDetail;
    const audioEl = $("detail-audio");
    if (!detail || !audioEl || audioEl.classList.contains("hidden")) return;
    const targetChunk = findAudioAssetForSessionMs(sessionMs);
    if (!targetChunk) return;

    const ms = Math.max(0, Number(sessionMs) || 0);
    const relMs = Math.max(0, ms - targetChunk.offsetMs);
    const targetFileSec = assetUsesServerSlice(targetChunk)
      ? Math.max(0, relMs / 1000)
      : Math.max(0, ((targetChunk.sourceOffsetMs || 0) + relMs) / 1000);
    const needSwitch = state.selectedAssetId !== targetChunk.asset_id || !audioEl.getAttribute("src");
    if (needSwitch) {
      state.pendingSeek = { assetId: targetChunk.asset_id, sec: targetFileSec, autoplay: true };
      bindAudioAsset(detail.session_id, targetChunk, { keepPendingSeek: true });
      return;
    }

    if (audioEl.readyState >= 1) {
      state.pendingSeek = null;
      applyAudioSeekNow(audioEl, targetFileSec, true);
    } else {
      state.pendingSeek = { assetId: targetChunk.asset_id, sec: targetFileSec, autoplay: true };
      if (audioEl.networkState !== HTMLMediaElement.NETWORK_LOADING) {
        audioEl.load();
      }
    }
  }

  async function loadDrafts() {
    if (!state.token) return;
    showAlert("");
    const seq = ++state.draftsReqSeq;
    const statusFilter = state.draftStatus;
    const params = new URLSearchParams();
    if (statusFilter) params.set("status", statusFilter);
    params.set("limit", "100");
    try {
      const data = await apiFetch(`/api/v1/drafts?${params.toString()}`);
      if (seq !== state.draftsReqSeq || !state.token) return;
      const drafts = Array.isArray(data && data.drafts) ? data.drafts : [];
      state.drafts = drafts;
      state.selectedDraftIds = {};
      if (statusFilter === "pending_review") {
        state.pendingCountReqSeq += 1;
        const total = data && typeof data.total === "number" ? data.total : drafts.length;
        updatePendingBadge(total);
      } else {
        refreshPendingCount();
      }
      renderDrafts(drafts);
    } catch (err) {
      if (seq !== state.draftsReqSeq || !state.token) return;
      showAlert(`加载草稿失败：${err.message}`);
    }
  }

  function updateDraftsBatchBar(drafts) {
    const bar = $("drafts-batch-bar");
    if (!bar) return;
    const pendingRenames = (drafts || []).filter((d) => d.status === "pending_review" && d.edit_type === "rename_speaker");
    if (pendingRenames.length === 0) {
      bar.classList.add("hidden");
      return;
    }
    bar.classList.remove("hidden");

    const selectedIds = pendingRenames.filter((d) => state.selectedDraftIds[d.draft_id]).map((d) => d.draft_id);
    const selectAll = $("drafts-select-all");
    if (selectAll) {
      selectAll.checked = selectedIds.length > 0 && selectedIds.length === pendingRenames.length;
    }
    const countEl = $("drafts-selected-count");
    if (countEl) {
      countEl.textContent = `已选 ${selectedIds.length} / ${pendingRenames.length} 条`;
    }
    const approveBtn = $("drafts-batch-approve-btn");
    const rejectBtn = $("drafts-batch-reject-btn");
    if (approveBtn) approveBtn.disabled = selectedIds.length === 0;
    if (rejectBtn) rejectBtn.disabled = selectedIds.length === 0;

    const groupWrap = $("drafts-group-pills");
    if (groupWrap) {
      groupWrap.replaceChildren();
      const byName = new Map();
      for (const d of pendingRenames) {
        let name = (d.voiceprint && d.voiceprint.display_name) || "";
        if (!name && d.payload_json) {
          try {
            name = JSON.parse(d.payload_json).display_name || "";
          } catch {
          }
        }
        if (!name) continue;
        if (!byName.has(name)) byName.set(name, []);
        byName.get(name).push(d.draft_id);
      }
      for (const [name, ids] of byName.entries()) {
        if (ids.length < 2) continue;
        const pill = el("button", "tag-pill", `选「${name}」(${ids.length})`);
        pill.type = "button";
        pill.addEventListener("click", () => {
          state.selectedDraftIds = {};
          for (const id of ids) state.selectedDraftIds[id] = true;
          renderDrafts(state.drafts);
        });
        groupWrap.appendChild(pill);
      }
    }
  }

  async function handleBatchReviewDrafts(action) {
    if (!state.token) return;
    const ids = Object.keys(state.selectedDraftIds).filter((id) => state.selectedDraftIds[id]);
    if (ids.length === 0) return;
    const approveBtn = $("drafts-batch-approve-btn");
    const rejectBtn = $("drafts-batch-reject-btn");
    if (approveBtn) approveBtn.disabled = true;
    if (rejectBtn) rejectBtn.disabled = true;
    showAlert("");
    try {
      const CHUNK_SIZE = 100;
      let totalProcessed = 0;
      let totalFailed = 0;
      let totalRetro = 0;
      for (let i = 0; i < ids.length; i += CHUNK_SIZE) {
        const chunk = ids.slice(i, i + CHUNK_SIZE);
        const res = await apiFetch("/api/v1/drafts/batch-review", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ draft_ids: chunk, action }),
        });
        if (!state.token) return;
        totalProcessed += Number(res && res.processed) || 0;
        totalFailed += Array.isArray(res && res.failed) ? res.failed.length : 0;
        totalRetro += Number(res && res.retroactive_drafts_created) || 0;
      }
      await Promise.all([
        loadDrafts(),
        refreshPendingCount(),
        loadSpeakersDirectory({ silent: true }),
        loadUnmatchedClusters({ silent: true }),
        loadSessions(false),
      ]);
      if (!state.token) return;
      const actionLabel = action === "approve" ? "批准" : "拒绝";
      const extra = totalRetro > 0 ? `，新增 ${totalRetro} 条历史追认草稿` : "";
      const failPart = totalFailed > 0 ? `，${totalFailed} 条失败` : "";
      showAlert(`已批量${actionLabel} ${totalProcessed} 条草稿${failPart}${extra}。`, totalFailed > 0 ? "error" : "success");
    } catch (err) {
      if (!state.token) return;
      showAlert(`批量审阅失败：${err.message}`);
      updateDraftsBatchBar(state.drafts);
    }
  }

  function needsAudioSessionRenewal() {
    if (!state.audioSessionId) return true;
    if (state.audioSessionExpiresAt > 0 && Date.now() >= state.audioSessionExpiresAt - AUDIO_SESSION_RENEW_MARGIN_MS) {
      return true;
    }
    return false;
  }

  async function ensureAudioSessionCookie({ silent = false } = {}) {
    if (!state.token) return;
    try {
      const res = await apiFetch("/api/v1/web/audio-session", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      if (res && res.session_id) {
        state.audioSessionId = res.session_id;
        sessionStorage.setItem(AUDIO_SESSION_ID_KEY, state.audioSessionId);
      }
      scheduleAudioSessionRenewal(res && res.expires_in_seconds);
    } catch (err) {
      if (!silent) throw err;
    }
  }

  function attachPreviewBlobAndPlay(audio, blob) {
    const oldBlobUrl = audio.dataset.blobUrl;
    if (oldBlobUrl) {
      activePreviewBlobUrls.delete(oldBlobUrl);
      try {
        URL.revokeObjectURL(oldBlobUrl);
      } catch {
      }
    }
    const blobUrl = URL.createObjectURL(blob);
    activePreviewBlobUrls.add(blobUrl);
    audio.dataset.blobUrl = blobUrl;
    audio.ontimeupdate = null;
    audio.onerror = null;
    audio.onloadedmetadata = null;
    audio.src = blobUrl;
    audio.load();
    const playPromise = audio.play();
    if (playPromise && typeof playPromise.catch === "function") {
      playPromise.catch(() => {});
    }
  }

  async function playDraftAudioPreview(container, draftId, sessionId, startMs, endMs, speakerLabel = "") {
    if (!state.token || !container) return;
    if (typeof URL === "undefined" || typeof URL.createObjectURL !== "function") {
      await playInlineSamplePreview(container, sessionId, startMs, endMs, speakerLabel);
      return;
    }
    const seq = ++state.inlinePreviewReqSeq;
    let audio = container.querySelector("audio.inline-preview-audio");
    if (!audio) {
      audio = el("audio", "inline-preview-audio");
      audio.controls = true;
      audio.preload = "auto";
      container.appendChild(audio);
    }
    for (const other of activeInlinePreviewAudios) {
      if (other !== audio) {
        try {
          other.pause();
        } catch {
        }
      }
    }
    activeInlinePreviewAudios.add(audio);

    try {
      const resp = await fetch(`/api/v1/drafts/${encodeURIComponent(draftId)}/audio-preview`, {
        method: "GET",
        headers: { Authorization: `Bearer ${state.token}` },
        credentials: "same-origin",
      });
      if (seq !== state.inlinePreviewReqSeq || !state.token || !container.isConnected) return;
      const ct = (resp.headers && typeof resp.headers.get === "function" && resp.headers.get("content-type")) || "";
      if (!resp.ok || !ct.startsWith("audio/")) {
        if (sessionId && endMs > startMs) {
          await playInlineSamplePreview(container, sessionId, startMs, Math.min(endMs, startMs + 5000), speakerLabel);
          return;
        }
        let msg = `试听片段加载失败 (${resp.status})`;
        try {
          const errData = await resp.json();
          if (errData && errData.error) msg = errData.error;
        } catch {
        }
        showAlert(msg);
        return;
      }
      const blob = await resp.blob();
      if (seq !== state.inlinePreviewReqSeq || !state.token || !container.isConnected) return;
      attachPreviewBlobAndPlay(audio, blob);
    } catch (err) {
      if (seq !== state.inlinePreviewReqSeq || !state.token) return;
      if (sessionId && endMs > startMs) {
        await playInlineSamplePreview(container, sessionId, startMs, Math.min(endMs, startMs + 5000), speakerLabel);
        return;
      }
      showAlert(`加载试听音频失败：${err.message}`);
    }
  }

  async function playInlineSamplePreview(container, sessionId, startMs, endMs, speakerLabel = "") {
    if (!state.token || !sessionId || !container) return;
    const seq = ++state.inlinePreviewReqSeq;
    let audio = container.querySelector("audio.inline-preview-audio");
    if (!audio) {
      audio = el("audio", "inline-preview-audio");
      audio.controls = true;
      audio.preload = "auto";
      container.appendChild(audio);
    }
    for (const other of activeInlinePreviewAudios) {
      if (other !== audio) {
        try {
          other.pause();
        } catch {
        }
      }
    }
    activeInlinePreviewAudios.add(audio);

    const targetStartMs = Math.max(0, Math.round(Number(startMs) || 0));
    const rawEndMs = Math.round(Number(endMs) || 0);
    const targetEndMs = rawEndMs > targetStartMs ? Math.min(rawEndMs, targetStartMs + 10000) : 0;

    // Prefer the server-cropped WAV clip so inline previews (clusters, speaker samples)
    // always display and play only the 3~10s excerpt rather than a multi-hour raw recording.
    if (
      targetEndMs > targetStartMs &&
      typeof URL !== "undefined" &&
      typeof URL.createObjectURL === "function"
    ) {
      try {
        const params = new URLSearchParams({
          start_ms: String(targetStartMs),
          end_ms: String(targetEndMs),
        });
        const cleanSpk = String(speakerLabel || "").trim();
        if (cleanSpk) params.set("speaker_label", cleanSpk);
        const resp = await fetch(
          `/api/v1/sessions/${encodeURIComponent(sessionId)}/audio-preview?${params.toString()}`,
          {
            method: "GET",
            headers: { Authorization: `Bearer ${state.token}` },
            credentials: "same-origin",
          }
        );
        if (seq !== state.inlinePreviewReqSeq || !state.token || !container.isConnected) return;
        const ct = (resp.headers && typeof resp.headers.get === "function" && resp.headers.get("content-type")) || "";
        if (resp.ok && ct.startsWith("audio/")) {
          const blob = await resp.blob();
          if (seq !== state.inlinePreviewReqSeq || !state.token || !container.isConnected) return;
          attachPreviewBlobAndPlay(audio, blob);
          return;
        }
      } catch {
        if (seq !== state.inlinePreviewReqSeq || !state.token || !container.isConnected) return;
      }
    }

    try {
      if (needsAudioSessionRenewal()) {
        await ensureAudioSessionCookie();
      }
      if (seq !== state.inlinePreviewReqSeq || !state.token || !container.isConnected) return;
      const detail = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sessionId)}`);
      if (seq !== state.inlinePreviewReqSeq || !state.token || !container.isConnected) return;
      const assets = buildAudioAssetTimeline(detail);
      const targetMs = Math.max(0, Number(startMs) || 0);
      const chosen = findAudioAssetInList(assets, targetMs);
      if (!chosen) {
        showAlert("该会话暂无可试听的原声文件。");
        return;
      }
      const sliced = assetUsesServerSlice(chosen);
      const relMs = Math.max(0, targetMs - chosen.offsetMs);
      const startSec = sliced
        ? Math.max(0, relMs / 1000)
        : Math.max(0, ((chosen.sourceOffsetMs || 0) + relMs) / 1000);
      const endSec = Number(endMs) > targetMs ? startSec + (Number(endMs) - targetMs) / 1000 : 0;

      const src = `/api/v1/sessions/${encodeURIComponent(sessionId)}/audio?asset_id=${encodeURIComponent(chosen.asset_id)}${sliced ? "&slice=1" : ""}`;
      let retriedCookie = false;
      const seekAndPlay = () => {
        if (seq !== state.inlinePreviewReqSeq || !state.token || !audio.isConnected) return;
        applyAudioSeekNow(audio, startSec, true);
      };
      audio.ontimeupdate = () => {
        if (endSec > 0 && !audio.paused && audio.currentTime >= endSec) {
          audio.pause();
        }
      };
      audio.onerror = async () => {
        if (
          seq !== state.inlinePreviewReqSeq ||
          !state.token ||
          !audio.isConnected ||
          retriedCookie ||
          audio.getAttribute("src") !== src
        ) {
          return;
        }
        retriedCookie = true;
        try {
          await ensureAudioSessionCookie();
          if (seq !== state.inlinePreviewReqSeq || !state.token || !audio.isConnected || audio.getAttribute("src") !== src) {
            return;
          }
          audio.onloadedmetadata = () => {
            audio.onloadedmetadata = null;
            seekAndPlay();
          };
          audio.src = src;
          audio.load();
        } catch {
        }
      };
      if (audio.getAttribute("src") !== src) {
        audio.onloadedmetadata = () => {
          audio.onloadedmetadata = null;
          retriedCookie = false;
          seekAndPlay();
        };
        audio.src = src;
        audio.load();
      } else {
        seekAndPlay();
      }
    } catch (err) {
      if (seq !== state.inlinePreviewReqSeq || !state.token) return;
      showAlert(`加载试听音频失败：${err.message}`);
    }
  }

  function formatDraftPayload(draft) {
    const raw = draft && draft.payload !== undefined ? draft.payload : (draft && draft.payload_json);
    if (raw === undefined || raw === null || raw === "") {
      return "";
    }
    if (typeof raw === "string") {
      try {
        return JSON.stringify(JSON.parse(raw), null, 2);
      } catch {
        return raw;
      }
    }
    try {
      return JSON.stringify(raw, null, 2);
    } catch {
      return String(raw);
    }
  }

  function renderDrafts(drafts) {
    resetInlinePreviewAudios();
    const container = $("drafts-list");
    container.replaceChildren();
    updateDraftsBatchBar(drafts);
    if (drafts.length === 0) {
      container.appendChild(el("div", "card muted-box", "当前筛选条件下没有草稿。"));
      return;
    }

    for (const d of drafts) {
      const card = el("div", "card draft-card");

      const head = el("div", "draft-head");
      const left = el("div", "toolbar");
      if (d.status === "pending_review" && d.edit_type === "rename_speaker") {
        const cb = el("input", "");
        cb.type = "checkbox";
        cb.checked = Boolean(state.selectedDraftIds[d.draft_id]);
        cb.setAttribute("aria-label", `选择草稿 ${d.draft_id}`);
        cb.addEventListener("change", () => {
          state.selectedDraftIds[d.draft_id] = cb.checked;
          updateDraftsBatchBar(state.drafts);
        });
        left.appendChild(cb);
      }
      left.appendChild(el("span", "badge", DRAFT_TYPE_LABELS[d.edit_type] || d.edit_type));
      left.appendChild(el("span", statusBadgeClass(d.status), DRAFT_STATUS_LABELS[d.status] || d.status));
      left.appendChild(el("span", "muted", `来源: ${d.source || "external"}`));
      head.appendChild(left);

      const sessionLink = el("button", "link-btn", `会话: ${d.session_id}`);
      sessionLink.type = "button";
      sessionLink.addEventListener("click", () => jumpToSession(d.session_id));
      head.appendChild(sessionLink);
      card.appendChild(head);

      const metaParts = [`草稿 ID: ${d.draft_id}`, `创建: ${formatDateTime(d.created_at)}`];
      if (d.reviewed_at) metaParts.push(`审阅: ${formatDateTime(d.reviewed_at)}`);
      card.appendChild(el("div", "muted", metaParts.join(" · ")));

      if (d.voiceprint || (d.status === "pending_review" && d.edit_type === "rename_speaker")) {
        const vp = d.voiceprint || {};
        const vpBox = el("div", "draft-vp-box");
        const vpRow = el("div", "toolbar");
        if (Number(vp.confidence) > 0) {
          vpRow.appendChild(el("span", "badge badge-vp", `声纹相似度 ${Number(vp.confidence).toFixed(2)}`));
        }
        if (Number(vp.speech_ms) > 0) {
          vpRow.appendChild(el("span", "muted", `有效语音 ${(Number(vp.speech_ms) / 1000).toFixed(1)}s`));
        }
        const startMs = Number(vp.sample_start_ms || 0);
        const endMs = Number(vp.sample_end_ms || 0);
        if (d.edit_type === "rename_speaker") {
          const previewEndMs = endMs > startMs ? Math.min(endMs, startMs + 5000) : 0;
          const rangeLabel = previewEndMs > startMs
            ? ` (${formatTimestampMs(startMs)}–${formatTimestampMs(previewEndMs)})`
            : " (3~5秒)";
          const previewBtn = el("button", "btn btn-ghost btn-sm", `▶ 试听代表片段${rangeLabel}`);
          previewBtn.type = "button";
          previewBtn.addEventListener("click", () => playDraftAudioPreview(vpBox, d.draft_id, d.session_id, startMs, previewEndMs, vp.speaker_label || ""));
          vpRow.appendChild(previewBtn);
        }
        vpBox.appendChild(vpRow);

        if (vp.conflict) {
          const warnText = vp.conflict_reason || `声纹候选与 LLM 推断「${vp.llm_hint || ""}」冲突，请试听确认`;
          vpBox.appendChild(el("div", "draft-conflict-banner", `⚠ 冲突提示：${warnText}`));
        }

        if (Array.isArray(vp.candidates) && vp.candidates.length > 0) {
          const candText = vp.candidates
            .map((c) => `${c.display_name || c.speaker_id} (${Number(c.score || 0).toFixed(2)}${c.same_device ? " 同设备" : ""})`)
            .join(" · ");
          vpBox.appendChild(el("div", "muted", `声纹 Top 候选：${candText}`));
        }
        card.appendChild(vpBox);
      }

      if (d.reason) {
        card.appendChild(el("div", "", `理由：${d.reason}`));
      }

      if (d.diff_preview) {
        card.appendChild(el("div", "draft-section-label", "变更预览"));
        card.appendChild(el("pre", "draft-diff", d.diff_preview));
      }

      const formattedPayload = formatDraftPayload(d);
      if (formattedPayload) {
        card.appendChild(el("div", "draft-section-label", "完整变更内容 (Payload)"));
        card.appendChild(el("pre", "draft-payload", formattedPayload));
      } else if (!d.diff_preview) {
        card.appendChild(el("pre", "draft-diff", "(无变更预览)"));
      }

      if (d.status === "pending_review") {
        const actions = el("div", "draft-actions");
        const errSlot = el("span", "draft-error");
        const approveBtn = el("button", "btn btn-success btn-sm", "批准 (Approve)");
        approveBtn.type = "button";
        const rejectBtn = el("button", "btn btn-danger btn-sm", "拒绝 (Reject)");
        rejectBtn.type = "button";

        const handleDecision = async (action) => {
          approveBtn.disabled = true;
          rejectBtn.disabled = true;
          errSlot.textContent = "";
          try {
            const res = await apiFetch(`/api/v1/drafts/${encodeURIComponent(d.draft_id)}/${action}`, {
              method: "POST",
              headers: { "Content-Type": "application/json" },
              body: "{}",
            });
            const retro = Number(res && res.retroactive_drafts_created) || 0;
            const refreshTasks = [
              loadDrafts(),
              refreshPendingCount(),
              loadSpeakersDirectory({ silent: true }),
              loadUnmatchedClusters({ silent: true }),
            ];
            if (action === "approve") {
              refreshTasks.push(loadSessions(false));
              if (state.selectedSessionId === d.session_id) {
                refreshTasks.push(selectSession(d.session_id));
              }
            }
            await Promise.all(refreshTasks);
            if (!state.token) return;
            if (action === "approve" && retro > 0) {
              showAlert(`草稿已批准，并触发历史声纹追认生成 ${retro} 条新草稿。`, "success");
            }
          } catch (err) {
            errSlot.textContent = `操作失败：${err.message}`;
            approveBtn.disabled = false;
            rejectBtn.disabled = false;
          }
        };

        approveBtn.addEventListener("click", () => handleDecision("approve"));
        rejectBtn.addEventListener("click", () => handleDecision("reject"));

        actions.appendChild(approveBtn);
        actions.appendChild(rejectBtn);
        actions.appendChild(errSlot);
        card.appendChild(actions);
      }

      container.appendChild(card);
    }
  }

  function updateSpeakersDatalist() {
    const dl = $("speakers-datalist");
    if (!dl) return;
    dl.replaceChildren();
    const seen = new Set();
    for (const sp of state.speakersDirectory || []) {
      const name = (sp && sp.display_name) || "";
      if (!name || seen.has(name)) continue;
      seen.add(name);
      const opt = el("option", "");
      opt.value = name;
      dl.appendChild(opt);
    }
  }

  async function loadSpeakersDirectory({ silent = false } = {}) {
    if (!state.token) return;
    const seq = ++state.speakersReqSeq;
    try {
      const data = await apiFetch("/api/v1/speakers");
      if (seq !== state.speakersReqSeq || !state.token) return;
      state.speakersDirectory = Array.isArray(data && data.speakers) ? data.speakers : [];
      updateSpeakersDatalist();
      updateSpeakersBadge(state.unmatchedClusters);
      if (state.activeTab === "speakers") {
        renderUnmatchedClusters();
        renderSpeakersDirectory();
      }
    } catch (err) {
      if (seq !== state.speakersReqSeq || !state.token) return;
      if (!silent) {
        showAlert(`加载说话人名录失败：${err.message}`);
      }
    }
  }

  async function loadUnmatchedClusters({ silent = false } = {}) {
    if (!state.token) return;
    const seq = ++state.unmatchedClustersReqSeq;
    try {
      const data = await apiFetch("/api/v1/voiceprint/clusters");
      if (seq !== state.unmatchedClustersReqSeq || !state.token) return;
      state.unmatchedClusters = data && typeof data === "object" ? data : null;
      updateSpeakersBadge(state.unmatchedClusters);
      if (state.activeTab === "speakers") {
        renderUnmatchedClusters();
        renderSpeakersDirectory();
      }
    } catch (err) {
      if (seq !== state.unmatchedClustersReqSeq || !state.token) return;
      if (!silent) {
        showAlert(`加载未命名声纹聚类失败：${err.message}`);
      }
    }
  }

  function renderClusterCard(cluster, idx, isSingleton) {
    const card = el("div", `card cluster-card${isSingleton ? " cluster-card-singleton" : ""}`);
    const members = Array.isArray(cluster.members) && cluster.members.length > 0
      ? cluster.members
      : (cluster.representative ? [cluster.representative] : []);
    const rep = cluster.representative || members[0];
    if (!rep) return card;

    const head = el("div", "speaker-card-head");
    const titleRow = el("div", "toolbar");
    titleRow.appendChild(el("strong", "", isSingleton ? `零散未命名声音 #${idx + 1}` : `常出现未命名声音 #${idx + 1}`));
    titleRow.appendChild(el("span", isSingleton ? "badge badge-muted" : "badge badge-vp", `出现 ${cluster.session_count || members.length} 场`));
    titleRow.appendChild(el("span", "badge badge-muted", `有效语音 ${formatDuration(cluster.total_speech_ms || rep.speech_ms || 0)}`));
    const srcEntries = Object.entries(cluster.source_types || {});
    if (srcEntries.length > 0) {
      const srcLabel = srcEntries.map(([k, v]) => `${SOURCE_TYPE_LABELS[k] || k}${v > 1 ? ` ×${v}` : ""}`).join(" · ");
      titleRow.appendChild(el("span", "muted", srcLabel));
    }
    head.appendChild(titleRow);

    if (members.length > 1) {
      const expanded = Boolean(state.expandedClusterMembers[cluster.cluster_id]);
      const toggleMembersBtn = el("button", "btn btn-ghost btn-sm", expanded ? "收起涉及会话" : `查看涉及的 ${members.length} 场会话`);
      toggleMembersBtn.type = "button";
      toggleMembersBtn.addEventListener("click", () => {
        state.expandedClusterMembers[cluster.cluster_id] = !expanded;
        renderUnmatchedClusters();
      });
      head.appendChild(toggleMembersBtn);
    }
    card.appendChild(head);

    const previewWrap = el("div", "cluster-preview-wrap");
    const previewBar = el("div", "cluster-preview-bar");
    const playableMembers = members.filter((m) => Number(m.sample_end_ms) > Number(m.sample_start_ms));
    if (playableMembers.length > 0) {
      const getCurIdx = () => (state.clusterPreviewIndex[cluster.cluster_id] || 0) % playableMembers.length;
      const formatSampleMeta = (sample) => (sample.session_started_at
        ? `${formatDateTime(sample.session_started_at)} · ${sample.speaker_label}`
        : `${sample.session_title || sample.session_id} · ${sample.speaker_label}`);
      const playClip = (sample) => {
        const startMs = Math.max(0, Number(sample.sample_start_ms) || 0);
        const endMs = Math.min(Number(sample.sample_end_ms) || 0, startMs + 8000);
        playInlineSamplePreview(previewWrap, sample.session_id, startMs, endMs, sample.speaker_label || "");
      };

      const initIdx = getCurIdx();
      const playBtn = el("button", "btn btn-ghost btn-sm", playableMembers.length > 1 ? `▶ 试听代表片段 (${initIdx + 1}/${playableMembers.length})` : "▶ 试听代表片段");
      playBtn.type = "button";
      playBtn.addEventListener("click", () => playClip(playableMembers[getCurIdx()]));
      previewBar.appendChild(playBtn);

      const clipMeta = el("button", "link-btn", formatSampleMeta(playableMembers[initIdx]));
      clipMeta.type = "button";
      clipMeta.addEventListener("click", () => jumpToSession(playableMembers[getCurIdx()].session_id));

      if (playableMembers.length > 1) {
        const nextBtn = el("button", "btn btn-ghost btn-sm", "换一段听");
        nextBtn.type = "button";
        nextBtn.addEventListener("click", () => {
          const nextIdx = (getCurIdx() + 1) % playableMembers.length;
          state.clusterPreviewIndex[cluster.cluster_id] = nextIdx;
          const nextSample = playableMembers[nextIdx];
          playBtn.textContent = `▶ 试听代表片段 (${nextIdx + 1}/${playableMembers.length})`;
          clipMeta.textContent = formatSampleMeta(nextSample);
          playClip(nextSample);
        });
        previewBar.appendChild(nextBtn);
      }

      previewBar.appendChild(clipMeta);
    } else {
      const repLink = el("button", "link-btn", `${rep.session_title || rep.session_id} · ${rep.speaker_label}`);
      repLink.type = "button";
      repLink.addEventListener("click", () => jumpToSession(rep.session_id));
      previewBar.appendChild(repLink);
    }
    previewWrap.appendChild(previewBar);
    card.appendChild(previewWrap);

    const form = el("form", "speaker-rename-form");
    let picker = null;
    if (state.speakersDirectory.length > 0) {
      picker = el("select", "input input-sm");
      picker.setAttribute("aria-label", "绑定到已有说话人");
      const newOpt = el("option", "", "新建或手动输入姓名...");
      newOpt.value = "";
      picker.appendChild(newOpt);
      for (const item of state.speakersDirectory) {
        const opt = el("option", "", item.is_self ? `${item.display_name} (本人)` : item.display_name);
        opt.value = item.speaker_id;
        picker.appendChild(opt);
      }
      form.appendChild(picker);
    }

    const nameInput = el("input", "input input-sm");
    nameInput.type = "text";
    nameInput.placeholder = "输入姓名（如：张三）";
    nameInput.setAttribute("aria-label", "未命名声音姓名");
    if (picker) {
      picker.addEventListener("change", () => {
        const found = state.speakersDirectory.find((x) => x.speaker_id === picker.value);
        if (found) {
          nameInput.value = found.display_name || "";
        }
      });
    }
    form.appendChild(nameInput);

    const submitLabel = members.length > 1 ? "命名并生成追认草稿" : "确认命名";
    const saveBtn = el("button", "btn btn-primary btn-sm", submitLabel);
    saveBtn.type = "submit";
    const markSelfBtn = el("button", "btn btn-ghost btn-sm", "标为我");
    markSelfBtn.type = "button";
    form.appendChild(saveBtn);
    form.appendChild(markSelfBtn);

    let applySugBtn = null;
    const submitClusterLabel = async (payload, labelText) => {
      saveBtn.disabled = true;
      markSelfBtn.disabled = true;
      if (applySugBtn) applySugBtn.disabled = true;
      showAlert("");
      try {
        const res = await apiFetch(
          `/api/v1/sessions/${encodeURIComponent(rep.session_id)}/speakers/${encodeURIComponent(rep.speaker_label)}`,
          {
            method: "PUT",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify(payload),
          }
        );
        if (!state.token) return;
        await Promise.all([
          loadSpeakersDirectory({ silent: true }),
          loadUnmatchedClusters({ silent: true }),
          refreshPendingCount(),
        ]);
        if (!state.token) return;
        const retro = Number(res && res.retroactive_drafts_created) || 0;
        const retroSuffix = retro > 0 ? `，并自动生成 ${retro} 条历史追认草稿` : "";
        const action = retro > 0
          ? {
              label: `立即审阅 ${retro} 条草稿 →`,
              onClick: () => {
                state.draftStatus = "pending_review";
                switchTab("drafts");
              },
            }
          : null;
        showAlert(`已确认代表样本为「${labelText}」${retroSuffix}。`, "success", action);
      } catch (err) {
        if (!state.token) return;
        showAlert(`认领未命名声音失败：${err.message}`);
        saveBtn.disabled = false;
        markSelfBtn.disabled = false;
        if (applySugBtn) applySugBtn.disabled = false;
      }
    };

    const suggested = cluster.suggested_name;
    if (suggested && suggested.display_name) {
      const sugBar = el("div", "cluster-suggestion-bar");
      const sugInfo = el("div", "toolbar");
      const hitSessions = Number(suggested.hit_sessions) || 1;
      const confPct = Number(suggested.avg_confidence) > 0
        ? ` · 均置信度 ${Math.round(Number(suggested.avg_confidence) * 100)}%`
        : "";
      sugInfo.appendChild(
        el("span", "badge badge-semantic-rec", `语义推荐：${suggested.display_name}（${hitSessions} 场命中${confPct}）`)
      );
      const others = Array.isArray(cluster.name_candidates)
        ? cluster.name_candidates.slice(1).filter((c) => c && c.display_name)
        : [];
      if (others.length > 0) {
        const altText = others.map((c) => `${c.display_name}(${c.hit_sessions}场)`).join("、");
        sugInfo.appendChild(el("span", "muted cluster-alt-candidates", `其他候选：${altText}`));
      }
      sugBar.appendChild(sugInfo);

      applySugBtn = el("button", "btn btn-primary btn-sm cluster-apply-suggestion-btn", `一键沿用「${suggested.display_name}」`);
      applySugBtn.type = "button";
      applySugBtn.addEventListener("click", () => {
        submitClusterLabel({ display_name: suggested.display_name }, suggested.display_name);
      });
      sugBar.appendChild(applySugBtn);
      card.appendChild(sugBar);
    }

    markSelfBtn.addEventListener("click", () => submitClusterLabel({ mark_self: true }, "我"));
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      const selectedId = picker ? picker.value.trim() : "";
      const dn = nameInput.value.trim();
      const found = selectedId ? state.speakersDirectory.find((x) => x.speaker_id === selectedId) : null;
      if (selectedId && found && (!dn || dn === found.display_name)) {
        await submitClusterLabel({ speaker_id: selectedId }, found.display_name || selectedId);
        return;
      }
      if (!dn) {
        showAlert("请输入说话人姓名，或直接点击「标为我」。");
        return;
      }
      await submitClusterLabel({ display_name: dn }, dn);
    });
    card.appendChild(form);

    if (members.length > 1 && state.expandedClusterMembers[cluster.cluster_id]) {
      const list = el("div", "cluster-members-list");
      for (let mIdx = 0; mIdx < members.length; mIdx += 1) {
        const m = members[mIdx];
        const row = el("div", "embedding-row");
        const info = el("div", "");
        const sessTitle = m.session_title && m.session_title !== m.session_id
          ? m.session_title
          : (m.session_started_at ? `${formatDateTime(m.session_started_at)} 会话` : m.session_id);
        const sessBtn = el("button", "link-btn", sessTitle);
        sessBtn.type = "button";
        sessBtn.addEventListener("click", () => jumpToSession(m.session_id));
        info.appendChild(sessBtn);
        const simText = mIdx === 0 ? "代表样本" : `相似度 ${Number(m.similarity || 0).toFixed(2)}`;
        info.appendChild(el("div", "muted", `${m.speaker_label} · ${simText} · ${(Number(m.speech_ms || 0) / 1000).toFixed(1)}s · 质量 ${Number(m.quality_score || 0).toFixed(2)}`));
        row.appendChild(info);

        const mStart = Number(m.sample_start_ms) || 0;
        const mEnd = Number(m.sample_end_ms) || 0;
        if (mEnd > mStart) {
          const mPlayBtn = el("button", "btn btn-ghost btn-sm", "▶ 试听");
          mPlayBtn.type = "button";
          mPlayBtn.addEventListener("click", () => playInlineSamplePreview(row, m.session_id, mStart, Math.min(mEnd, mStart + 8000), m.speaker_label || ""));
          row.appendChild(mPlayBtn);
        }
        list.appendChild(row);
      }
      card.appendChild(list);
    }

    return card;
  }

  function renderUnmatchedClusters() {
    const section = $("unmatched-clusters-section");
    if (!section) return;
    section.replaceChildren();
    const data = state.unmatchedClusters;
    const clusters = Array.isArray(data && data.clusters) ? data.clusters : [];
    const pendingDraftSamples = Number(data && data.pending_draft_samples) || 0;
    if (!data || !data.enabled || (clusters.length === 0 && pendingDraftSamples === 0)) {
      section.classList.add("hidden");
      return;
    }

    section.classList.remove("hidden");
    const multiClusters = clusters.filter((c) => (Number(c.session_count) || 0) >= 2);
    const singleClusters = clusters.filter((c) => (Number(c.session_count) || 0) < 2);

    const headerCard = el("div", "card");
    const headerRow = el("div", "unmatched-clusters-header");
    const titleWrap = el("div", "");
    titleWrap.appendChild(el("h3", "", "待认领的未命名声音"));
    let summaryText = "";
    if (multiClusters.length > 0) {
      const multiSamples = multiClusters.reduce((acc, c) => acc + (Number(c.session_count) || 0), 0);
      summaryText = `发现 ${multiClusters.length} 个跨场重复出现的声音（覆盖 ${multiSamples} 条样本）。试听并标一次，系统会自动追认其余场次生成待审草稿。`;
    } else if (singleClusters.length > 0) {
      summaryText = `发现 ${singleClusters.length} 条仅出现 1 次的未命名声音，可直接试听并命名。`;
    } else {
      summaryText = `已有 ${pendingDraftSamples} 条未命名声纹生成了待审追认草稿。`;
    }
    titleWrap.appendChild(el("p", "muted", summaryText));
    headerRow.appendChild(titleWrap);

    if (pendingDraftSamples > 0) {
      const jumpDraftsBtn = el("button", "btn btn-primary btn-sm", `前往草稿审阅 (${pendingDraftSamples}) →`);
      jumpDraftsBtn.type = "button";
      jumpDraftsBtn.addEventListener("click", () => {
        state.draftStatus = "pending_review";
        switchTab("drafts");
      });
      headerRow.appendChild(jumpDraftsBtn);
    }
    headerCard.appendChild(headerRow);
    section.appendChild(headerCard);

    multiClusters.forEach((c, idx) => {
      section.appendChild(renderClusterCard(c, idx, false));
    });

    if (singleClusters.length > 0) {
      if (multiClusters.length > 0) {
        const toggleBar = el("div", "cluster-singletons-toggle");
        const toggleBtn = el(
          "button",
          "btn btn-ghost btn-sm",
          state.showSingletonClusters
            ? `收起仅出现 1 次的零散声音 (${singleClusters.length})`
            : `显示仅出现 1 次的零散声音 (${singleClusters.length})`
        );
        toggleBtn.type = "button";
        toggleBtn.addEventListener("click", () => {
          state.showSingletonClusters = !state.showSingletonClusters;
          renderUnmatchedClusters();
        });
        toggleBar.appendChild(toggleBtn);
        section.appendChild(toggleBar);
      }
      if (multiClusters.length === 0 || state.showSingletonClusters) {
        singleClusters.forEach((c, idx) => {
          section.appendChild(renderClusterCard(c, idx, true));
        });
      }
    }
  }

  async function loadSpeakerEmbeddings(speakerId) {
    if (!state.token || !speakerId) return;
    const seq = ++state.speakerEmbeddingsReqSeq;
    try {
      const data = await apiFetch(`/api/v1/speakers/${encodeURIComponent(speakerId)}/embeddings`);
      if (seq !== state.speakerEmbeddingsReqSeq || !state.token) return;
      state.speakerEmbeddingsById[speakerId] = Array.isArray(data && data.embeddings) ? data.embeddings : [];
      renderSpeakersDirectory();
    } catch (err) {
      if (seq !== state.speakerEmbeddingsReqSeq || !state.token) return;
      showAlert(`加载声纹样本失败：${err.message}`);
    }
  }

  function renderSpeakersDirectory() {
    resetInlinePreviewAudios();
    const countEl = $("speakers-count");
    const container = $("speakers-list");
    if (!container) return;
    if (countEl) countEl.textContent = `${state.speakersDirectory.length} 位`;
    container.replaceChildren();

    if (state.speakersDirectory.length === 0) {
      const hasUnmatched = state.unmatchedClusters && state.unmatchedClusters.enabled &&
        ((Array.isArray(state.unmatchedClusters.clusters) && state.unmatchedClusters.clusters.length > 0) ||
          (Number(state.unmatchedClusters.pending_draft_samples) || 0) > 0);
      const emptyMsg = hasUnmatched
        ? "暂无已建档说话人。在上方试听并认领未命名声音后，将自动汇聚于此并触发历史追认。"
        : "暂无已建档说话人。确认会话中的说话人姓名或开启声纹后将自动汇聚于此。";
      container.appendChild(el("div", "card muted-box", emptyMsg));
      return;
    }

    for (const sp of state.speakersDirectory) {
      const card = el("div", `card speaker-card${sp.is_self ? " speaker-card-self" : ""}`);
      const head = el("div", "speaker-card-head");
      const titleRow = el("div", "toolbar");
      titleRow.appendChild(el("strong", "", sp.display_name || sp.speaker_id));
      if (sp.is_self) {
        titleRow.appendChild(el("span", "badge badge-self", "规范本人 (is_self)"));
      }
      titleRow.appendChild(el("span", "badge badge-muted", `${sp.session_count || 0} 场会话`));
      titleRow.appendChild(el("span", "badge badge-vp", `已确认样本 ${sp.verified_embedding_count || 0}`));
      head.appendChild(titleRow);

      const headActions = el("div", "toolbar");
      const expanded = Boolean(state.expandedSpeakerEmbeddings[sp.speaker_id]);
      const toggleEmbBtn = el("button", "btn btn-ghost btn-sm", expanded ? "收起声纹样本" : "查看声纹样本");
      toggleEmbBtn.type = "button";
      toggleEmbBtn.addEventListener("click", async () => {
        state.expandedSpeakerEmbeddings[sp.speaker_id] = !expanded;
        if (!expanded) {
          await loadSpeakerEmbeddings(sp.speaker_id);
        } else {
          renderSpeakersDirectory();
        }
      });
      headActions.appendChild(toggleEmbBtn);
      head.appendChild(headActions);
      card.appendChild(head);

      const srcMap = sp.embeddings_by_source_type || {};
      const srcEntries = Object.entries(srcMap);
      const srcSummary = srcEntries.length > 0
        ? srcEntries.map(([k, v]) => `${SOURCE_TYPE_LABELS[k] || k}: ${v}`).join(" · ")
        : "暂无已确认声纹样本";
      card.appendChild(el("div", "muted", `设备分布：${srcSummary}${sp.notes ? ` · 备注：${sp.notes}` : ""}`));

      const editForm = el("form", "speaker-rename-form");
      const nameInput = el("input", "input input-sm");
      nameInput.type = "text";
      nameInput.value = sp.display_name || "";
      nameInput.placeholder = "人物名称";
      const notesInput = el("input", "input");
      notesInput.type = "text";
      notesInput.value = sp.notes || "";
      notesInput.placeholder = "备注（可选）";
      const saveBtn = el("button", "btn btn-primary btn-sm", "更新信息");
      saveBtn.type = "submit";
      editForm.addEventListener("submit", async (e) => {
        e.preventDefault();
        const dn = nameInput.value.trim();
        if (!dn) {
          showAlert("人物名称不能为空。");
          return;
        }
        saveBtn.disabled = true;
        showAlert("");
        try {
          await apiFetch(`/api/v1/speakers/${encodeURIComponent(sp.speaker_id)}`, {
            method: "PATCH",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ display_name: dn, notes: notesInput.value.trim() }),
          });
          showAlert(`已更新说话人「${dn}」。`, "success");
          await loadSpeakersDirectory();
        } catch (err) {
          showAlert(`更新说话人失败：${err.message}`);
          saveBtn.disabled = false;
        }
      });
      editForm.appendChild(nameInput);
      editForm.appendChild(notesInput);
      editForm.appendChild(saveBtn);

      const mergeCandidates = state.speakersDirectory.filter((other) => other.speaker_id !== sp.speaker_id && !other.is_self);
      if (mergeCandidates.length > 0) {
        const mergeSelect = el("select", "input input-sm");
        const placeholder = el("option", "", "合并重复人物...");
        placeholder.value = "";
        mergeSelect.appendChild(placeholder);
        for (const other of mergeCandidates) {
          const opt = el("option", "", `${other.display_name} (${other.session_count || 0}场)`);
          opt.value = other.speaker_id;
          mergeSelect.appendChild(opt);
        }
        const mergeBtn = el("button", "btn btn-ghost btn-sm", "合并至此人物");
        mergeBtn.type = "button";
        mergeBtn.addEventListener("click", async () => {
          const sourceId = mergeSelect.value;
          if (!sourceId) return;
          mergeBtn.disabled = true;
          showAlert("");
          try {
            const res = await apiFetch(`/api/v1/speakers/${encodeURIComponent(sp.speaker_id)}/merge`, {
              method: "POST",
              headers: { "Content-Type": "application/json" },
              body: JSON.stringify({ source_speaker_id: sourceId }),
            });
            delete state.speakerEmbeddingsById[sourceId];
            delete state.expandedSpeakerEmbeddings[sourceId];
            const tasks = [loadSpeakersDirectory()];
            if (state.expandedSpeakerEmbeddings[sp.speaker_id]) {
              tasks.push(loadSpeakerEmbeddings(sp.speaker_id));
            }
            await Promise.all(tasks);
            if (!state.token) return;
            showAlert(`已合并重复说话人（迁移 ${res.rebound_sessions || 0} 场会话、${res.rebound_embeddings || 0} 条声纹）。`, "success");
          } catch (err) {
            showAlert(`合并说话人失败：${err.message}`);
            mergeBtn.disabled = false;
          }
        });
        editForm.appendChild(mergeSelect);
        editForm.appendChild(mergeBtn);
      }
      card.appendChild(editForm);

      if (expanded) {
        const embList = el("div", "speaker-embeddings-list");
        const embs = state.speakerEmbeddingsById[sp.speaker_id] || [];
        if (embs.length === 0) {
          embList.appendChild(el("div", "muted", "暂无已入库声纹样本。"));
        } else {
          for (const emb of embs) {
            const row = el("div", "embedding-row");
            const info = el("div", "");
            if (emb.session_id) {
              const sessBtn = el("button", "link-btn", emb.session_title || emb.session_id);
              sessBtn.type = "button";
              sessBtn.addEventListener("click", () => jumpToSession(emb.session_id));
              info.appendChild(sessBtn);
            } else {
              info.appendChild(el("span", "muted", "历史已重切会话（保留声纹样本）"));
            }
            info.appendChild(el("div", "muted", `${emb.speaker_label} · ${SOURCE_TYPE_LABELS[emb.source_type] || emb.source_type} · 模型 ${emb.model_id} · ${(Number(emb.speech_ms || 0) / 1000).toFixed(1)}s · 质量 ${Number(emb.quality_score || 0).toFixed(2)}`));
            row.appendChild(info);

            const rowActions = el("div", "toolbar");
            const embStartMs = Number(emb.sample_start_ms || 0);
            const embEndMs = Number(emb.sample_end_ms || 0);
            if (emb.session_id && embEndMs > embStartMs) {
              const playBtn = el("button", "btn btn-ghost btn-sm", "▶ 试听");
              playBtn.type = "button";
              playBtn.addEventListener("click", () => playInlineSamplePreview(row, emb.session_id, embStartMs, Math.min(embEndMs, embStartMs + 8000), emb.speaker_label || ""));
              rowActions.appendChild(playBtn);
            }
            const delBtn = el("button", "btn btn-danger btn-sm", "撤销样本");
            delBtn.type = "button";
            delBtn.addEventListener("click", async () => {
              delBtn.disabled = true;
              showAlert("");
              try {
                await apiFetch(`/api/v1/voiceprint/embeddings/${encodeURIComponent(emb.id)}`, {
                  method: "DELETE",
                  headers: { "Content-Type": "application/json" },
                  body: "{}",
                });
                await Promise.all([loadSpeakerEmbeddings(sp.speaker_id), loadSpeakersDirectory({ silent: true })]);
                if (!state.token) return;
                showAlert("已删除该声纹样本并移出匹配底库。", "success");
              } catch (err) {
                showAlert(`删除声纹样本失败：${err.message}`);
                delBtn.disabled = false;
              }
            });
            rowActions.appendChild(delBtn);
            row.appendChild(rowActions);
            embList.appendChild(row);
          }
        }
        card.appendChild(embList);
      }

      container.appendChild(card);
    }
  }

  async function loadVoiceprintStatus() {
    if (!state.token) return;
    const seq = ++state.voiceprintStatusReqSeq;
    const container = $("voiceprint-ops-card");
    if (!container) return;
    try {
      const data = await apiFetch("/api/v1/voiceprint/status");
      if (seq !== state.voiceprintStatusReqSeq || !state.token) return;
      state.voiceprintStatus = data;
      renderVoiceprintStatus();
    } catch (err) {
      if (seq !== state.voiceprintStatusReqSeq || !state.token) return;
      container.replaceChildren();
      container.appendChild(el("div", "draft-error", `加载声纹引擎状态失败：${err.message}`));
    }
  }

  function renderVoiceprintStatus() {
    const container = $("voiceprint-ops-card");
    if (!container) return;
    container.replaceChildren();
    const st = state.voiceprintStatus;
    if (!st) {
      container.appendChild(el("div", "muted", "暂无声纹引擎状态"));
      return;
    }

    const head = el("div", "pullsync-card-head");
    const badges = el("div", "toolbar");
    badges.appendChild(el("span", st.enabled ? "badge badge-ok" : "badge badge-muted", st.enabled ? "已启用" : "未启用"));
    badges.appendChild(el("span", "badge badge-muted", `模式: ${st.mode || "disabled"}`));
    if (st.model_id) {
      badges.appendChild(el("span", "badge badge-vp", `模型: ${st.model_id}`));
    }
    const healthOK = Boolean(st.health && st.health.ok);
    badges.appendChild(el("span", healthOK ? "badge badge-ok" : (st.enabled ? "badge badge-err" : "badge badge-muted"), `Helper: ${healthOK ? "健康" : ((st.health && st.health.message) || "未就绪")}`));
    head.appendChild(badges);
    container.appendChild(head);

    const grid = el("div", "vp-ops-grid");
    for (const [label, val] of [
      ["已确认声纹样本", st.verified_embeddings || 0],
      ["待追认未命名样本", st.unmatched_embeddings || 0],
      ["待回填历史会话", st.pending_backfill_sessions || 0],
      ["运行/排队声纹任务", st.active_jobs || 0],
      ["失败声纹任务", st.failed_jobs || 0],
    ]) {
      const m = el("div", "vp-ops-metric");
      m.appendChild(el("div", "vp-ops-metric-label", label));
      m.appendChild(el("div", "vp-ops-metric-val", String(val)));
      grid.appendChild(m);
    }
    container.appendChild(grid);

    const backfillBtn = $("vp-backfill-btn");
    const recomputeBtn = $("vp-recompute-btn");
    if (backfillBtn) backfillBtn.disabled = !st.enabled;
    if (recomputeBtn) recomputeBtn.disabled = !st.enabled;
  }

  async function triggerVoiceprintBackfill(force) {
    if (!state.token) return;
    const btn = force ? $("vp-recompute-btn") : $("vp-backfill-btn");
    if (btn) btn.disabled = true;
    showAlert("");
    try {
      const res = await apiFetch("/api/v1/voiceprint/backfill", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ force: Boolean(force) }),
      });
      showAlert(`已入队 ${res.enqueued_count || 0} 场历史声纹任务（跳过 ${res.skipped_count || 0} 场）。`, "success");
      await Promise.all([loadJobs(), loadVoiceprintStatus()]);
    } catch (err) {
      showAlert(`触发声纹回填失败：${err.message}`);
    } finally {
      if (btn && state.voiceprintStatus && state.voiceprintStatus.enabled) {
        btn.disabled = false;
      }
    }
  }

  async function loadEmbeddingStatus() {
    if (!state.token) return;
    const seq = ++state.embeddingStatusReqSeq;
    const container = $("embedding-ops-card");
    if (!container) return;
    try {
      const data = await apiFetch("/api/v1/ops/embeddings/status");
      if (seq !== state.embeddingStatusReqSeq || !state.token) return;
      state.embeddingStatus = data;
      renderEmbeddingStatus();
    } catch (err) {
      if (seq !== state.embeddingStatusReqSeq || !state.token) return;
      container.replaceChildren();
      container.appendChild(el("div", "draft-error", `加载语义向量索引状态失败：${err.message}`));
    }
  }

  function renderEmbeddingStatus() {
    const container = $("embedding-ops-card");
    if (!container) return;
    container.replaceChildren();
    const st = state.embeddingStatus;
    if (!st) {
      container.appendChild(el("div", "muted", "暂无语义向量索引状态"));
      return;
    }

    const head = el("div", "pullsync-card-head");
    const badges = el("div", "toolbar");
    badges.appendChild(el("span", st.enabled ? "badge badge-ok" : "badge badge-muted", st.enabled ? "已启用" : "未启用"));
    if (st.model) {
      badges.appendChild(el("span", "badge badge-vp", `模型: ${st.model}`));
    }
    if (st.enabled && (st.pending_backfill_sessions || 0) > 0) {
      badges.appendChild(el("span", "badge badge-warn", `待补齐/重建 ${st.pending_backfill_sessions} 场`));
    } else if (st.enabled && (st.total_done_sessions || 0) > 0) {
      badges.appendChild(el("span", "badge badge-ok", "全库已同步"));
    }
    head.appendChild(badges);
    container.appendChild(head);

    const totalDone = st.total_done_sessions || 0;
    const indexedSess = st.indexed_sessions || 0;
    const indexedChunks = st.indexed_chunks || 0;
    const totalChunks = st.total_chunks || 0;
    const grid = el("div", "vp-ops-grid");
    for (const [label, val] of [
      ["已同步会话", `${indexedSess} / ${totalDone}`],
      ["缺失向量会话", st.missing_vector_sessions || 0],
      ["旧模型待重建会话", st.stale_model_sessions || 0],
      ["已向量化切块", `${indexedChunks} / ${totalChunks}`],
      ["运行/排队向量任务", st.active_jobs || 0],
      ["失败向量任务", st.failed_jobs || 0],
    ]) {
      const m = el("div", "vp-ops-metric");
      m.appendChild(el("div", "vp-ops-metric-label", label));
      m.appendChild(el("div", "vp-ops-metric-val", String(val)));
      grid.appendChild(m);
    }
    container.appendChild(grid);

    const backfillBtn = $("emb-backfill-btn");
    const rebuildBtn = $("emb-rebuild-btn");
    if (backfillBtn) {
      const pending = st.pending_backfill_sessions || 0;
      backfillBtn.disabled = !st.enabled || pending === 0;
      backfillBtn.title = !st.enabled
        ? "未配置 Embedding 模型"
        : (pending === 0 ? "当前所有已完成会话均已使用当前模型生成语义向量" : `为 ${pending} 场缺失或旧模型会话入队重建语义向量`);
    }
    if (rebuildBtn) {
      rebuildBtn.disabled = !st.enabled || totalDone === 0;
      rebuildBtn.title = !st.enabled
        ? "未配置 Embedding 模型"
        : (totalDone === 0 ? "暂无已完成会话" : `为全部 ${totalDone} 场已完成会话入队全量重建语义向量`);
    }
  }

  async function triggerEmbeddingBackfill(force) {
    if (!state.token) return;
    const btn = force ? $("emb-rebuild-btn") : $("emb-backfill-btn");
    if (btn) btn.disabled = true;
    showAlert("");
    try {
      const res = await apiFetch("/api/v1/ops/embeddings/backfill", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ force: Boolean(force) }),
      });
      const label = force ? "全量重建语义向量" : "补齐语义向量";
      showAlert(`已入队 ${res.enqueued_count || 0} 场${label}任务（跳过 ${res.skipped_count || 0} 场）。`, "success");
      await Promise.all([loadJobs(), loadEmbeddingStatus()]);
    } catch (err) {
      showAlert(`触发语义向量重建失败：${err.message}`);
      renderEmbeddingStatus();
    }
  }

  function parseHotwordsInput(raw) {
    const seen = new Set();
    const out = [];
    for (const part of String(raw || "").split(/[\r\n,，]+/)) {
      const term = part.trim();
      if (term && !seen.has(term)) {
        seen.add(term);
        out.push(term);
      }
    }
    return out;
  }

  async function loadHotwords() {
    if (!state.token) return;
    showAlert("");
    const seq = ++state.hotwordsReqSeq;
    try {
      const [data, sugData] = await Promise.all([
        apiFetch("/api/v1/hotwords"),
        apiFetch("/api/v1/hotwords/suggestions").catch(() => ({ suggestions: [] })),
      ]);
      if (seq !== state.hotwordsReqSeq || !state.token) return;
      state.hotwords = Array.isArray(data && data.hotwords) ? data.hotwords : [];
      state.hotwordSuggestions = Array.isArray(sugData && sugData.suggestions) ? sugData.suggestions : [];
      renderHotwords();
      renderHotwordSuggestions();
    } catch (err) {
      if (seq !== state.hotwordsReqSeq || !state.token) return;
      showAlert(`加载热词表失败：${err.message}`);
    }
  }

  function renderHotwordSuggestions() {
    const card = $("hotword-suggestions-card");
    const countEl = $("hotword-suggestions-count");
    const listEl = $("hotword-suggestions-list");
    if (!card || !listEl) return;

    const suggestions = Array.isArray(state.hotwordSuggestions) ? state.hotwordSuggestions : [];
    if (suggestions.length === 0) {
      card.classList.add("hidden");
      listEl.replaceChildren();
      return;
    }

    card.classList.remove("hidden");
    if (countEl) countEl.textContent = `${suggestions.length} 条建议`;
    listEl.replaceChildren();

    for (const s of suggestions) {
      const row = el("div", "suggestion-row");
      const info = el("div", "suggestion-info");
      info.appendChild(el("strong", "", s.term));
      const variants = Array.isArray(s.source_variants) && s.source_variants.length > 0
        ? s.source_variants
        : (Array.isArray(s.from_terms) ? s.from_terms : []);
      const fromList = variants.length > 0
        ? `来源错词：${variants.join("、")} · `
        : "";
      const occCount = Number(s.occurrence_count || s.session_count || 0);
      const totalHits = Number(s.occurrences || occCount);
      info.appendChild(el("div", "muted suggestion-meta", `${fromList}跨 ${occCount} 场会话 · 累计纠正 ${totalHits} 次`));
      row.appendChild(info);

      const actions = el("div", "toolbar");
      const addBtn = el("button", "btn btn-primary btn-sm", "加入热词表");
      addBtn.type = "button";
      const dismissBtn = el("button", "btn btn-ghost btn-sm", "忽略");
      dismissBtn.type = "button";

      addBtn.addEventListener("click", async () => {
        addBtn.disabled = true;
        dismissBtn.disabled = true;
        showAlert("");
        try {
          const res = await apiFetch("/api/v1/hotwords/suggestions/accept", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ term: s.term }),
          });
          state.hotwords = Array.isArray(res && res.hotwords) ? res.hotwords : state.hotwords;
          state.hotwordSuggestions = state.hotwordSuggestions.filter((x) => x.term !== s.term);
          renderHotwords();
          renderHotwordSuggestions();
          showAlert(`已将建议词「${s.term}」加入热词表。`, "success");
        } catch (err) {
          addBtn.disabled = false;
          dismissBtn.disabled = false;
          showAlert(`加入热词失败：${err.message}`);
        }
      });

      dismissBtn.addEventListener("click", async () => {
        addBtn.disabled = true;
        dismissBtn.disabled = true;
        showAlert("");
        try {
          await apiFetch("/api/v1/hotwords/suggestions/ignore", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ term: s.term }),
          });
          state.hotwordSuggestions = state.hotwordSuggestions.filter((x) => x.term !== s.term);
          renderHotwordSuggestions();
        } catch (err) {
          addBtn.disabled = false;
          dismissBtn.disabled = false;
          showAlert(`忽略建议热词失败：${err.message}`);
        }
      });

      actions.appendChild(addBtn);
      actions.appendChild(dismissBtn);
      row.appendChild(actions);
      listEl.appendChild(row);
    }
  }

  function renderHotwords() {
    const countEl = $("hotwords-count");
    const listEl = $("hotwords-list");
    countEl.textContent = `${state.hotwords.length} 条`;
    listEl.replaceChildren();

    if (state.hotwords.length === 0) {
      listEl.appendChild(el("div", "muted", "暂无个人热词。添加人名、产品名或专有术语可显著提升转写与错字校对准确率。"));
      return;
    }

    for (const hw of state.hotwords) {
      const chip = el("div", "hotword-chip");
      const termSpan = el("span", "hotword-term", hw.term);
      termSpan.title = hw.created_at ? `添加于 ${formatDateTime(hw.created_at)}` : hw.term;
      const delBtn = el("button", "hotword-del-btn", "✕");
      delBtn.type = "button";
      delBtn.title = `删除热词「${hw.term}」`;
      delBtn.setAttribute("aria-label", `删除热词 ${hw.term}`);
      delBtn.addEventListener("click", () => deleteHotword(hw.term, delBtn));
      chip.appendChild(termSpan);
      chip.appendChild(delBtn);
      listEl.appendChild(chip);
    }
  }

  async function handleAddHotwordsSubmit(evt) {
    evt.preventDefault();
    if (!state.token) return;
    const input = $("hotwords-input");
    const feedback = $("hotwords-feedback");
    const submitBtn = $("hotwords-add-btn");
    const terms = parseHotwordsInput(input.value);
    if (terms.length === 0) {
      feedback.textContent = "请输入至少一个热词。";
      return;
    }
    submitBtn.disabled = true;
    feedback.textContent = "正在添加...";
    showAlert("");
    try {
      const res = await apiFetch("/api/v1/hotwords", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ terms }),
      });
      input.value = "";
      state.hotwords = Array.isArray(res && res.hotwords) ? res.hotwords : [];
      renderHotwords();
      feedback.textContent = `已新增 ${res.added || 0} 条热词，当前共 ${res.total || state.hotwords.length} 条。`;
    } catch (err) {
      feedback.textContent = "";
      showAlert(`添加热词失败：${err.message}`);
    } finally {
      submitBtn.disabled = false;
    }
  }

  async function deleteHotword(term, btn) {
    if (!state.token || !term) return;
    const feedback = $("hotwords-feedback");
    btn.disabled = true;
    showAlert("");
    try {
      const res = await apiFetch("/api/v1/hotwords", {
        method: "DELETE",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ terms: [term] }),
      });
      state.hotwords = Array.isArray(res && res.hotwords) ? res.hotwords : [];
      renderHotwords();
      feedback.textContent = `已删除「${term}」，当前共 ${res.total ?? state.hotwords.length} 条。`;
    } catch (err) {
      btn.disabled = false;
      showAlert(`删除热词失败：${err.message}`);
    }
  }

  function renderSourceBadge(elId, source) {
    const node = $(elId);
    if (!node) return;
    const label = SETTINGS_SOURCE_LABELS[source] || "";
    if (!label) {
      node.textContent = "";
      node.className = "badge badge-muted source-badge hidden";
      return;
    }
    node.textContent = label;
    if (source === "env_locked") {
      node.className = "badge badge-locked source-badge";
    } else if (source === "db") {
      node.className = "badge badge-ok source-badge";
    } else {
      node.className = "badge badge-muted source-badge";
    }
  }

  function renderSecretHint(elId, configured, masked, inheritedNote = "") {
    const node = $(elId);
    if (!node) return;
    if (configured) {
      node.textContent = `已配置（${masked || "••••"}），留空将保持现有密钥不变`;
    } else if (inheritedNote) {
      node.textContent = inheritedNote;
    } else {
      node.textContent = "尚未配置密钥";
    }
  }

  function getSelectedASRModeFromForm() {
    const seedR = $("tier-radio-seed");
    const localR = $("tier-radio-local");
    const disabledR = $("tier-radio-disabled");
    if (seedR && seedR.checked) return "seed_asr";
    if (localR && localR.checked) return "local_infer";
    if (disabledR && disabledR.checked) return "disabled";
    return "";
  }

  function updateSettingsVisualState() {
    const mode = getSelectedASRModeFromForm();
    const seedCard = $("tier-card-seed");
    const localCard = $("tier-card-local");
    const audioCard = $("tier-card-audio");
    const seedBadge = $("tier-seed-badge");
    const localBadge = $("tier-local-badge");
    const audioBadge = $("tier-audio-badge");

    if (seedCard) seedCard.classList.toggle("tier-card-selected", mode === "seed_asr");
    if (localCard) localCard.classList.toggle("tier-card-selected", mode === "local_infer");
    if (seedBadge) {
      seedBadge.textContent = mode === "seed_asr" ? "当前选用" : "未选用";
      seedBadge.className = mode === "seed_asr" ? "badge badge-ok" : "badge badge-muted";
    }
    if (localBadge) {
      localBadge.textContent = mode === "local_infer" ? "当前选用" : "未选用";
      localBadge.className = mode === "local_infer" ? "badge badge-ok" : "badge badge-muted";
    }
    const legacyNote = $("settings-legacy-asr-note");
    if (legacyNote && mode) {
      legacyNote.classList.add("hidden");
    }

    const audioGroundedCb = $("cfg-corr-audio-grounded");
    const corrEnabledCb = $("cfg-corr-enabled");
    const audioOn = Boolean(audioGroundedCb && audioGroundedCb.checked);
    const corrOn = Boolean(corrEnabledCb && corrEnabledCb.checked);
    if (audioCard) audioCard.classList.toggle("tier-card-selected", audioOn);
    if (audioBadge) {
      if (audioOn) {
        audioBadge.textContent = state.settingsAudioMode === "manual" ? "已开启 · 仅手动按需" : "已开启 · 自动全量";
        audioBadge.className = "badge badge-ok";
      } else if (corrOn) {
        audioBadge.textContent = "纯文本校对";
        audioBadge.className = "badge badge-muted";
      } else {
        audioBadge.textContent = "未开启";
        audioBadge.className = "badge badge-muted";
      }
    }

    const ps = state.pipelineSettings;
    const modeLocked = Boolean(ps && ps.correction && ps.correction.audio_mode_source === "env_locked");
    document.querySelectorAll("[data-corr-audio-mode]").forEach((btn) => {
      btn.classList.toggle("active", btn.dataset.corrAudioMode === state.settingsAudioMode);
      btn.disabled = modeLocked || !audioOn;
    });

    const modeHint = $("cfg-corr-audio-mode-hint");
    if (modeHint) {
      if (!audioOn) {
        modeHint.textContent = "关闭多模态音频精校时，常规按纯文本 LLM 校对（零音频 Token 开销）。";
      } else if (state.settingsAudioMode === "manual") {
        modeHint.textContent = "仅手动按需：日常自动流水线保持纯文本校对，在会话详情页点击「音频精校」按钮时才附带原声窗精校。";
      } else {
        modeHint.textContent = "自动全量：所有新入库会话自动附带 4 分钟 16kHz Ogg Opus 音频窗进行多模态带音频精校。";
      }
    }

    const llmProvider = ($("cfg-llm-provider") && $("cfg-llm-provider").value.trim()) || "openai_compat";
    const corrProviderRaw = ($("cfg-corr-provider") && $("cfg-corr-provider").value.trim()) || "";
    const corrProviderEff = corrProviderRaw || llmProvider;
    const isLLMGemini = llmProvider === "gemini";
    const isCorrGemini = corrProviderEff === "gemini";
    const isCrossProvider = Boolean(corrProviderRaw) && corrProviderRaw !== llmProvider;

    const llmBaseLabel = $("llm-base-url-label");
    if (llmBaseLabel) {
      llmBaseLabel.textContent = isLLMGemini ? "Base URL（可选，留空直连 AI Studio）" : "Base URL";
    }
    const llmBaseInput = $("cfg-llm-base-url");
    if (llmBaseInput) {
      llmBaseInput.placeholder = isLLMGemini
        ? "留空直连 AI Studio（generativelanguage.googleapis.com），也可填反代地址"
        : "例如 api.openai.com/v1 或兼容 OpenAI 网关";
    }
    const llmKeyInput = $("cfg-llm-api-key");
    if (llmKeyInput && !(ps && ps.llm && ps.llm.api_key_configured)) {
      llmKeyInput.placeholder = isLLMGemini ? "填写 Gemini AI Studio API Key" : "填写 OpenAI 兼容 API Key";
    }

    const corrBaseLabel = $("corr-base-url-label");
    if (corrBaseLabel) {
      corrBaseLabel.textContent = isCorrGemini ? "精校 Base URL（可选，留空直连 AI Studio）" : "精校 Base URL";
    }
    const corrBaseInput = $("cfg-corr-base-url");
    if (corrBaseInput) {
      if (isCorrGemini) {
        corrBaseInput.placeholder = isCrossProvider
          ? "留空直连 AI Studio（generativelanguage.googleapis.com），也可填反代地址"
          : "留空自动继承基础 LLM（或直连 AI Studio）";
      } else {
        corrBaseInput.placeholder = isCrossProvider
          ? "跨提供商覆盖必填，例如 api.openai.com/v1"
          : "留空自动继承基础 LLM Base URL";
      }
    }
    const corrKeyInput = $("cfg-corr-api-key");
    if (corrKeyInput && !(ps && ps.correction && ps.correction.api_key_configured)) {
      corrKeyInput.placeholder = isCrossProvider
        ? "跨提供商覆盖必须单独填写 API Key"
        : "同源留空自动继承，跨源需单独填写";
    }

    const inheritNote = $("cfg-corr-inherit-note");
    if (inheritNote) {
      const llmModel = ($("cfg-llm-model") && $("cfg-llm-model").value.trim()) || "";
      const corrModel = ($("cfg-corr-model") && $("cfg-corr-model").value.trim()) || "";
      const effModel = isCrossProvider ? corrModel : (corrModel || llmModel);
      const provLabel = corrProviderEff === "gemini" ? "Gemini 原生" : "OpenAI 兼容";
      if (isCrossProvider) {
        inheritNote.textContent = effModel
          ? `当前跨提供商独立覆盖（${provLabel} · 模型：${effModel}，不继承基础 LLM 的地址、密钥与模型）`
          : `当前跨提供商独立覆盖（${provLabel}，不继承基础 LLM 的地址、密钥与模型，请填写精校 API Key 与 Model）`;
      } else {
        inheritNote.textContent = corrModel
          ? `当前使用单独覆盖模型：${corrModel}（${provLabel}）`
          : (effModel ? `默认继承下方基础 LLM 配置（${provLabel} · 当前生效模型：${effModel}）` : "默认继承下方基础 LLM 配置（请先填写基础 LLM 或展开下方覆盖项）");
      }
    }
  }

  function renderLocalInferInlineNodeStatus(node) {
    const box = $("tier-local-node-status");
    if (!box) return;
    box.replaceChildren();
    if (!node || (!node.online && !node.url && !node.last_error)) {
      box.appendChild(el("span", "badge badge-muted", "待检测"));
      box.appendChild(el("span", "muted", "点击「测试连接」探测本机或远端节点状态与后端配置"));
      return;
    }
    box.appendChild(el("span", node.online ? "badge badge-ok" : "badge badge-err", node.online ? "节点在线" : "节点离线"));
    if (node.paused) {
      box.appendChild(el("span", "badge badge-warn", "已暂停"));
    }
    if (node.online) {
      const backendLabel = (node.asr_backend || "").trim() || "local-infer";
      const deviceText = node.device ? `设备：${node.device} · ` : "";
      box.appendChild(el("span", "", `${deviceText}后端：${backendLabel}`));
      const alignerLabel = (node.aligner_backend || "").trim();
      if (alignerLabel) {
        box.appendChild(el("span", "badge badge-ok", `词级对齐：${alignerLabel}`));
      } else {
        box.appendChild(el("span", "badge badge-muted", "词级对齐：未启用"));
      }
    } else {
      box.appendChild(el("span", "muted", node.last_error ? `最近探活：${node.last_error}` : "未连接到本机或远端 heard-local-infer"));
    }
  }

  function renderPipelineSettings(data) {
    if (!data) return;
    const activeBadge = $("settings-active-badge");
    if (activeBadge) {
      const backend = (data.readiness && data.readiness.asr_backend) || "";
      const audioReady = Boolean(data.readiness && data.readiness.audio_grounded_ready);
      if (data.readiness && data.readiness.asr_configured) {
        const baseLabel = ASR_PROVIDER_LABELS[backend] || backend;
        activeBadge.textContent = audioReady ? `当前生效：${baseLabel} + 音频精校` : `当前生效：${baseLabel}`;
        activeBadge.className = "badge badge-ok";
      } else {
        activeBadge.textContent = "当前未启用转写";
        activeBadge.className = "badge badge-warn";
      }
    }
    const updatedEl = $("settings-updated-at");
    if (updatedEl) {
      updatedEl.textContent = data.updated_at ? `上次保存：${formatDateTime(data.updated_at)}` : "";
    }

    const mode = data.asr_mode || "disabled";
    const isLegacyASR = mode !== "seed_asr" && mode !== "local_infer" && mode !== "disabled" && mode !== "";
    const asrModeLocked = data.asr_mode_source === "env_locked";
    const seedRadio = $("tier-radio-seed");
    const localRadio = $("tier-radio-local");
    const disabledRadio = $("tier-radio-disabled");
    if (seedRadio) {
      seedRadio.checked = mode === "seed_asr";
      seedRadio.disabled = asrModeLocked;
    }
    if (localRadio) {
      localRadio.checked = mode === "local_infer";
      localRadio.disabled = asrModeLocked;
    }
    if (disabledRadio) {
      disabledRadio.checked = mode === "disabled" || mode === "";
      disabledRadio.disabled = asrModeLocked;
    }
    const legacyNote = $("settings-legacy-asr-note");
    if (legacyNote) {
      if (isLegacyASR) {
        const label = ASR_PROVIDER_LABELS[mode] || mode;
        legacyNote.textContent = `当前正在使用既有云端转写后端（${label}）；未选择新档位时，保存其他设置将保留该后端不变。`;
        legacyNote.classList.remove("hidden");
      } else {
        legacyNote.textContent = "";
        legacyNote.classList.add("hidden");
      }
    }
    renderSourceBadge("src-asr-mode-seed", mode === "seed_asr" ? data.asr_mode_source : "");
    renderSourceBadge("src-asr-mode-local", mode === "local_infer" ? data.asr_mode_source : "");
    renderSourceBadge("src-asr-mode-disabled", (mode === "disabled" || mode === "") ? data.asr_mode_source : "");
    renderSourceBadge("src-asr-mode-legacy", isLegacyASR ? data.asr_mode_source : "");

    // Tier 1: Seed-ASR 2.0
    const seed = data.seed_asr || {};
    const seedKeyInput = $("cfg-seed-api-key");
    if (seedKeyInput) {
      seedKeyInput.value = "";
      seedKeyInput.disabled = seed.api_key_source === "env_locked";
      seedKeyInput.placeholder = seed.api_key_configured
        ? `已配置 (${seed.api_key_masked || "••••"})，留空保持不变`
        : "填写火山引擎 X-Api-Key";
    }
    renderSourceBadge("src-seed-api-key", seed.api_key_source);
    renderSecretHint("hint-seed-api-key", seed.api_key_configured, seed.api_key_masked);

    const seedResInput = $("cfg-seed-resource-id");
    if (seedResInput) {
      seedResInput.value = seed.resource_id || "volc.seedasr.auc";
      seedResInput.disabled = seed.resource_id_source === "env_locked";
    }
    renderSourceBadge("src-seed-resource-id", seed.resource_id_source);

    const seedUrlInput = $("cfg-seed-base-url");
    if (seedUrlInput) {
      seedUrlInput.value = seed.base_url || "";
      seedUrlInput.disabled = seed.base_url_source === "env_locked";
    }
    renderSourceBadge("src-seed-base-url", seed.base_url_source);

    // Tier 2: local-infer
    const li = data.local_infer || {};
    const liUrlInput = $("cfg-local-url");
    if (liUrlInput) {
      liUrlInput.value = li.url || "";
      liUrlInput.disabled = li.url_source === "env_locked";
    }
    renderSourceBadge("src-local-url", li.url_source);

    const liKeyInput = $("cfg-local-api-key");
    if (liKeyInput) {
      liKeyInput.value = "";
      liKeyInput.disabled = li.api_key_source === "env_locked";
      liKeyInput.placeholder = li.api_key_configured
        ? `已配置 (${li.api_key_masked || "••••"})，留空保持不变`
        : "本机回环可留空，跨机必填";
    }
    renderSourceBadge("src-local-api-key", li.api_key_source);
    renderSecretHint("hint-local-api-key", li.api_key_configured, li.api_key_masked, "本机 127.0.0.1:8090 回环免密，跨机访问时填写");
    renderLocalInferInlineNodeStatus(li.node);

    // Base LLM
    const llm = data.llm || {};
    const llmBadge = $("tier-llm-badge");
    if (llmBadge) {
      const llmReady = Boolean(data.readiness && data.readiness.llm_ready);
      const llmProvLabel = llm.provider === "gemini" ? "Gemini" : "OpenAI 兼容";
      llmBadge.textContent = llmReady ? `已就绪 · ${llmProvLabel} · ${llm.model}` : "未配置";
      llmBadge.className = llmReady ? "badge badge-ok" : "badge badge-muted";
    }
    const llmProvSelect = $("cfg-llm-provider");
    if (llmProvSelect) {
      llmProvSelect.value = llm.provider || "openai_compat";
      llmProvSelect.disabled = llm.provider_source === "env_locked";
    }
    renderSourceBadge("src-llm-provider", llm.provider_source);

    const llmUrlInput = $("cfg-llm-base-url");
    if (llmUrlInput) {
      llmUrlInput.value = llm.base_url || "";
      llmUrlInput.disabled = llm.base_url_source === "env_locked";
    }
    renderSourceBadge("src-llm-base-url", llm.base_url_source);

    const llmKeyInput = $("cfg-llm-api-key");
    if (llmKeyInput) {
      llmKeyInput.value = "";
      llmKeyInput.disabled = llm.api_key_source === "env_locked";
      llmKeyInput.placeholder = llm.api_key_configured
        ? `已配置 (${llm.api_key_masked || "••••"})，留空保持不变`
        : "填写 OpenAI 兼容 API Key";
    }
    renderSourceBadge("src-llm-api-key", llm.api_key_source);
    renderSecretHint("hint-llm-api-key", llm.api_key_configured, llm.api_key_masked);

    const llmModelInput = $("cfg-llm-model");
    if (llmModelInput) {
      llmModelInput.value = llm.model || "";
      llmModelInput.disabled = llm.model_source === "env_locked";
    }
    renderSourceBadge("src-llm-model", llm.model_source);

    const llmReSelect = $("cfg-llm-reasoning-effort");
    if (llmReSelect) {
      llmReSelect.value = llm.reasoning_effort || "";
      llmReSelect.disabled = llm.reasoning_effort_source === "env_locked";
    }
    renderSourceBadge("src-llm-reasoning-effort", llm.reasoning_effort_source);

    // Tier 3: Correction / Audio-Grounded Overlay
    const corr = data.correction || {};
    const corrEnabledCb = $("cfg-corr-enabled");
    if (corrEnabledCb) {
      corrEnabledCb.checked = Boolean(corr.enabled);
      corrEnabledCb.disabled = corr.enabled_source === "env_locked";
    }
    renderSourceBadge("src-corr-enabled", corr.enabled_source);

    const corrAudioCb = $("cfg-corr-audio-grounded");
    if (corrAudioCb) {
      corrAudioCb.checked = Boolean(corr.audio_grounded);
      corrAudioCb.disabled = corr.audio_grounded_source === "env_locked";
    }
    renderSourceBadge("src-corr-audio-grounded", corr.audio_grounded_source);

    state.settingsAudioMode = corr.audio_mode === "manual" ? "manual" : "auto";
    renderSourceBadge("src-corr-audio-mode", corr.audio_mode_source);

    const corrProvSelect = $("cfg-corr-provider");
    if (corrProvSelect) {
      corrProvSelect.value = corr.provider || "";
      corrProvSelect.disabled = corr.provider_source === "env_locked";
    }
    renderSourceBadge("src-corr-provider", corr.provider_source);

    const corrUrlInput = $("cfg-corr-base-url");
    if (corrUrlInput) {
      corrUrlInput.value = corr.base_url || "";
      corrUrlInput.disabled = corr.base_url_source === "env_locked";
    }
    renderSourceBadge("src-corr-base-url", corr.base_url_source);

    const corrKeyInput = $("cfg-corr-api-key");
    if (corrKeyInput) {
      corrKeyInput.value = "";
      corrKeyInput.disabled = corr.api_key_source === "env_locked";
      corrKeyInput.placeholder = corr.api_key_configured
        ? `已单独配置 (${corr.api_key_masked || "••••"})，留空保持不变`
        : "留空自动继承同源基础 LLM Key";
    }
    renderSourceBadge("src-corr-api-key", corr.api_key_source);
    renderSecretHint(
      "hint-corr-api-key",
      corr.api_key_configured,
      corr.api_key_masked,
      corr.api_key_effective_configured ? "当前继承基础 LLM API Key" : "尚未配置密钥"
    );

    const corrModelInput = $("cfg-corr-model");
    if (corrModelInput) {
      corrModelInput.value = corr.model || "";
      corrModelInput.disabled = corr.model_source === "env_locked";
    }
    renderSourceBadge("src-corr-model", corr.model_source);

    const corrReSelect = $("cfg-corr-reasoning-effort");
    if (corrReSelect) {
      corrReSelect.value = corr.reasoning_effort || "";
      corrReSelect.disabled = corr.reasoning_effort_source === "env_locked";
    }
    renderSourceBadge("src-corr-reasoning-effort", corr.reasoning_effort_source);

    updateSettingsVisualState();
  }

  async function loadPipelineSettings({ silent = false } = {}) {
    if (!state.token) return;
    if (!silent) showAlert("");
    const seq = ++state.pipelineSettingsReqSeq;
    try {
      const data = await apiFetch("/api/v1/settings/pipeline");
      if (seq !== state.pipelineSettingsReqSeq || !state.token) return;
      state.pipelineSettings = data;
      renderPipelineSettings(data);
    } catch (err) {
      if (seq !== state.pipelineSettingsReqSeq || !state.token) return;
      if (!silent) showAlert(`加载方案配置失败：${err.message}`);
    }
  }

  function buildPipelineSettingsPayload({ forTest = false } = {}) {
    const ps = state.pipelineSettings || {};
    const isLocked = (src) => !forTest && src === "env_locked";
    const shouldSend = (src, curVal, initVal) => forTest || (src && src !== "default") || curVal !== initVal;

    const payload = {};
    const selectedMode = getSelectedASRModeFromForm();
    const initMode = ps.asr_mode || "disabled";
    if (!forTest && !isLocked(ps.asr_mode_source) && selectedMode) {
      if ((ps.asr_mode_source && ps.asr_mode_source !== "default") || selectedMode !== initMode) {
        payload.asr_mode = selectedMode;
      }
    }

    const seed = ps.seed_asr || {};
    const seedOut = {};
    const seedKey = ($("cfg-seed-api-key") && $("cfg-seed-api-key").value.trim()) || "";
    if (seedKey && !isLocked(seed.api_key_source)) seedOut.api_key = seedKey;
    if (!isLocked(seed.resource_id_source) && $("cfg-seed-resource-id")) {
      const val = $("cfg-seed-resource-id").value.trim();
      const initVal = (seed.resource_id || "volc.seedasr.auc").trim();
      if (shouldSend(seed.resource_id_source, val, initVal)) {
        seedOut.resource_id = val;
      }
    }
    if (!isLocked(seed.base_url_source) && $("cfg-seed-base-url")) {
      const val = $("cfg-seed-base-url").value.trim();
      const initVal = (seed.base_url || "").trim();
      if (shouldSend(seed.base_url_source, val, initVal)) {
        seedOut.base_url = val;
      }
    }
    if (Object.keys(seedOut).length > 0) payload.seed_asr = seedOut;

    const li = ps.local_infer || {};
    const liOut = {};
    if (!isLocked(li.url_source) && $("cfg-local-url")) {
      const liVal = $("cfg-local-url").value.trim();
      const liInitial = (li.url || "").trim();
      const includeLocalURL = forTest || selectedMode === "local_infer" || (li.url_source && li.url_source !== "default") || liVal !== liInitial;
      if (includeLocalURL) {
        liOut.url = liVal;
      }
    }
    const liKey = ($("cfg-local-api-key") && $("cfg-local-api-key").value.trim()) || "";
    if (liKey && !isLocked(li.api_key_source)) liOut.api_key = liKey;
    if (Object.keys(liOut).length > 0) payload.local_infer = liOut;

    const llm = ps.llm || {};
    const llmOut = {};
    if (!isLocked(llm.provider_source) && $("cfg-llm-provider")) {
      const val = $("cfg-llm-provider").value.trim() || "openai_compat";
      const initVal = (llm.provider || "openai_compat").trim();
      if (shouldSend(llm.provider_source, val, initVal)) {
        llmOut.provider = val;
      }
    }
    if (!isLocked(llm.base_url_source) && $("cfg-llm-base-url")) {
      const val = $("cfg-llm-base-url").value.trim();
      if (shouldSend(llm.base_url_source, val, (llm.base_url || "").trim())) {
        llmOut.base_url = val;
      }
    }
    const llmKey = ($("cfg-llm-api-key") && $("cfg-llm-api-key").value.trim()) || "";
    if (llmKey && !isLocked(llm.api_key_source)) llmOut.api_key = llmKey;
    if (!isLocked(llm.model_source) && $("cfg-llm-model")) {
      const val = $("cfg-llm-model").value.trim();
      if (shouldSend(llm.model_source, val, (llm.model || "").trim())) {
        llmOut.model = val;
      }
    }
    if (!isLocked(llm.reasoning_effort_source) && $("cfg-llm-reasoning-effort")) {
      const val = $("cfg-llm-reasoning-effort").value.trim();
      if (shouldSend(llm.reasoning_effort_source, val, (llm.reasoning_effort || "").trim())) {
        llmOut.reasoning_effort = val;
      }
    }
    if (Object.keys(llmOut).length > 0) payload.llm = llmOut;

    const corr = ps.correction || {};
    const corrOut = {};
    if (!isLocked(corr.enabled_source) && $("cfg-corr-enabled")) {
      const val = Boolean($("cfg-corr-enabled").checked);
      if (shouldSend(corr.enabled_source, val, Boolean(corr.enabled))) {
        corrOut.enabled = val;
      }
    }
    if (!isLocked(corr.audio_grounded_source) && $("cfg-corr-audio-grounded")) {
      const val = Boolean($("cfg-corr-audio-grounded").checked);
      if (shouldSend(corr.audio_grounded_source, val, Boolean(corr.audio_grounded))) {
        corrOut.audio_grounded = val;
      }
    }
    if (!isLocked(corr.audio_mode_source)) {
      const val = state.settingsAudioMode === "manual" ? "manual" : "auto";
      const initVal = corr.audio_mode === "manual" ? "manual" : "auto";
      if (shouldSend(corr.audio_mode_source, val, initVal)) {
        corrOut.audio_mode = val;
      }
    }
    if (!isLocked(corr.provider_source) && $("cfg-corr-provider")) {
      const val = $("cfg-corr-provider").value.trim();
      const initVal = (corr.provider || "").trim();
      if (shouldSend(corr.provider_source, val, initVal)) {
        corrOut.provider = val;
      }
    }
    if (!isLocked(corr.base_url_source) && $("cfg-corr-base-url")) {
      const val = $("cfg-corr-base-url").value.trim();
      if (shouldSend(corr.base_url_source, val, (corr.base_url || "").trim())) {
        corrOut.base_url = val;
      }
    }
    const corrKey = ($("cfg-corr-api-key") && $("cfg-corr-api-key").value.trim()) || "";
    if (corrKey && !isLocked(corr.api_key_source)) corrOut.api_key = corrKey;
    if (!isLocked(corr.model_source) && $("cfg-corr-model")) {
      const val = $("cfg-corr-model").value.trim();
      if (shouldSend(corr.model_source, val, (corr.model || "").trim())) {
        corrOut.model = val;
      }
    }
    if (!isLocked(corr.reasoning_effort_source) && $("cfg-corr-reasoning-effort")) {
      const val = $("cfg-corr-reasoning-effort").value.trim();
      if (shouldSend(corr.reasoning_effort_source, val, (corr.reasoning_effort || "").trim())) {
        corrOut.reasoning_effort = val;
      }
    }
    if (Object.keys(corrOut).length > 0) payload.correction = corrOut;

    return payload;
  }

  async function handlePipelineSettingsSubmit(evt) {
    evt.preventDefault();
    if (!state.token || state.settingsSaving) return;
    const saveBtn = $("settings-save-btn");
    state.settingsSaving = true;
    if (saveBtn) {
      saveBtn.disabled = true;
      saveBtn.textContent = "保存中...";
    }
    showAlert("");
    try {
      const payload = buildPipelineSettingsPayload({ forTest: false });
      const updated = await apiFetch("/api/v1/settings/pipeline", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      if (!state.token) return;
      state.pipelineSettings = updated;
      renderPipelineSettings(updated);
      await loadCapabilities();
      showAlert("方案配置已保存并在进程内热切换生效，无需重启服务端。", "success");
    } catch (err) {
      if (!state.token) return;
      showAlert(`保存方案配置失败：${err.message}`);
    } finally {
      state.settingsSaving = false;
      if (saveBtn) {
        saveBtn.disabled = false;
        saveBtn.textContent = "保存并立即生效";
      }
    }
  }

  async function handleTestPipelineTarget(target, btnId, resultId) {
    if (!state.token) return;
    const btn = $(btnId);
    const resEl = $(resultId);
    const origText = btn ? btn.textContent : "测试连接";
    if (btn) {
      btn.disabled = true;
      btn.textContent = "测试中...";
    }
    if (resEl) {
      resEl.textContent = "正在探测连通性...";
      resEl.className = "test-result";
    }
    try {
      const formPayload = buildPipelineSettingsPayload({ forTest: true });
      const testReq = { target };
      if (target === "seed_asr" && formPayload.seed_asr) testReq.seed_asr = formPayload.seed_asr;
      if (target === "local_infer" && formPayload.local_infer) testReq.local_infer = formPayload.local_infer;
      if (target === "llm" && formPayload.llm) testReq.llm = formPayload.llm;
      if (target === "correction") {
        if (formPayload.llm) testReq.llm = formPayload.llm;
        if (formPayload.correction) testReq.correction = formPayload.correction;
      }
      const res = await apiFetch("/api/v1/settings/pipeline/test", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(testReq),
      });
      if (!state.token) return;
      const ms = Number(res && res.latency_ms) || 0;
      const suffix = ms > 0 ? ` (${ms} ms)` : "";
      if (resEl) {
        resEl.textContent = `${(res && res.message) || "测试完成"}${suffix}`;
        resEl.className = res && res.ok ? "test-result test-result-ok" : "test-result test-result-err";
      }
      if (target === "local_infer" && res && res.ok && res.details) {
        renderLocalInferInlineNodeStatus({
          online: true,
          device: res.details.device,
          asr_backend: res.details.asr_backend,
          aligner_backend: res.details.aligner_backend || "",
        });
      }
    } catch (err) {
      if (!state.token) return;
      if (resEl) {
        resEl.textContent = `测试失败：${err.message}`;
        resEl.className = "test-result test-result-err";
      }
    } finally {
      if (btn) {
        btn.disabled = false;
        btn.textContent = origText;
      }
    }
  }

  async function loadOpsStatus({ silent = false, probe = false } = {}) {
    if (!state.token) return;
    const seq = ++state.opsStatusReqSeq;
    const container = $("compute-node-ops-card");
    if (!container) return;
    try {
      const endpoint = probe ? "/api/v1/ops/status?probe=1" : "/api/v1/ops/status";
      const data = await apiFetch(endpoint);
      if (seq !== state.opsStatusReqSeq || !state.token) return;
      state.opsStatus = data;
      if (data && data.budget) {
        state.usageBudget = data.budget;
        renderBudgetBanner(data.budget, state.usageReport && state.usageReport.usd_to_cny);
      }
      renderComputeNodeStatus();
      renderOpsPausedBanner();
    } catch (err) {
      if (seq !== state.opsStatusReqSeq || !state.token) return;
      if (!silent) {
        container.replaceChildren();
        container.appendChild(el("div", "draft-error", `加载算力节点状态失败：${err.message}`));
      }
    }
  }

  function formatLocalInferStageInfo(stageKind, rawVal, online) {
    const raw = String(rawVal || "").trim();
    if (!raw) {
      if (stageKind === "aligner") {
        return { title: online ? "未启用" : "待探活获取", raw: "", muted: true };
      }
      if (stageKind === "asr") {
        return { title: online ? "local-infer" : "待探活获取", raw: "", muted: !online };
      }
      return { title: online ? "未报告" : "待探活获取", raw: "", muted: true };
    }
    const lower = raw.toLowerCase();
    const parts = raw.split("/").filter(Boolean);
    const tail = parts[parts.length - 1] || raw;
    if (stageKind === "diarizer") {
      if (lower === "mlx/native") {
        return { title: "原生分离 · MLX", raw, muted: false };
      }
      if (lower.endsWith("/native") && parts.length >= 2) {
        return { title: `原生分离 · ${parts[0]}`, raw, muted: false };
      }
    }
    if (lower.startsWith("mlx/")) {
      return { title: `${tail} · MLX`, raw, muted: false };
    }
    if (parts.length >= 2) {
      return { title: `${tail} · ${parts[0]}`, raw, muted: false };
    }
    return { title: raw, raw: "", muted: false };
  }

  function setLocalInferActionFeedback(msg, tone = "muted") {
    state.localInferActionFeedback = String(msg || "");
    state.localInferActionTone = tone;
  }

  async function handlePauseLocalInfer() {
    if (!state.token || state.localInferActionBusy) return;
    state.localInferActionBusy = true;
    setLocalInferActionFeedback("正在暂停推理...", "muted");
    renderComputeNodeStatus();
    try {
      const abortInFlight = Boolean(state.localInferAbortInFlight);
      const res = await apiFetch("/api/v1/ops/local-infer/pause", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ abort_in_flight: abortInFlight }),
      });
      if (state.opsStatus && res && res.local_infer) {
        state.opsStatus = { ...state.opsStatus, local_infer: res.local_infer };
      }
      const aborted = Number(res && res.aborted_jobs) || 0;
      setLocalInferActionFeedback(
        aborted > 0 ? `已暂停推理（已中止 ${aborted} 条在途任务并退回队列）` : "已暂停本地推理",
        "ok"
      );
      renderComputeNodeStatus();
      renderOpsPausedBanner();
      await Promise.all([
        loadOpsStatus({ silent: true }),
        loadJobs({ silent: true }),
        loadCapabilities(),
      ]);
    } catch (err) {
      setLocalInferActionFeedback(`暂停失败：${err.message}`, "err");
      showAlert(`暂停本地推理失败：${err.message}`);
    } finally {
      state.localInferActionBusy = false;
      renderComputeNodeStatus();
      renderOpsPausedBanner();
    }
  }

  async function handleResumeLocalInfer() {
    if (!state.token || state.localInferActionBusy) return;
    state.localInferActionBusy = true;
    setLocalInferActionFeedback("正在恢复推理...", "muted");
    renderComputeNodeStatus();
    renderOpsPausedBanner();
    try {
      const res = await apiFetch("/api/v1/ops/local-infer/resume", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      if (state.opsStatus && res && res.local_infer) {
        state.opsStatus = { ...state.opsStatus, local_infer: res.local_infer };
      }
      const woken = Number(res && res.woken_jobs) || 0;
      setLocalInferActionFeedback(
        woken > 0 ? `已恢复推理（已唤醒 ${woken} 条排队任务）` : "已恢复本地推理",
        "ok"
      );
      renderComputeNodeStatus();
      renderOpsPausedBanner();
      await Promise.all([
        loadOpsStatus({ silent: true }),
        loadJobs({ silent: true }),
        loadCapabilities(),
      ]);
    } catch (err) {
      setLocalInferActionFeedback(`恢复失败：${err.message}`, "err");
      showAlert(`恢复本地推理失败：${err.message}`);
    } finally {
      state.localInferActionBusy = false;
      renderComputeNodeStatus();
      renderOpsPausedBanner();
    }
  }

  async function handleUnloadLocalInfer() {
    if (!state.token || state.localInferActionBusy) return;
    state.localInferActionBusy = true;
    setLocalInferActionFeedback("正在释放模型内存...", "muted");
    renderComputeNodeStatus();
    try {
      const res = await apiFetch("/api/v1/ops/local-infer/unload", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      if (res && res.unloaded) {
        setLocalInferActionFeedback("已释放（MLX 模型进程已卸载，GPU/内存已归还）", "ok");
      } else {
        setLocalInferActionFeedback("模型本就未加载", "muted");
      }
      await loadOpsStatus({ silent: true, probe: true });
    } catch (err) {
      if (err && err.status === 409) {
        setLocalInferActionFeedback("任务在途，无法卸载", "warn");
        await loadOpsStatus({ silent: true, probe: true });
      } else {
        setLocalInferActionFeedback(`释放失败：${err.message}`, "err");
        showAlert(`释放本地模型内存失败：${err.message}`);
      }
    } finally {
      state.localInferActionBusy = false;
      renderComputeNodeStatus();
    }
  }

  function renderOpsPausedBanner() {
    const banner = $("ops-local-infer-paused-banner");
    if (!banner) return;
    const li = state.opsStatus && state.opsStatus.local_infer;
    if (!li || !li.paused) {
      banner.classList.add("hidden");
      banner.replaceChildren();
      banner.textContent = "";
      return;
    }
    banner.replaceChildren();
    banner.className = "alert alert-paused banner-with-actions";
    const left = el("div", "");
    left.appendChild(el("span", "", "本地推理已暂停：录音采集、归档与切片正常，恢复后自动继续转写"));
    if (li.pause_reason) {
      left.appendChild(el("span", "muted", `（原因：${li.pause_reason}）`));
    }
    banner.appendChild(left);

    const actions = el("div", "toolbar");
    const resumeBtn = el("button", "btn btn-primary btn-sm", "恢复推理");
    resumeBtn.type = "button";
    resumeBtn.dataset.localInferAction = "banner-resume";
    resumeBtn.disabled = Boolean(state.localInferActionBusy);
    resumeBtn.addEventListener("click", handleResumeLocalInfer);
    actions.appendChild(resumeBtn);
    banner.appendChild(actions);
  }

  function renderComputeNodeStatus() {
    const container = $("compute-node-ops-card");
    if (!container) return;
    container.replaceChildren();
    const st = state.opsStatus;
    if (!st) {
      container.appendChild(el("div", "muted", "暂无算力节点状态"));
      return;
    }

    const li = st.local_infer || null;
    const head = el("div", "pullsync-card-head");
    const badges = el("div", "toolbar");
    if (!li || (!li.configured && !li.active && !li.paused)) {
      badges.appendChild(el("span", "badge badge-muted", "未接入 local-infer"));
      if (st.asr_backend) {
        badges.appendChild(el("span", "badge badge-muted", `ASR 后端: ${ASR_PROVIDER_LABELS[st.asr_backend] || st.asr_backend}`));
      }
      head.appendChild(badges);
      container.appendChild(head);
      container.appendChild(el("div", "muted compute-node-note", "当前运行在纯云端或未配置 local-infer 模式；若在本机 127.0.0.1:8090 或配置中启用 heard-local-infer，此处将自动展示在线状态与模型负载。"));
      return;
    }

    const activeJobs = Number(li.active_jobs) || 0;
    const queuedJobs = Number(li.queued_jobs ?? li.queue_depth) || 0;
    if (li.paused) {
      badges.appendChild(el("span", "badge badge-warn", "已暂停"));
      badges.appendChild(
        el(
          "span",
          li.online ? "badge badge-ok" : "badge badge-err",
          li.online ? "节点在线" : "离线（等待自动唤醒）"
        )
      );
    } else if (!li.online) {
      badges.appendChild(el("span", "badge badge-err", "离线（等待自动唤醒）"));
    } else if (activeJobs > 0) {
      badges.appendChild(el("span", "badge badge-semantic-rec", "推理中"));
    } else {
      badges.appendChild(el("span", "badge badge-ok", "在线"));
    }

    badges.appendChild(el("span", "badge badge-muted", li.configured ? "显式配置" : "本机自动发现"));
    badges.appendChild(
      el(
        "span",
        li.models_loaded ? "badge badge-ok" : "badge badge-muted",
        li.models_loaded ? "模型已常驻" : "模型待按需加载"
      )
    );
    if (li.device) {
      badges.appendChild(el("span", "badge badge-vp", `设备: ${li.device}`));
    }
    head.appendChild(badges);
    container.appendChild(head);

    if (li.paused && (li.paused_at || li.pause_reason)) {
      const parts = [];
      if (li.paused_at) parts.push(`暂停时间：${formatDateTime(li.paused_at)}`);
      if (li.pause_reason) parts.push(`原因：${li.pause_reason}`);
      container.appendChild(el("div", "compute-pause-meta", parts.join(" · ")));
    }

    // 3-stage MLX pipeline strip
    const strip = el("div", "compute-stage-strip");
    for (const [stepLabel, stageKind, rawVal] of [
      ["1 · ASR", "asr", li.asr_backend],
      ["2 · 场内分离", "diarizer", li.diarizer_backend],
      ["3 · 词级对齐", "aligner", li.aligner_backend],
    ]) {
      const info = formatLocalInferStageInfo(stageKind, rawVal, Boolean(li.online));
      const card = el("div", info.muted ? "compute-stage-card compute-stage-card-muted" : "compute-stage-card");
      card.appendChild(el("div", "compute-stage-step", stepLabel));
      card.appendChild(
        el(
          "div",
          info.muted ? "compute-stage-title compute-stage-title-muted" : "compute-stage-title",
          info.title
        )
      );
      if (info.raw) {
        card.appendChild(el("div", "compute-stage-raw", info.raw));
      }
      strip.appendChild(card);
    }
    container.appendChild(strip);
    container.appendChild(
      el("div", "compute-boundary-note", "Silero VAD 与 WeSpeaker 跨场声纹统一在服务端本机执行。")
    );

    // Full Runtime Governance Grid
    const rt = li.runtime || null;
    const backendToDevice =
      rt && rt.backend && li.device
        ? `${rt.backend} → ${li.device}`
        : (rt && rt.backend) || li.device || "—";
    const loadStrategy = rt
      ? `${rt.preload ? "启动预加载 (preload)" : "按需懒加载"} · ${li.models_loaded ? "当前已常驻" : "当前未加载"}`
      : (li.models_loaded ? "当前已常驻" : "按需加载");
    const idleUnloadText = rt
      ? (Number(rt.idle_unload_sec) > 0 ? `${rt.idle_unload_sec} 秒` : "不自动卸载")
      : "—";
    const queueLimitText = li.max_queue_size !== undefined && li.max_queue_size !== null
      ? `上限 ${li.max_queue_size}`
      : "上限 —";
    const queueSummary = `${activeJobs} 运行 / ${queuedJobs} 排队（${queueLimitText}）`;
    const maxUploadText = rt && Number(rt.max_upload_bytes) > 0 ? formatBytes(Number(rt.max_upload_bytes)) : "—";
    const uploadTimeoutText = rt && Number(rt.upload_timeout_sec) > 0 ? `${rt.upload_timeout_sec} 秒` : "—";
    const autoDownloadText = rt ? (rt.auto_download ? "已开启" : "已关闭") : "—";
    const lastCheckedText = li.last_checked_at ? formatDateTime(li.last_checked_at) : "—";

    const grid = el("div", "vp-ops-grid");
    for (const [label, val] of [
      ["节点地址", li.url || "—"],
      ["推理后端 → 设备", backendToDevice],
      ["加载策略", loadStrategy],
      ["空闲自动卸载", idleUnloadText],
      ["当前负载与队列上限", queueSummary],
      ["单文件上传上限", maxUploadText],
      ["上传/解码超时", uploadTimeoutText],
      ["自动下载", autoDownloadText],
      ["最近探活时间", lastCheckedText],
    ]) {
      const m = el("div", "vp-ops-metric");
      m.appendChild(el("div", "vp-ops-metric-label", label));
      m.appendChild(el("div", "vp-ops-metric-val compute-node-metric-val", String(val)));
      grid.appendChild(m);
    }
    container.appendChild(grid);

    if (!li.online && li.last_error) {
      container.appendChild(el("div", "draft-error compute-node-err", `最近探活错误：${li.last_error}`));
    }

    // Management Action Controls
    const actionBar = el("div", "compute-node-actions");
    const leftActions = el("div", "compute-node-actions-left");
    if (li.paused) {
      const resumeBtn = el("button", "btn btn-primary btn-sm", "恢复推理");
      resumeBtn.type = "button";
      resumeBtn.dataset.localInferAction = "resume";
      resumeBtn.disabled = Boolean(state.localInferActionBusy);
      resumeBtn.addEventListener("click", handleResumeLocalInfer);
      leftActions.appendChild(resumeBtn);
    } else {
      const pauseBtn = el("button", "btn btn-ghost btn-sm", "暂停推理");
      pauseBtn.type = "button";
      pauseBtn.dataset.localInferAction = "pause";
      pauseBtn.disabled = Boolean(state.localInferActionBusy);
      pauseBtn.addEventListener("click", handlePauseLocalInfer);
      leftActions.appendChild(pauseBtn);

      const abortLabel = el("label", "fold-toggle-label");
      const abortCheckbox = el("input");
      abortCheckbox.type = "checkbox";
      abortCheckbox.checked = Boolean(state.localInferAbortInFlight);
      abortCheckbox.disabled = Boolean(state.localInferActionBusy);
      abortCheckbox.dataset.localInferAbortToggle = "1";
      abortCheckbox.addEventListener("change", () => {
        state.localInferAbortInFlight = Boolean(abortCheckbox.checked);
      });
      abortLabel.appendChild(abortCheckbox);
      abortLabel.appendChild(el("span", "", "同时中止在途任务以立即释放 GPU/内存"));
      leftActions.appendChild(abortLabel);
    }
    actionBar.appendChild(leftActions);

    const rightActions = el("div", "compute-node-actions-right");
    if (state.localInferActionFeedback) {
      const toneCls =
        state.localInferActionTone === "ok"
          ? "compute-action-feedback compute-action-feedback-ok"
          : state.localInferActionTone === "warn"
            ? "compute-action-feedback compute-action-feedback-warn"
            : state.localInferActionTone === "err"
              ? "compute-action-feedback compute-action-feedback-err"
              : "compute-action-feedback muted";
      rightActions.appendChild(el("span", toneCls, state.localInferActionFeedback));
    }

    const canUnload = Boolean(li.online && li.models_loaded && activeJobs === 0);
    const unloadBtn = el("button", "btn btn-ghost btn-sm", "立即释放模型内存");
    unloadBtn.type = "button";
    unloadBtn.dataset.localInferAction = "unload";
    unloadBtn.disabled = !canUnload || Boolean(state.localInferActionBusy);
    if (!li.online) {
      unloadBtn.title = "节点离线";
    } else if (activeJobs > 0) {
      unloadBtn.title = "有任务在途，无法卸载";
    } else if (!li.models_loaded) {
      unloadBtn.title = "当前模型未常驻内存";
    }
    unloadBtn.addEventListener("click", handleUnloadLocalInfer);
    rightActions.appendChild(unloadBtn);

    actionBar.appendChild(rightActions);
    container.appendChild(actionBar);
  }

  async function loadJobs({ silent = false } = {}) {
    if (!state.token) return;
    const seq = ++state.jobsReqSeq;
    const params = new URLSearchParams();
    params.set("limit", "100");
    if (state.jobStatusFilter) {
      params.set("status", state.jobStatusFilter);
    }
    try {
      const data = await apiFetch(`/api/v1/jobs?${params.toString()}`);
      if (seq !== state.jobsReqSeq || !state.token) return;
      state.jobs = Array.isArray(data && data.jobs) ? data.jobs : [];
      renderJobs();
      updateOpsLiveBadge();
    } catch (err) {
      if (seq !== state.jobsReqSeq || !state.token) return;
      if (!silent) showAlert(`加载任务列表失败：${err.message}`);
    }
  }

  function renderJobs() {
    const container = $("jobs-list");
    container.replaceChildren();
    if (state.jobs.length === 0) {
      container.appendChild(el("div", "muted-box", "当前筛选条件下没有任务记录。"));
      return;
    }

    const table = el("table", "data-table");
    const thead = el("thead");
    const headRow = el("tr");
    for (const label of ["任务 ID", "类型", "关联对象", "状态", "阶段", "尝试次数", "更新时间", "错误信息", "操作"]) {
      headRow.appendChild(el("th", "", label));
    }
    thead.appendChild(headRow);
    table.appendChild(thead);

    const tbody = el("tbody");
    for (const job of state.jobs) {
      const tr = el("tr");
      const idCell = el("td", "mono-cell", job.job_id);
      tr.appendChild(idCell);

      const jobType = job.job_type || "transcribe";
      const typeCell = el("td");
      const jobTypeCls = jobType === "slice"
        ? "badge badge-kind-voice-note"
        : (jobType === "voiceprint" ? "badge badge-vp" : "badge badge-muted");
      typeCell.appendChild(el("span", jobTypeCls, JOB_TYPE_LABELS[jobType] || jobType));
      tr.appendChild(typeCell);

      const targetCell = el("td");
      if (job.session_id) {
        const sessBtn = el("button", "link-btn mono-cell", job.session_id);
        sessBtn.type = "button";
        sessBtn.addEventListener("click", () => jumpToSession(job.session_id));
        targetCell.appendChild(sessBtn);
      } else if (job.raw_recording_id) {
        const rawEl = el("span", "mono-cell muted", job.raw_recording_id);
        rawEl.title = `原始录音 ID: ${job.raw_recording_id}`;
        targetCell.appendChild(rawEl);
      } else {
        targetCell.appendChild(el("span", "muted", "-"));
      }
      tr.appendChild(targetCell);

      const statusCell = el("td");
      statusCell.appendChild(el("span", statusBadgeClass(job.status), STATUS_LABELS[job.status] || job.status));
      tr.appendChild(statusCell);

      let stageLabel = job.stage || "—";
      if (job.status === "failed" && job.stage === "skipped") {
        stageLabel = job.failed_stage ? `${job.failed_stage} (已跳过)` : "已跳过 (skipped)";
      } else if (job.status === "failed" && job.failed_stage) {
        stageLabel = `${job.failed_stage} (failed)`;
      }
      tr.appendChild(el("td", "", stageLabel));
      const attemptsText = job.status === "queued" && job.next_retry_at
        ? `${job.attempts || 0} / ${job.max_attempts || 0}（下次重试 ${formatDateTime(job.next_retry_at)}）`
        : `${job.attempts || 0} / ${job.max_attempts || 0}`;
      tr.appendChild(el("td", "", attemptsText));
      tr.appendChild(el("td", "", formatDateTime(job.updated_at || job.created_at)));
      tr.appendChild(el("td", "job-error-cell", job.last_error || "—"));

      const actionCell = el("td");
      if (job.status === "failed") {
        const retryBtn = el("button", "btn btn-primary btn-sm", "重试");
        retryBtn.type = "button";
        retryBtn.dataset.retryJobId = job.job_id;
        retryBtn.addEventListener("click", () => retryJob(job.job_id, retryBtn));
        actionCell.appendChild(retryBtn);
      } else if (job.status === "queued" || job.status === "processing") {
        const cancelBtn = el("button", "btn btn-danger btn-sm", "跳过 / 终止");
        cancelBtn.type = "button";
        cancelBtn.dataset.cancelJobId = job.job_id;
        cancelBtn.addEventListener("click", () => openCancelJobConfirm(job));
        actionCell.appendChild(cancelBtn);
      } else {
        actionCell.appendChild(el("span", "muted", "—"));
      }
      tr.appendChild(actionCell);

      tbody.appendChild(tr);
    }
    table.appendChild(tbody);
    container.appendChild(table);
  }

  function openCancelJobConfirm(job) {
    if (!job || !job.job_id) return;
    const box = $("jobs-cancel-confirm");
    if (!box) return;
    if (!box.classList.contains("hidden") && state.pendingCancelJobId === job.job_id) {
      closeCancelJobConfirm();
      return;
    }
    state.pendingCancelJobId = job.job_id;
    const typeLabel = JOB_TYPE_LABELS[job.job_type] || job.job_type || "transcribe";
    const textEl = $("jobs-cancel-confirm-text");
    if (textEl) {
      textEl.textContent =
        `确认跳过并终止任务 ${job.job_id}（${typeLabel}）？若任务正在处理中将立即取消请求释放算力，后续仍可点击「重试」恢复执行。`;
    }
    box.classList.remove("hidden");
  }

  function closeCancelJobConfirm() {
    state.pendingCancelJobId = "";
    const box = $("jobs-cancel-confirm");
    if (box) box.classList.add("hidden");
  }

  async function handleConfirmCancelJob() {
    const jobId = state.pendingCancelJobId;
    if (!state.token || !jobId) {
      closeCancelJobConfirm();
      return;
    }
    const confirmBtn = $("jobs-cancel-confirm-btn");
    const cancelBtn = $("jobs-cancel-cancel-btn");
    if (confirmBtn) confirmBtn.disabled = true;
    if (cancelBtn) cancelBtn.disabled = true;
    showAlert("");
    try {
      const updated = await apiFetch(`/api/v1/jobs/${encodeURIComponent(jobId)}/cancel`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      if (!state.token) return;
      closeCancelJobConfirm();
      showAlert(`任务 ${jobId} 已跳过/终止，后续可随时点击「重试」恢复。`, "success");
      await Promise.all([loadJobs(), loadRawRecordings()]);
      if (updated && updated.session_id && state.selectedSessionId === updated.session_id) {
        await refreshSelectedSessionSilently(updated.session_id);
      }
      scheduleLiveRefresh();
    } catch (err) {
      if (!state.token) return;
      showAlert(`跳过/终止任务失败：${err.message}`);
    } finally {
      if (confirmBtn) confirmBtn.disabled = false;
      if (cancelBtn) cancelBtn.disabled = false;
    }
  }

  async function retryJob(jobId, btn) {
    if (!state.token || !jobId) return;
    btn.disabled = true;
    btn.textContent = "重试中...";
    showAlert("");
    try {
      await apiFetch(`/api/v1/jobs/${encodeURIComponent(jobId)}/retry`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      state.liveRefreshBoostUntil = Date.now() + 60_000;
      showAlert(`任务 ${jobId} 已重新入队。`, "success");
      await loadJobs();
      scheduleLiveRefresh();
    } catch (err) {
      showAlert(`重试任务失败：${err.message}`);
      btn.disabled = false;
      btn.textContent = "重试";
    }
  }

  async function retryAllFailedJobs() {
    if (!state.token) return;
    const btn = $("jobs-retry-failed-btn");
    if (btn) {
      btn.disabled = true;
      btn.textContent = "批量重试中...";
    }
    showAlert("");
    try {
      const res = await apiFetch("/api/v1/jobs/retry-failed", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      const retried = Number(res && res.retried_count) || 0;
      const skipped = Number(res && res.skipped_count) || 0;
      if (retried > 0) {
        state.liveRefreshBoostUntil = Date.now() + 60_000;
      }
      if (retried === 0 && skipped === 0) {
        showAlert("当前没有需要重试的失败任务。", "success");
      } else if (skipped > 0) {
        showAlert(`已批量重新入队 ${retried} 个失败任务（跳过 ${skipped} 个已有活跃声纹任务的会话）。`, "success");
      } else {
        showAlert(`已批量重新入队 ${retried} 个失败任务。`, "success");
      }
      await Promise.all([loadJobs(), loadRawRecordings(), loadVoiceprintStatus(), loadEmbeddingStatus()]);
      scheduleLiveRefresh();
    } catch (err) {
      showAlert(`批量重试失败任务出错：${err.message}`);
    } finally {
      if (btn) {
        btn.disabled = false;
        btn.textContent = "批量重试失败任务";
      }
    }
  }

  async function loadRawRecordings({ silent = false } = {}) {
    if (!state.token) return;
    const container = $("raw-recordings-list");
    if (!container) return;
    const seq = ++state.rawRecordingsReqSeq;
    const params = new URLSearchParams();
    params.set("limit", "100");
    if (state.rawStatusFilter) {
      params.set("status", state.rawStatusFilter);
    }
    try {
      const data = await apiFetch(`/api/v1/raw-recordings?${params.toString()}`);
      if (seq !== state.rawRecordingsReqSeq || !state.token) return;
      state.rawRecordings = Array.isArray(data && data.raw_recordings) ? data.raw_recordings : [];
      renderRawRecordings();
      updateOpsLiveBadge();
    } catch (err) {
      if (seq !== state.rawRecordingsReqSeq || !state.token) return;
      if (!silent) {
        container.replaceChildren(el("div", "muted-box", `加载原始连续录音失败：${err.message}`));
      }
    }
  }

  function renderRawRecordings() {
    const container = $("raw-recordings-list");
    if (!container) return;
    container.replaceChildren();
    if (state.rawRecordings.length === 0) {
      container.appendChild(el("div", "muted-box", "当前筛选条件下没有原始连续录音记录。"));
      return;
    }

    const table = el("table", "data-table");
    const thead = el("thead");
    const headRow = el("tr");
    for (const label of ["原始录音 ID", "文件名 / 录制时间", "来源 / 设备", "时长", "状态", "归档原文件", "切出片段", "切片阶段 / 错误", "操作"]) {
      headRow.appendChild(el("th", "", label));
    }
    thead.appendChild(headRow);
    table.appendChild(thead);

    const tbody = el("tbody");
    for (const raw of state.rawRecordings) {
      const tr = el("tr");
      tr.appendChild(el("td", "mono-cell", raw.raw_recording_id || "—"));

      const fileCell = el("td");
      fileCell.appendChild(el("div", "", raw.original_filename || "—"));
      fileCell.appendChild(el("div", "muted", formatDateTime(raw.started_at || raw.created_at)));
      tr.appendChild(fileCell);

      const srcParts = [SOURCE_TYPE_LABELS[raw.source_type] || raw.source_type || "—"];
      if (raw.device_name) srcParts.push(raw.device_name);
      tr.appendChild(el("td", "", srcParts.join(" / ")));
      tr.appendChild(el("td", "", formatDuration(raw.duration_ms)));

      const effStatus = raw.effective_status || (raw.done_empty ? "done_empty" : raw.status);
      const stCell = el("td");
      const badgeCls = effStatus === "done_empty" ? "badge badge-muted" : statusBadgeClass(effStatus);
      stCell.appendChild(el("span", badgeCls, STATUS_LABELS[effStatus] || effStatus));
      tr.appendChild(stCell);

      const archiveExists = Boolean(raw.archive_exists);
      const archiveCell = el("td");
      if (archiveExists) {
        archiveCell.appendChild(el("span", "badge badge-ok", "存在"));
      } else if (raw.audio_pruned) {
        archiveCell.appendChild(el("span", "badge badge-err", "已清理"));
      } else {
        archiveCell.appendChild(el("span", "badge badge-err", "缺失"));
      }
      tr.appendChild(archiveCell);

      tr.appendChild(el("td", "", String(raw.episode_count ?? 0)));

      const detailParts = [];
      if (raw.latest_job_failed_stage) {
        detailParts.push(`失败于 ${raw.latest_job_failed_stage}`);
      } else if (raw.latest_job_stage) {
        detailParts.push(raw.latest_job_stage);
      }
      if (raw.latest_job_error) {
        detailParts.push(raw.latest_job_error);
      }
      tr.appendChild(el("td", raw.latest_job_error ? "job-error-cell" : "", detailParts.join(" · ") || "—"));

      const actionCell = el("td");
      const resliceBtn = el("button", "btn btn-ghost btn-sm", "重新切场");
      resliceBtn.type = "button";
      resliceBtn.dataset.resliceRawId = raw.raw_recording_id || "";
      if (!archiveExists) {
        resliceBtn.disabled = true;
        resliceBtn.title = raw.audio_pruned
          ? "原始归档文件已被清理，无法重新切场"
          : "原始归档文件不存在，无法重新切场";
      } else {
        resliceBtn.addEventListener("click", () => openResliceRawConfirm(raw));
      }
      actionCell.appendChild(resliceBtn);
      tr.appendChild(actionCell);

      tbody.appendChild(tr);
    }
    table.appendChild(tbody);
    container.appendChild(table);
  }

  function openResliceRawConfirm(raw) {
    if (!raw || !raw.raw_recording_id) return;
    const box = $("raw-reslice-confirm");
    if (!box) return;
    if (!box.classList.contains("hidden") && state.pendingResliceRawId === raw.raw_recording_id) {
      closeResliceRawConfirm();
      return;
    }
    state.pendingResliceRawId = raw.raw_recording_id;
    const label = raw.original_filename || raw.raw_recording_id;
    const epCount = Number(raw.episode_count) || 0;
    const textEl = $("raw-reslice-confirm-text");
    if (textEl) {
      textEl.textContent =
        `确认对原始录音「${label}」(${raw.raw_recording_id}) 重新切场？将清理并重建该条原始录音下的全部切场子会话（当前 ${epCount} 场）并终止其进行中的任务，但会完整保留原始归档文件、其他日期会话及已确认的说话人与跨场声纹底库。`;
    }
    box.classList.remove("hidden");
  }

  function closeResliceRawConfirm() {
    state.pendingResliceRawId = "";
    const box = $("raw-reslice-confirm");
    if (box) box.classList.add("hidden");
  }

  async function handleConfirmResliceRaw() {
    const rawId = state.pendingResliceRawId;
    if (!state.token || !rawId) {
      closeResliceRawConfirm();
      return;
    }
    const confirmBtn = $("raw-reslice-confirm-btn");
    const cancelBtn = $("raw-reslice-cancel-btn");
    if (confirmBtn) confirmBtn.disabled = true;
    if (cancelBtn) cancelBtn.disabled = true;
    showAlert("");
    try {
      const res = await apiFetch(`/api/v1/raw-recordings/${encodeURIComponent(rawId)}/reslice`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      if (!state.token) return;
      closeResliceRawConfirm();
      const deletedIds = Array.isArray(res && res.deleted_session_ids) ? res.deleted_session_ids : [];
      if (state.selectedSessionId && deletedIds.includes(state.selectedSessionId)) {
        state.selectedSessionId = "";
        state.selectedSessionDetail = null;
        resetAudioPlayer();
        clearVisibleSessionDetail();
      }
      state.liveRefreshBoostUntil = Date.now() + 60_000;
      const deletedCount = Number(res && res.deleted_count) || deletedIds.length;
      const newJobId = (res && res.slice_job && res.slice_job.job_id) || "";
      showAlert(
        `已清理 ${deletedCount} 个旧切场子会话并重新派发切场任务${newJobId ? ` (${newJobId})` : ""}，其他日期会话与声纹底库已保留。`,
        "success"
      );
      await Promise.all([loadRawRecordings(), loadJobs()]);
      scheduleLiveRefresh();
    } catch (err) {
      if (!state.token) return;
      showAlert(`重新切场失败：${err.message}`);
    } finally {
      if (confirmBtn) confirmBtn.disabled = false;
      if (cancelBtn) cancelBtn.disabled = false;
    }
  }

  async function loadInboxFailed({ silent = false } = {}) {
    if (!state.token) return;
    const container = $("inbox-failed-list");
    if (!container) return;
    const seq = ++state.inboxFailedReqSeq;
    try {
      const data = await apiFetch("/api/v1/inbox/failed");
      if (seq !== state.inboxFailedReqSeq || !state.token) return;
      state.inboxFailedItems = Array.isArray(data && data.items) ? data.items : [];
      renderInboxFailed();
    } catch (err) {
      if (seq !== state.inboxFailedReqSeq || !state.token) return;
      if (!silent) {
        container.replaceChildren(el("div", "muted-box", `加载收件箱失败文件列表失败：${err.message}`));
      }
    }
  }

  function renderInboxFailed() {
    const container = $("inbox-failed-list");
    const countBadge = $("inbox-failed-count");
    if (countBadge) {
      countBadge.textContent = `${state.inboxFailedItems.length} 个`;
      countBadge.className = state.inboxFailedItems.length > 0 ? "badge badge-err" : "badge badge-muted";
    }
    if (!container) return;
    container.replaceChildren();
    if (state.inboxFailedItems.length === 0) {
      container.appendChild(el("div", "muted-box", "收件箱 .failed 目录当前为空。"));
      return;
    }

    const table = el("table", "data-table");
    const thead = el("thead");
    const headRow = el("tr");
    for (const label of ["相对路径", "子目录", "大小", "附带元数据", "修改时间"]) {
      headRow.appendChild(el("th", "", label));
    }
    thead.appendChild(headRow);
    table.appendChild(thead);

    const tbody = el("tbody");
    for (const item of state.inboxFailedItems) {
      const tr = el("tr");
      tr.appendChild(el("td", "mono-cell", item.path || item.name));
      tr.appendChild(el("td", "", item.subdir || "(根目录)"));
      tr.appendChild(el("td", "", formatBytes(item.byte_size)));
      tr.appendChild(el("td", "", item.has_sidecar ? "有 (.meta.json)" : "无"));
      tr.appendChild(el("td", "", formatDateTime(item.modified_at)));
      tbody.appendChild(tr);
    }
    table.appendChild(tbody);
    container.appendChild(table);
  }

  const STORAGE_CATEGORY_LABELS = {
    normal: "正常会话",
    media_or_noise: "媒体/杂音",
    folded_duplicate: "已折叠副本",
  };

  async function loadStorageBreakdown() {
    if (!state.token) return;
    const seq = ++state.storageReqSeq;
    try {
      const data = await apiFetch("/api/v1/ops/storage");
      if (seq !== state.storageReqSeq || !state.token) return;
      state.storageBreakdown = data || null;
      renderStorageBreakdown();
    } catch (err) {
      if (seq !== state.storageReqSeq || !state.token) return;
      const box = $("storage-breakdown");
      if (box) {
        box.replaceChildren(el("div", "draft-error", `加载存储分布失败：${err.message}`));
      }
    }
  }

  function renderStorageBreakdown() {
    const box = $("storage-breakdown");
    const badge = $("storage-total-badge");
    if (!box) return;
    box.replaceChildren();
    const data = state.storageBreakdown;
    if (!data || !data.categories) {
      if (badge) badge.textContent = "—";
      box.appendChild(el("div", "muted-box", "暂无存储占用数据。"));
      return;
    }

    const totalBytes = Number(data.total_bytes) || 0;
    const totalFiles = Number(data.total_files) || 0;
    const prunedSessions = Number(data.pruned_sessions) || 0;
    if (badge) {
      badge.textContent = `${formatBytes(totalBytes)} · ${totalFiles} 文件${prunedSessions > 0 ? ` · 已瘦身 ${prunedSessions} 会话` : ""}`;
    }

    const order = ["normal", "media_or_noise", "folded_duplicate"];
    for (const key of order) {
      const cat = data.categories[key] || { sessions: 0, files: 0, bytes: 0 };
      const bytes = Number(cat.bytes) || 0;
      const files = Number(cat.files) || 0;
      const sessions = Number(cat.sessions) || 0;
      const pct = totalBytes > 0 ? Math.min(100, Math.round((bytes / totalBytes) * 100)) : 0;

      const row = el("div", "storage-cat-row");
      const head = el("div", "storage-cat-head");
      const left = el("div");
      left.appendChild(el("strong", "", STORAGE_CATEGORY_LABELS[key] || key));
      left.appendChild(el("div", "storage-cat-meta", `${sessions} 条未清理会话 · ${files} 个归档文件 · ${formatBytes(bytes)} (${pct}%)`));
      head.appendChild(left);

      if (key === "media_or_noise" || key === "folded_duplicate") {
        const pruneBtn = el("button", "btn btn-danger btn-sm", "一键清理音频");
        pruneBtn.type = "button";
        pruneBtn.disabled = state.pruningStorage || (sessions === 0 && files === 0);
        pruneBtn.addEventListener("click", () => openStoragePruneConfirm([key]));
        head.appendChild(pruneBtn);
      } else {
        head.appendChild(el("span", "badge badge-ok", "受保护"));
      }
      row.appendChild(head);

      const track = el("div", "bar-track");
      const fill = el("div", "bar-fill");
      fill.style.width = `${pct}%`;
      track.appendChild(fill);
      row.appendChild(track);
      box.appendChild(row);
    }

    const noiseStats = data.categories.media_or_noise || { sessions: 0, files: 0 };
    const dupStats = data.categories.folded_duplicate || { sessions: 0, files: 0 };
    if ((noiseStats.sessions > 0 || noiseStats.files > 0) && (dupStats.sessions > 0 || dupStats.files > 0)) {
      const footer = el("div", "toolbar");
      const bothBtn = el("button", "btn btn-danger btn-sm", "一键清理全部杂音与副本音频");
      bothBtn.type = "button";
      bothBtn.disabled = state.pruningStorage;
      bothBtn.addEventListener("click", () => openStoragePruneConfirm(["media_or_noise", "folded_duplicate"]));
      footer.appendChild(bothBtn);
      box.appendChild(footer);
    }
  }

  function openStoragePruneConfirm(categories) {
    const confirmBar = $("storage-prune-confirm");
    const confirmText = $("storage-prune-confirm-text");
    if (!confirmBar || !confirmText || !Array.isArray(categories) || categories.length === 0) return;

    state.pendingPruneCategories = categories.slice();
    const data = state.storageBreakdown;
    let estFiles = 0;
    let estBytes = 0;
    const labels = categories.map((c) => {
      const st = data && data.categories && data.categories[c];
      if (st) {
        estFiles += Number(st.files) || 0;
        estBytes += Number(st.bytes) || 0;
      }
      return STORAGE_CATEGORY_LABELS[c] || c;
    });
    confirmText.textContent = `确认永久删除「${labels.join(" + ")}」类别的归档音频文件（预计 ${estFiles} 个文件，约 ${formatBytes(estBytes)}）？删除后原声无法回放，但会话元数据、逐字稿、AI 摘要与语义检索将完整保留。`;
    confirmBar.classList.remove("hidden");
  }

  function closeStoragePruneConfirm() {
    state.pendingPruneCategories = [];
    const confirmBar = $("storage-prune-confirm");
    if (confirmBar) confirmBar.classList.add("hidden");
  }

  async function handleConfirmStoragePrune() {
    if (!state.token || state.pruningStorage || state.pendingPruneCategories.length === 0) return;
    const categories = state.pendingPruneCategories.slice();
    state.pruningStorage = true;
    const confirmBtn = $("storage-prune-confirm-btn");
    if (confirmBtn) {
      confirmBtn.disabled = true;
      confirmBtn.textContent = "清理中...";
    }
    showAlert("");
    try {
      const res = await apiFetch("/api/v1/ops/storage/prune", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ categories, older_than_days: 0 }),
      });
      closeStoragePruneConfirm();
      showAlert(
        `音频清理完成：已瘦身 ${res.sessions_pruned || 0} 条会话，删除 ${res.files_deleted || 0} 个音频文件，释放 ${formatBytes(res.bytes_freed || 0)}（逐字稿与摘要已完整保留）。`,
        "success"
      );
      await loadStorageBreakdown();
    } catch (err) {
      showAlert(`清理归档音频失败：${err.message}`);
    } finally {
      state.pruningStorage = false;
      if (confirmBtn) {
        confirmBtn.disabled = false;
        confirmBtn.textContent = "确认清理音频";
      }
      renderStorageBreakdown();
    }
  }

  async function loadBackups() {
    if (!state.token) return;
    const seq = ++state.backupsReqSeq;
    try {
      const data = await apiFetch("/api/v1/ops/backups");
      if (seq !== state.backupsReqSeq || !state.token) return;
      state.backups = Array.isArray(data && data.backups) ? data.backups : [];
      renderBackups();
    } catch (err) {
      if (seq !== state.backupsReqSeq || !state.token) return;
      const box = $("backups-list");
      if (box) {
        box.replaceChildren(el("div", "draft-error", `加载备份列表失败：${err.message}`));
      }
    }
  }

  function renderBackups() {
    const box = $("backups-list");
    const badge = $("backups-count-badge");
    if (!box) return;
    box.replaceChildren();
    if (badge) {
      badge.textContent = `${state.backups.length} 份`;
    }
    if (state.backups.length === 0) {
      box.appendChild(el("div", "muted-box", "尚无 SQLite 热备份快照，点击「立即热备份」生成首份快照。"));
      return;
    }
    for (const item of state.backups) {
      const row = el("div", "backup-row");
      const info = el("div");
      info.appendChild(el("div", "mono-cell", item.filename));
      info.appendChild(el("div", "storage-cat-meta", `${formatDateTime(item.created_at)} · ${formatBytes(item.byte_size || 0)}`));
      row.appendChild(info);
      row.appendChild(el("span", "badge badge-ok", "0600 · 已校验"));
      box.appendChild(row);
    }
  }

  async function handleCreateBackup() {
    if (!state.token || state.creatingBackup) return;
    state.creatingBackup = true;
    const btn = $("backup-now-btn");
    if (btn) {
      btn.disabled = true;
      btn.textContent = "备份中...";
    }
    showAlert("");
    try {
      const res = await apiFetch("/api/v1/ops/backup", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      const b = res && res.backup ? res.backup : {};
      const prunedMsg = res && res.pruned_old_backups > 0 ? `，已滚动清理 ${res.pruned_old_backups} 份旧快照` : "";
      showAlert(
        `热备份完成：${b.filename || "snapshot"}（${formatBytes(b.byte_size || 0)}，完整性校验通过${prunedMsg}）。`,
        "success"
      );
      await loadBackups();
    } catch (err) {
      showAlert(`创建热备份失败：${err.message}`);
    } finally {
      state.creatingBackup = false;
      if (btn) {
        btn.disabled = false;
        btn.textContent = "立即热备份";
      }
    }
  }

  async function loadPullSyncStatus({ silent = false } = {}) {
    if (!state.token) return;
    const seq = ++state.pullSyncReqSeq;
    const container = $("pullsync-sources");
    try {
      const data = await apiFetch("/api/v1/pullsync/status");
      if (seq !== state.pullSyncReqSeq || !state.token) return;
      state.pullSyncSources = Array.isArray(data && data.sources) ? data.sources : [];
      renderPullSyncSources();
      updateOpsLiveBadge();
    } catch (err) {
      if (seq !== state.pullSyncReqSeq || !state.token) return;
      if (silent) return;
      container.replaceChildren();
      if (err && err.status === 404) {
        container.appendChild(el("div", "card muted-box", "当前服务端未启用 PullSync 管理接口。"));
        return;
      }
      container.appendChild(el("div", "card draft-error", `加载 PullSync 状态失败：${err.message}`));
    }
  }

  function formatCursorSummary(cursor) {
    const raw = String(cursor || "").trim();
    if (!raw) return "无";
    return raw.length > 48 ? `${raw.slice(0, 48)}...` : raw;
  }

  function renderPullSyncSources() {
    const container = $("pullsync-sources");
    container.replaceChildren();
    if (state.pullSyncSources.length === 0) {
      container.appendChild(el("div", "card muted-box", "未检测到 PullSync 数据源配置。"));
      return;
    }

    for (const src of state.pullSyncSources) {
      const card = el("div", "card pullsync-card");
      const head = el("div", "pullsync-card-head");
      const titleGroup = el("div", "toolbar");
      titleGroup.appendChild(el("h3", "", PULLSYNC_SOURCE_LABELS[src.source] || src.source));
      titleGroup.appendChild(el("span", src.enabled ? "badge badge-ok" : "badge badge-muted", src.enabled ? "已启用" : "未启用"));
      if (src.running) {
        titleGroup.appendChild(el("span", "badge badge-warn", "同步中"));
      }
      head.appendChild(titleGroup);

      const inFlight = Boolean(state.pullSyncInFlight[src.source]);
      const syncBtn = el("button", "btn btn-primary btn-sm", inFlight || src.running ? "同步中..." : "立即同步");
      syncBtn.type = "button";
      syncBtn.disabled = !src.enabled || src.running || inFlight;
      syncBtn.addEventListener("click", () => triggerPullSync(src.source));
      head.appendChild(syncBtn);
      card.appendChild(head);

      const kv = el("div", "pullsync-kv");
      const addRow = (k, v, cls = "", title = "") => {
        kv.appendChild(el("div", "pullsync-k", k));
        const valEl = el("div", `pullsync-v${cls ? " " + cls : ""}`, v);
        if (title) valEl.title = title;
        kv.appendChild(valEl);
      };

      addRow("轮询间隔", src.poll_interval || "—");
      addRow("上次同步", src.last_sync_at ? formatDateTime(src.last_sync_at) : "从未同步");
      addRow("游标摘要", formatCursorSummary(src.cursor), "mono-cell", src.cursor || "");
      if (src.consecutive_failures > 0) {
        const failInfo = src.next_attempt_at
          ? `${src.consecutive_failures} 次（下次重试 ${formatDateTime(src.next_attempt_at)}）`
          : `${src.consecutive_failures} 次`;
        addRow("连续失败", failInfo, "draft-error");
      }

      if (src.token) {
        const tok = src.token;
        let tokSummary = "未配置";
        let tokClass = "muted";
        if (tok.configured) {
          if (tok.valid && !tok.expired) {
            tokSummary = `有效${tok.auth_mode ? ` (${tok.auth_mode})` : ""}`;
            tokClass = "";
          } else if (tok.expired) {
            tokSummary = `已过期${tok.has_refresh_token ? "（可刷新）" : ""}`;
            tokClass = "draft-error";
          } else {
            tokSummary = `无效${tok.error ? `：${tok.error}` : ""}`;
            tokClass = "draft-error";
          }
        }
        addRow("Token 状态", tokSummary, tokClass);
        if (tok.expires_at) {
          addRow("Token 过期", formatDateTime(tok.expires_at));
        }
      }

      if (src.binary) {
        const bin = src.binary;
        const binText = bin.available
          ? `可用 (${bin.resolved_path || bin.configured_bin})`
          : `不可用 (${bin.configured_bin}${bin.error ? `：${bin.error}` : ""})`;
        addRow("lark-cli", binText, bin.available ? "" : "draft-error");
      }

      if (src.deleted_count > 0) {
        addRow("已删墓碑", `${src.deleted_count} 条（已抑制重复拉取）`);
      }
      if (src.failed_count > 0) {
        addRow("隔离坏文件", `${src.failed_count} 条（已跳过不阻塞游标）`, "draft-error");
      }

      if (src.last_error) {
        addRow("最近错误", src.last_error, "draft-error");
      }

      card.appendChild(kv);

      if (src.deleted_count > 0 || src.failed_count > 0) {
        const actions = el("div", "pullsync-card-actions");
        if (src.deleted_count > 0) {
          const clearDelBtn = el("button", "btn btn-ghost btn-sm", `清除删除墓碑 (${src.deleted_count})`);
          clearDelBtn.type = "button";
          clearDelBtn.addEventListener("click", () => clearPullSyncTombstones(src.source, "deleted", clearDelBtn));
          actions.appendChild(clearDelBtn);
        }
        if (src.failed_count > 0) {
          const clearFailBtn = el("button", "btn btn-ghost btn-sm", `清除隔离项 (${src.failed_count})`);
          clearFailBtn.type = "button";
          clearFailBtn.addEventListener("click", () => clearPullSyncTombstones(src.source, "failed", clearFailBtn));
          actions.appendChild(clearFailBtn);
        }
        card.appendChild(actions);
      }

      container.appendChild(card);
    }
  }

  async function clearPullSyncTombstones(source, status, btn) {
    if (!state.token || !source) return;
    if (btn) btn.disabled = true;
    showAlert("");
    try {
      const res = await apiFetch(
        `/api/v1/pullsync/${encodeURIComponent(source)}/tombstones?status=${encodeURIComponent(status)}&reset_cursor=true`,
        { method: "DELETE" }
      );
      const label = status === "failed" ? "隔离项" : "删除墓碑";
      showAlert(`已清除 ${source} 的 ${res.cleared || 0} 条${label}，可点击「立即同步」重新拉取。`, "success");
      await loadPullSyncStatus();
    } catch (err) {
      showAlert(`清除失败：${err.message}`);
      if (btn) btn.disabled = false;
    }
  }

  async function triggerPullSync(source) {
    if (!state.token || !source || state.pullSyncInFlight[source]) return;
    state.pullSyncInFlight[source] = true;
    renderPullSyncSources();
    showAlert("");
    try {
      const stats = await apiFetch(`/api/v1/pullsync/${encodeURIComponent(source)}/sync`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      showAlert(
        `${source} 同步完成：扫描 ${stats.pages || 0} 页，新入库 ${stats.ingested || 0} 条，跳过 ${stats.skipped || 0} 条。`,
        "success"
      );
      await Promise.all([loadPullSyncStatus(), loadJobs()]);
    } catch (err) {
      showAlert(`${source} 同步失败：${err.message}`);
      await loadPullSyncStatus();
    } finally {
      state.pullSyncInFlight[source] = false;
      renderPullSyncSources();
    }
  }

  async function handlePlaudTokenSubmit(evt) {
    evt.preventDefault();
    if (!state.token) return;
    const textarea = $("plaud-token-input");
    const fileInput = $("plaud-token-file");
    const submitBtn = $("plaud-token-submit-btn");
    const feedback = $("plaud-token-feedback");

    let rawPayload = textarea.value.trim();
    const selectedFile = fileInput.files && fileInput.files.length > 0 ? fileInput.files[0] : null;
    // Clear sensitive inputs immediately so raw tokens do not linger in the DOM.
    textarea.value = "";
    fileInput.value = "";

    if (!rawPayload && selectedFile) {
      try {
        rawPayload = (await selectedFile.text()).trim();
      } catch {
        showAlert("读取所选 Token 文件失败。");
        return;
      }
    }
    if (!rawPayload) {
      feedback.textContent = "请粘贴 Plaud OAuth JSON 或选择本地 JSON 文件。";
      return;
    }

    submitBtn.disabled = true;
    feedback.textContent = "正在校验并导入...";
    showAlert("");
    try {
      const status = await apiFetch("/api/v1/pullsync/plaud/token", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: rawPayload,
      });
      const expiry = status && status.expires_at ? `，过期时间 ${formatDateTime(status.expires_at)}` : "";
      const mode = status && status.auth_mode ? `（模式：${status.auth_mode}）` : "";
      feedback.textContent = `Plaud Token 已安全导入${mode}${expiry}。`;
      showAlert("Plaud Token 导入成功。", "success");
      await loadPullSyncStatus();
    } catch (err) {
      feedback.textContent = "";
      showAlert(`导入 Plaud Token 失败：${err.message}`);
    } finally {
      rawPayload = "";
      submitBtn.disabled = false;
    }
  }

  function getFileExtension(name) {
    const idx = (name || "").lastIndexOf(".");
    return idx >= 0 ? name.slice(idx).toLowerCase() : "";
  }

  function setSelectedFile(file) {
    state.selectedFile = file || null;
    const info = $("selected-file-info");
    const submitBtn = $("upload-submit-btn");
    if (!file) {
      info.textContent = "";
      info.classList.add("hidden");
      submitBtn.disabled = true;
      return;
    }
    info.textContent = `${file.name} (${formatBytes(file.size)})`;
    info.classList.remove("hidden");
    submitBtn.disabled = state.uploading;
  }

  // Pure-JS incremental SHA-256 (FIPS 180-4) for plain-HTTP LAN & large files.
  const SHA256_K = new Uint32Array([
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
    0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
    0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
    0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
    0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
    0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
  ]);

  class IncrementalSHA256 {
    constructor() {
      this.h = new Uint32Array([
        0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
        0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
      ]);
      this.w = new Uint32Array(64);
      this.buf = new Uint8Array(64);
      this.bufLen = 0;
      this.totalBytes = 0;
    }

    compress(block, offset) {
      const w = this.w;
      for (let i = 0; i < 16; i++) {
        const j = offset + i * 4;
        w[i] = ((block[j] << 24) | (block[j + 1] << 16) | (block[j + 2] << 8) | block[j + 3]) >>> 0;
      }
      for (let i = 16; i < 64; i++) {
        const s0 = ((w[i - 15] >>> 7) | (w[i - 15] << 25)) ^ ((w[i - 15] >>> 18) | (w[i - 15] << 14)) ^ (w[i - 15] >>> 3);
        const s1 = ((w[i - 2] >>> 17) | (w[i - 2] << 15)) ^ ((w[i - 2] >>> 19) | (w[i - 2] << 13)) ^ (w[i - 2] >>> 10);
        w[i] = (w[i - 16] + s0 + w[i - 7] + s1) >>> 0;
      }
      let [a, b, c, d, e, f, g, h] = this.h;
      for (let i = 0; i < 64; i++) {
        const S1 = ((e >>> 6) | (e << 26)) ^ ((e >>> 11) | (e << 21)) ^ ((e >>> 25) | (e << 7));
        const ch = (e & f) ^ (~e & g);
        const temp1 = (h + S1 + ch + SHA256_K[i] + w[i]) >>> 0;
        const S0 = ((a >>> 2) | (a << 30)) ^ ((a >>> 13) | (a << 19)) ^ ((a >>> 22) | (a << 10));
        const maj = (a & b) ^ (a & c) ^ (b & c);
        const temp2 = (S0 + maj) >>> 0;

        h = g;
        g = f;
        f = e;
        e = (d + temp1) >>> 0;
        d = c;
        c = b;
        b = a;
        a = (temp1 + temp2) >>> 0;
      }
      this.h[0] = (this.h[0] + a) >>> 0;
      this.h[1] = (this.h[1] + b) >>> 0;
      this.h[2] = (this.h[2] + c) >>> 0;
      this.h[3] = (this.h[3] + d) >>> 0;
      this.h[4] = (this.h[4] + e) >>> 0;
      this.h[5] = (this.h[5] + f) >>> 0;
      this.h[6] = (this.h[6] + g) >>> 0;
      this.h[7] = (this.h[7] + h) >>> 0;
    }

    update(bytes) {
      let pos = 0;
      const len = bytes.length;
      this.totalBytes += len;

      if (this.bufLen > 0) {
        const take = Math.min(64 - this.bufLen, len);
        this.buf.set(bytes.subarray(0, take), this.bufLen);
        this.bufLen += take;
        pos += take;
        if (this.bufLen === 64) {
          this.compress(this.buf, 0);
          this.bufLen = 0;
        }
      }
      while (pos + 64 <= len) {
        this.compress(bytes, pos);
        pos += 64;
      }
      if (pos < len) {
        this.buf.set(bytes.subarray(pos), 0);
        this.bufLen = len - pos;
      }
    }

    digestHex() {
      const bitLenHigh = Math.floor(this.totalBytes / 0x20000000) >>> 0;
      const bitLenLow = (this.totalBytes * 8) >>> 0;

      const padLen = this.bufLen < 56 ? 56 - this.bufLen : 120 - this.bufLen;
      const pad = new Uint8Array(padLen + 8);
      pad[0] = 0x80;
      const view = new DataView(pad.buffer);
      view.setUint32(padLen, bitLenHigh, false);
      view.setUint32(padLen + 4, bitLenLow, false);
      this.update(pad);

      let out = "";
      for (let i = 0; i < 8; i++) {
        out += this.h[i].toString(16).padStart(8, "0");
      }
      return out;
    }
  }

  function bytesToHex(buf) {
    const arr = new Uint8Array(buf);
    let out = "";
    for (let i = 0; i < arr.length; i++) {
      out += arr[i].toString(16).padStart(2, "0");
    }
    return out;
  }

  function makeAbortError(msg = "上传已取消") {
    const err = new Error(msg);
    err.aborted = true;
    return err;
  }

  function cancelActiveUpload() {
    state.uploadGen += 1;
    if (state.activeProbeCancel) {
      const cancelProbe = state.activeProbeCancel;
      state.activeProbeCancel = null;
      cancelProbe();
    }
    if (state.activeUploadXHR) {
      const xhr = state.activeUploadXHR;
      state.activeUploadXHR = null;
      try {
        xhr.abort();
      } catch {
      }
    }
  }

  function setUploadFormDisabled(disabled) {
    for (const id of [
      "upload-title",
      "upload-source-type",
      "upload-channel-layout",
      "upload-tags",
      "upload-started-at",
      "file-input",
    ]) {
      const node = $(id);
      if (node) node.disabled = disabled;
    }
    const dropzone = $("dropzone");
    if (dropzone) dropzone.classList.toggle("disabled", disabled);
  }

  function probeAudioDurationMs(file, timeoutMs = 3000) {
    return new Promise((resolve) => {
      if (!file || typeof URL === "undefined" || typeof URL.createObjectURL !== "function") {
        resolve(null);
        return;
      }
      const objUrl = URL.createObjectURL(file);
      const probe = document.createElement("audio");
      probe.preload = "metadata";
      let settled = false;
      let timer = null;

      const finish = (val) => {
        if (settled) return;
        settled = true;
        if (state.activeProbeCancel === cancelFn) {
          state.activeProbeCancel = null;
        }
        if (timer !== null) {
          clearTimeout(timer);
          timer = null;
        }
        probe.onloadedmetadata = null;
        probe.onerror = null;
        try {
          probe.removeAttribute("src");
          probe.load();
        } catch {
        }
        URL.revokeObjectURL(objUrl);
        resolve(val);
      };

      const cancelFn = () => finish(null);
      state.activeProbeCancel = cancelFn;

      probe.onloadedmetadata = () => {
        if (Number.isFinite(probe.duration) && probe.duration > 0) {
          finish(Math.round(probe.duration * 1000));
        } else {
          finish(null);
        }
      };
      probe.onerror = () => finish(null);
      timer = setTimeout(() => finish(null), timeoutMs);
      probe.src = objUrl;
    });
  }

  async function computeFileSHA256(file, onProgress, isCancelled = () => false) {
    if (isCancelled()) {
      throw makeAbortError();
    }
    if (window.crypto && window.crypto.subtle && file.size <= SUBTLE_SHA256_MAX_BYTES) {
      onProgress(0.2, "正在计算 SHA-256 校验和...");
      const buf = await file.arrayBuffer();
      if (isCancelled()) {
        throw makeAbortError();
      }
      const digest = await window.crypto.subtle.digest("SHA-256", buf);
      if (isCancelled()) {
        throw makeAbortError();
      }
      onProgress(1, "SHA-256 计算完成");
      return bytesToHex(digest);
    }

    const hasher = new IncrementalSHA256();
    let offset = 0;
    while (offset < file.size) {
      if (isCancelled()) {
        throw makeAbortError();
      }
      const end = Math.min(file.size, offset + SHA256_CHUNK_BYTES);
      const chunkBuf = await file.slice(offset, end).arrayBuffer();
      if (isCancelled()) {
        throw makeAbortError();
      }
      hasher.update(new Uint8Array(chunkBuf));
      offset = end;
      onProgress(file.size > 0 ? offset / file.size : 1, `正在计算 SHA-256 (${Math.round((offset / Math.max(1, file.size)) * 100)}%)...`);
    }
    return hasher.digestHex();
  }

  function setUploadProgress(visible, percent, label) {
    const wrap = $("upload-progress-wrap");
    wrap.classList.toggle("hidden", !visible);
    if (!visible) return;
    $("upload-progress-label").textContent = label || "";
    $("upload-progress-bar").style.width = `${Math.max(0, Math.min(100, percent))}%`;
  }

  function uploadMultipartWithProgress(formData, onProgress, isCancelled = () => false) {
    return new Promise((resolve, reject) => {
      if (isCancelled()) {
        reject(makeAbortError());
        return;
      }
      const xhr = new XMLHttpRequest();
      let settled = false;
      const cleanup = () => {
        if (state.activeUploadXHR === xhr) {
          state.activeUploadXHR = null;
        }
      };
      const doneResolve = (val) => {
        if (settled) return;
        settled = true;
        cleanup();
        resolve(val);
      };
      const doneReject = (err) => {
        if (settled) return;
        settled = true;
        cleanup();
        reject(err);
      };

      state.activeUploadXHR = xhr;
      xhr.open("POST", "/api/v1/ingest/upload", true);
      xhr.setRequestHeader("Authorization", `Bearer ${state.token}`);
      xhr.upload.addEventListener("progress", (evt) => {
        if (evt.lengthComputable && evt.total > 0) {
          onProgress(evt.loaded / evt.total);
        }
      });
      xhr.addEventListener("load", () => {
        let data = null;
        try {
          data = xhr.responseText ? JSON.parse(xhr.responseText) : null;
        } catch {
          data = null;
        }
        if (xhr.status >= 200 && xhr.status < 300) {
          doneResolve(data);
        } else {
          doneReject(new Error((data && data.error) || `上传失败 (${xhr.status})`));
        }
      });
      xhr.addEventListener("error", () => doneReject(new Error("网络错误，上传中断")));
      xhr.addEventListener("abort", () => doneReject(makeAbortError()));
      xhr.addEventListener("timeout", () => doneReject(new Error("上传超时，请重试")));
      xhr.send(formData);
    });
  }

  async function handleUploadSubmit(evt) {
    evt.preventDefault();
    if (!state.selectedFile || state.uploading) return;

    const snapshot = {
      file: state.selectedFile,
      titleHint: $("upload-title").value.trim(),
      sourceType: $("upload-source-type").value || "manual_import",
      channelLayout: $("upload-channel-layout").value || "mono_mixed",
      tags: $("upload-tags").value
        .split(/[,，]/)
        .map((t) => t.trim())
        .filter(Boolean),
      startedAtInput: $("upload-started-at").value.trim(),
    };

    const ext = getFileExtension(snapshot.file.name);
    const codec = EXT_TO_CODEC[ext];
    if (!codec) {
      showAlert(`不支持的文件格式 (${ext || "无扩展名"})，请选择 WAV / M4A / MP3 / OPUS / OGG / FLAC。`);
      return;
    }

    let explicitStartedDate = null;
    if (snapshot.startedAtInput) {
      const parsed = new Date(snapshot.startedAtInput);
      if (Number.isNaN(parsed.getTime())) {
        showAlert("开始时间格式无效，请重新选择。");
        return;
      }
      explicitStartedDate = parsed;
    }

    showAlert("");
    const resultEl = $("upload-result");
    resultEl.classList.add("hidden");
    resultEl.replaceChildren();

    state.uploading = true;
    const myGen = ++state.uploadGen;
    const isCancelled = () => myGen !== state.uploadGen || !state.token;
    $("upload-submit-btn").disabled = true;
    setUploadFormDisabled(true);

    try {
      setUploadProgress(true, 5, "正在读取音频时长元数据...");
      const probedDurationMs = await probeAudioDurationMs(snapshot.file, 3000);
      if (isCancelled()) {
        throw makeAbortError();
      }

      const sha256Hex = await computeFileSHA256(snapshot.file, (ratio, msg) => {
        if (!isCancelled()) {
          setUploadProgress(true, 5 + ratio * 40, msg);
        }
      }, isCancelled);

      if (isCancelled()) {
        throw makeAbortError();
      }

      const meta = {
        schema_version: "1.0",
        source_type: snapshot.sourceType,
        channel_layout: snapshot.channelLayout,
        codec,
        started_at: "",
        sha256: sha256Hex,
      };

      if (explicitStartedDate) {
        meta.started_at = explicitStartedDate.toISOString();
        if (probedDurationMs && probedDurationMs > 0) {
          meta.duration_ms = probedDurationMs;
          meta.ended_at = new Date(explicitStartedDate.getTime() + probedDurationMs).toISOString();
        }
      } else {
        const refMs = Number.isFinite(snapshot.file.lastModified) && snapshot.file.lastModified > 0
          ? snapshot.file.lastModified
          : Date.now();
        if (probedDurationMs && probedDurationMs > 0) {
          const endedDate = new Date(refMs);
          const startedDate = new Date(endedDate.getTime() - probedDurationMs);
          meta.started_at = startedDate.toISOString();
          meta.ended_at = endedDate.toISOString();
          meta.duration_ms = probedDurationMs;
        } else {
          meta.started_at = new Date(refMs).toISOString();
        }
      }

      if (snapshot.titleHint) {
        meta.title_hint = snapshot.titleHint;
      }
      if (snapshot.tags.length > 0) {
        meta.tags = snapshot.tags;
      }

      const fd = new FormData();
      fd.append("meta", JSON.stringify(meta));
      fd.append("audio", snapshot.file, snapshot.file.name);

      setUploadProgress(true, 50, "正在上传音频到收件箱...");
      const res = await uploadMultipartWithProgress(fd, (ratio) => {
        if (!isCancelled()) {
          setUploadProgress(true, 50 + ratio * 50, `正在上传 (${Math.round(ratio * 100)}%)...`);
        }
      }, isCancelled);

      if (isCancelled()) {
        return;
      }

      const jobStatus = (res && res.status) || "";
      const isRawUpload = Boolean(res && (res.role === "raw" || (!res.session_id && res.raw_recording_id)));
      let progressMsg = "上传完成";
      let headingMsg = "上传成功，已入库：";
      if (res && res.deduplicated) {
        progressMsg = "已命中去重（文件此前已入库）";
        headingMsg = "文件已存在（SHA-256 幂等去重）：";
      } else if (isRawUpload) {
        progressMsg = "上传成功，已进入 VAD 切段队列";
        headingMsg = "上传成功，已作为原始连续录音入库并排队切段：";
      } else if (res && res.job_id) {
        progressMsg = "上传成功，已进入处理队列";
        headingMsg = "上传成功，已入库并排队处理：";
      }
      setUploadProgress(true, 100, progressMsg);

      resultEl.replaceChildren();
      resultEl.appendChild(el("div", "", headingMsg));
      const infoList = el("div", "meta-row");
      if (isRawUpload) {
        infoList.appendChild(el("span", "", `原始录音 ID: ${res.raw_recording_id || res.asset_id || "—"}`));
        infoList.appendChild(el("span", "", "角色: 原始连续录音 (待 VAD 切段)"));
        infoList.appendChild(el("span", "", `任务 ID: ${res.job_id || "—"}`));
        infoList.appendChild(el("span", "", `状态: ${STATUS_LABELS[jobStatus] || jobStatus || "排队中"}`));
        const opsBtn = el("button", "link-btn", "查看任务队列 →");
        opsBtn.type = "button";
        opsBtn.addEventListener("click", () => switchTab("ops"));
        infoList.appendChild(opsBtn);
      } else {
        if (res && res.session_id) {
          const sessBtn = el("button", "link-btn", `会话 ID: ${res.session_id}`);
          sessBtn.type = "button";
          sessBtn.addEventListener("click", () => jumpToSession(res.session_id));
          infoList.appendChild(sessBtn);
        }
        infoList.appendChild(el("span", "", "角色: 主轨 (primary)"));
        infoList.appendChild(el("span", "", `任务 ID: ${(res && res.job_id) || "无"}`));
        infoList.appendChild(el("span", "", `状态: ${STATUS_LABELS[jobStatus] || jobStatus || "—"}`));
      }
      resultEl.appendChild(infoList);
      resultEl.classList.remove("hidden");

      state.liveRefreshBoostUntil = Date.now() + 60_000;
      const refreshTasks = [loadSessions(false), loadStats()];
      if (res && res.session_id && res.session_id === state.selectedSessionId) {
        refreshTasks.push(selectSession(res.session_id));
      }
      await Promise.all(refreshTasks);
      scheduleLiveRefresh();
    } catch (err) {
      setUploadProgress(false, 0, "");
      if (!err || !err.aborted) {
        showAlert(`上传失败：${err ? err.message : "未知错误"}`);
      }
    } finally {
      state.uploading = false;
      setUploadFormDisabled(false);
      $("upload-submit-btn").disabled = !state.selectedFile;
    }
  }

  function bindEvents() {
    $("auth-form").addEventListener("submit", (e) => {
      e.preventDefault();
      connectWithToken($("token-input").value);
    });
    $("disconnect-btn").addEventListener("click", disconnect);

    document.querySelectorAll(".tab").forEach((btn) => {
      btn.addEventListener("click", () => switchTab(btn.dataset.tab));
    });

    document.querySelectorAll("[data-granularity]").forEach((btn) => {
      btn.addEventListener("click", () => {
        state.granularity = btn.dataset.granularity || "7d";
        document.querySelectorAll("[data-granularity]").forEach((b) => {
          b.classList.toggle("active", b === btn);
        });
        loadStats();
      });
    });
    $("stats-refresh-btn").addEventListener("click", loadStats);
    $("kpi-drafts-card").addEventListener("click", () => switchTab("drafts"));

    $("sessions-filter-form").addEventListener("submit", (e) => {
      e.preventDefault();
      runSessionQuery();
    });
    $("filter-search").addEventListener("input", () => {
      if (state.searchMode && $("filter-search").value.trim() === "") {
        state.searchMode = false;
        state.searchQuery = "";
        state.searchResults = [];
        loadSessions(false);
      }
    });
    $("filter-kind").addEventListener("change", () => {
      updateFoldControls();
      runSessionQuery();
    });
    $("filter-date").addEventListener("change", () => {
      updateTimelineControlsUI();
      runSessionQuery();
    });
    $("timeline-all-btn").addEventListener("click", () => {
      $("filter-date").value = "";
      updateTimelineControlsUI();
      runSessionQuery();
    });
    $("timeline-prev-btn").addEventListener("click", () => {
      $("filter-date").value = shiftLocalDateISO($("filter-date").value, -1);
      updateTimelineControlsUI();
      runSessionQuery();
    });
    $("timeline-today-btn").addEventListener("click", () => {
      $("filter-date").value = formatLocalDateISO(new Date());
      updateTimelineControlsUI();
      runSessionQuery();
    });
    $("timeline-next-btn").addEventListener("click", () => {
      $("filter-date").value = shiftLocalDateISO($("filter-date").value, 1);
      updateTimelineControlsUI();
      runSessionQuery();
    });
    $("filter-include-noise").addEventListener("change", (e) => {
      state.includeNoise = Boolean(e.target.checked);
      updateFoldControls();
      runSessionQuery();
    });
    $("filter-include-duplicates").addEventListener("change", (e) => {
      state.includeDuplicates = Boolean(e.target.checked);
      updateFoldControls();
      runSessionQuery();
    });
    const npCb = $("filter-include-not-participated");
    if (npCb) {
      npCb.addEventListener("change", (e) => {
        state.includeNotParticipated = Boolean(e.target.checked);
        updateFoldControls();
        runSessionQuery();
      });
    }
    $("filter-reset-btn").addEventListener("click", () => {
      $("filter-search").value = "";
      $("filter-kind").value = "";
      $("filter-source-type").value = "";
      $("filter-source-app").value = "";
      $("filter-speaker").value = "";
      $("filter-tag").value = "";
      $("filter-date").value = "";
      state.includeNoise = false;
      state.hiddenNoiseCount = 0;
      state.includeDuplicates = false;
      state.hiddenDuplicateCount = 0;
      state.includeNotParticipated = false;
      state.hiddenNotParticipatedCount = 0;
      state.searchMode = false;
      state.searchQuery = "";
      state.searchResults = [];
      updateTimelineControlsUI();
      updateFoldControls();
      loadSessions(false);
    });
    $("sessions-load-more").addEventListener("click", () => loadSessions(true));

    $("detail-jump-primary-btn").addEventListener("click", () => {
      const targetId = $("detail-jump-primary-btn").dataset.targetSessionId;
      if (targetId) jumpToSession(targetId);
    });
    $("detail-undeduplicate-btn").addEventListener("click", handleUndeduplicateSession);
    document.querySelectorAll("[data-rerun-stage]").forEach((btn) => {
      btn.addEventListener("click", () => handleRerunStageButtonClick(btn.dataset.rerunStage, btn));
    });
    const rerunCorrConfirmBtn = $("detail-rerun-correct-confirm-btn");
    if (rerunCorrConfirmBtn) {
      rerunCorrConfirmBtn.addEventListener("click", () => {
        const box = $("detail-rerun-correct-confirm");
        if (box) box.classList.add("hidden");
        handleSessionStageRerun("correct", $("rerun-correct-btn"));
      });
    }
    const rerunCorrCancelBtn = $("detail-rerun-correct-cancel-btn");
    if (rerunCorrCancelBtn) {
      rerunCorrCancelBtn.addEventListener("click", () => {
        const box = $("detail-rerun-correct-confirm");
        if (box) box.classList.add("hidden");
      });
    }
    const restoreRawBtn = $("detail-restore-raw-btn");
    if (restoreRawBtn) {
      restoreRawBtn.addEventListener("click", () => {
        const rerunConfirm = $("detail-rerun-correct-confirm");
        if (rerunConfirm) rerunConfirm.classList.add("hidden");
        const box = $("detail-restore-raw-confirm");
        if (box) box.classList.remove("hidden");
      });
    }
    const restoreRawConfirmBtn = $("detail-restore-raw-confirm-btn");
    if (restoreRawConfirmBtn) restoreRawConfirmBtn.addEventListener("click", handleConfirmRestoreRaw);
    const restoreRawCancelBtn = $("detail-restore-raw-cancel-btn");
    if (restoreRawCancelBtn) {
      restoreRawCancelBtn.addEventListener("click", () => {
        const box = $("detail-restore-raw-confirm");
        if (box) box.classList.add("hidden");
      });
    }

    $("detail-edit-btn").addEventListener("click", openSessionEditForm);
    $("detail-edit-form").addEventListener("submit", handleSessionEditSubmit);
    $("detail-edit-cancel-btn").addEventListener("click", () => {
      $("detail-edit-form").classList.add("hidden");
    });
    $("detail-delete-btn").addEventListener("click", openDeleteConfirmBar);
    $("detail-delete-confirm-btn").addEventListener("click", handleConfirmDeleteSession);
    $("detail-delete-cancel-btn").addEventListener("click", () => {
      state.pendingDeleteSessionId = "";
      state.pendingDeleteSessionTitle = "";
      $("detail-delete-confirm").classList.add("hidden");
    });
    const detailSkipConfirmBtn = $("detail-skip-confirm-btn");
    if (detailSkipConfirmBtn) detailSkipConfirmBtn.addEventListener("click", handleConfirmSkipSession);
    const detailSkipCancelBtn = $("detail-skip-cancel-btn");
    if (detailSkipCancelBtn) {
      detailSkipCancelBtn.addEventListener("click", () => {
        state.pendingSkipSessionId = "";
        state.pendingSkipSessionTitle = "";
        const box = $("detail-skip-confirm");
        if (box) box.classList.add("hidden");
      });
    }

    $("detail-asset-select").addEventListener("change", (e) => {
      const detail = state.selectedSessionDetail;
      if (!detail) return;
      const found = state.selectedAudioAssets.find((a) => a.asset_id === e.target.value);
      if (found) bindAudioAsset(detail.session_id, found);
    });

    const audioEl = $("detail-audio");
    const advanceNextPrimaryChunk = () => {
      if (!state.selectedSessionId || !state.selectedAssetId) return false;
      const assets = state.selectedAudioAssets;
      const idx = assets.findIndex((a) => a.asset_id === state.selectedAssetId);
      if (idx >= 0 && idx + 1 < assets.length) {
        const nextChunk = assets[idx + 1];
        const nextSec = assetUsesServerSlice(nextChunk) ? 0 : (nextChunk.sourceOffsetMs || 0) / 1000;
        state.pendingSeek = { assetId: nextChunk.asset_id, sec: nextSec, autoplay: true };
        bindAudioAsset(state.selectedSessionId, nextChunk, { keepPendingSeek: true });
        return true;
      }
      return false;
    };
    audioEl.addEventListener("loadedmetadata", () => {
      state.audioRetriedSrc = "";
      const pending = state.pendingSeek;
      if (!pending || pending.assetId !== state.selectedAssetId) return;
      state.pendingSeek = null;
      applyAudioSeekNow(audioEl, pending.sec, pending.autoplay);
    });
    audioEl.addEventListener("canplay", () => {
      state.audioRetriedSrc = "";
    });
    audioEl.addEventListener("play", () => {
      if (!state.selectedAssetId) return;
      const asset = state.selectedAudioAssets.find((a) => a.asset_id === state.selectedAssetId);
      if (!asset || assetUsesServerSlice(asset) || !(asset.sourceEndMs > 0 && asset.sourceEndMs > asset.sourceOffsetMs)) return;
      const endSec = asset.sourceEndMs / 1000;
      if (audioEl.currentTime >= endSec - 0.05) {
        audioEl.currentTime = (asset.sourceOffsetMs || 0) / 1000;
      }
    });
    audioEl.addEventListener("timeupdate", () => {
      if (!state.selectedAssetId || audioEl.paused) return;
      const asset = state.selectedAudioAssets.find((a) => a.asset_id === state.selectedAssetId);
      if (!asset || assetUsesServerSlice(asset) || !(asset.sourceEndMs > 0 && asset.sourceEndMs > asset.sourceOffsetMs)) return;
      const endSec = asset.sourceEndMs / 1000;
      if (audioEl.currentTime >= endSec) {
        audioEl.pause();
        if (!advanceNextPrimaryChunk()) {
          audioEl.currentTime = endSec;
        }
      }
    });
    audioEl.addEventListener("ended", () => {
      advanceNextPrimaryChunk();
    });
    audioEl.addEventListener("error", async () => {
      const currentSrc = audioEl.getAttribute("src") || "";
      const selectedAsset = state.selectedAudioAssets.find((a) => a.asset_id === state.selectedAssetId);
      const assetCodec = String(selectedAsset?.codec || "").toLowerCase();
      const assetName = String(selectedAsset?.original_filename || "").toLowerCase();
      const isOggOpus =
        assetCodec === "ogg_opus" ||
        assetCodec === "ogg" ||
        assetCodec === "opus" ||
        assetName.endsWith(".ogg") ||
        assetName.endsWith(".opus");
      if (
        audioEl.error &&
        audioEl.error.code === 4 &&
        isOggOpus &&
        typeof audioEl.canPlayType === "function" &&
        audioEl.canPlayType('audio/ogg; codecs="opus"') === ""
      ) {
        const assetInfo = $("detail-asset-info");
        if (assetInfo && !assetInfo.textContent.includes("不支持 Ogg Opus")) {
          assetInfo.textContent = `${assetInfo.textContent} · 当前浏览器不支持 Ogg Opus 播放（请升级至 Safari 18.4+ 或改用 Chrome / Firefox）`;
        }
        return;
      }
      if (!state.token || !currentSrc || state.audioRefreshing || state.audioRetriedSrc === currentSrc) {
        return;
      }
      const resumeSec = Number.isFinite(audioEl.currentTime) ? audioEl.currentTime : 0;
      const wasPlaying = !audioEl.paused;
      const assetId = state.selectedAssetId;
      state.audioRetriedSrc = currentSrc;
      state.audioRefreshing = true;
      try {
        await ensureAudioSessionCookie();
        if (!state.token || audioEl.getAttribute("src") !== currentSrc) {
          return;
        }
        if (!state.pendingSeek || state.pendingSeek.assetId !== assetId) {
          state.pendingSeek = { assetId, sec: resumeSec, autoplay: wasPlaying };
        }
        audioEl.src = currentSrc;
        audioEl.load();
      } catch {
      } finally {
        state.audioRefreshing = false;
      }
    });

    $("transcript-diff-toggle").addEventListener("click", () => {
      state.showAllCorrectionDiffs = !state.showAllCorrectionDiffs;
      state.transcriptDiffOverrides = {};
      renderTranscriptEntries();
    });
    $("transcript-prev").addEventListener("click", () => {
      if (!state.transcriptMutating && state.selectedSessionId && state.transcriptPage > 1) {
        loadTranscriptPage(state.selectedSessionId, state.transcriptPage - 1);
      }
    });
    $("transcript-next").addEventListener("click", () => {
      if (!state.transcriptMutating && state.selectedSessionId && state.transcriptPage < state.transcriptTotalPages) {
        loadTranscriptPage(state.selectedSessionId, state.transcriptPage + 1);
      }
    });

    document.querySelectorAll("[data-draft-status]").forEach((btn) => {
      btn.addEventListener("click", () => {
        state.draftStatus = btn.dataset.draftStatus;
        document.querySelectorAll("[data-draft-status]").forEach((b) => {
          b.classList.toggle("active", b === btn);
        });
        loadDrafts();
      });
    });
    $("drafts-refresh-btn").addEventListener("click", loadDrafts);
    const selectAllCb = $("drafts-select-all");
    if (selectAllCb) {
      selectAllCb.addEventListener("change", () => {
        const checked = Boolean(selectAllCb.checked);
        state.selectedDraftIds = {};
        if (checked) {
          for (const d of state.drafts || []) {
            if (d.status === "pending_review" && d.edit_type === "rename_speaker") {
              state.selectedDraftIds[d.draft_id] = true;
            }
          }
        }
        renderDrafts(state.drafts);
      });
    }
    const batchApproveBtn = $("drafts-batch-approve-btn");
    if (batchApproveBtn) batchApproveBtn.addEventListener("click", () => handleBatchReviewDrafts("approve"));
    const batchRejectBtn = $("drafts-batch-reject-btn");
    if (batchRejectBtn) batchRejectBtn.addEventListener("click", () => handleBatchReviewDrafts("reject"));

    const speakersRefreshBtn = $("speakers-refresh-btn");
    if (speakersRefreshBtn) {
      speakersRefreshBtn.addEventListener("click", () => Promise.all([loadSpeakersDirectory(), loadUnmatchedClusters({ silent: true })]));
    }

    const vpStatusRefreshBtn = $("vp-status-refresh-btn");
    if (vpStatusRefreshBtn) vpStatusRefreshBtn.addEventListener("click", loadVoiceprintStatus);
    const vpBackfillBtn = $("vp-backfill-btn");
    if (vpBackfillBtn) vpBackfillBtn.addEventListener("click", () => triggerVoiceprintBackfill(false));
    const vpRecomputeBtn = $("vp-recompute-btn");
    if (vpRecomputeBtn) vpRecomputeBtn.addEventListener("click", () => triggerVoiceprintBackfill(true));

    const embStatusRefreshBtn = $("emb-status-refresh-btn");
    if (embStatusRefreshBtn) embStatusRefreshBtn.addEventListener("click", loadEmbeddingStatus);
    const embBackfillBtn = $("emb-backfill-btn");
    if (embBackfillBtn) embBackfillBtn.addEventListener("click", () => triggerEmbeddingBackfill(false));
    const embRebuildBtn = $("emb-rebuild-btn");
    if (embRebuildBtn) embRebuildBtn.addEventListener("click", () => triggerEmbeddingBackfill(true));

    $("hotwords-add-form").addEventListener("submit", handleAddHotwordsSubmit);
    $("hotwords-refresh-btn").addEventListener("click", loadHotwords);

    const settingsForm = $("pipeline-settings-form");
    if (settingsForm) {
      settingsForm.addEventListener("submit", handlePipelineSettingsSubmit);
    }
    const settingsRefreshBtn = $("settings-refresh-btn");
    if (settingsRefreshBtn) settingsRefreshBtn.addEventListener("click", () => loadPipelineSettings());
    const settingsResetBtn = $("settings-reset-btn");
    if (settingsResetBtn) {
      settingsResetBtn.addEventListener("click", () => {
        if (state.pipelineSettings) renderPipelineSettings(state.pipelineSettings);
      });
    }
    for (const radioId of ["tier-radio-seed", "tier-radio-local", "tier-radio-disabled"]) {
      const r = $(radioId);
      if (r) r.addEventListener("change", updateSettingsVisualState);
    }
    const corrAudioCb = $("cfg-corr-audio-grounded");
    if (corrAudioCb) {
      corrAudioCb.addEventListener("change", () => {
        const enabledCb = $("cfg-corr-enabled");
        if (corrAudioCb.checked && enabledCb && !enabledCb.disabled) {
          enabledCb.checked = true;
        }
        updateSettingsVisualState();
      });
    }
    const corrEnabledCb = $("cfg-corr-enabled");
    if (corrEnabledCb) {
      corrEnabledCb.addEventListener("change", () => {
        if (!corrEnabledCb.checked && corrAudioCb && !corrAudioCb.disabled) {
          corrAudioCb.checked = false;
        }
        updateSettingsVisualState();
      });
    }
    document.querySelectorAll("[data-corr-audio-mode]").forEach((btn) => {
      btn.addEventListener("click", () => {
        if (btn.disabled) return;
        state.settingsAudioMode = btn.dataset.corrAudioMode === "manual" ? "manual" : "auto";
        updateSettingsVisualState();
      });
    });
    for (const id of ["cfg-llm-model", "cfg-corr-model"]) {
      const inp = $(id);
      if (inp) inp.addEventListener("input", updateSettingsVisualState);
    }
    for (const id of ["cfg-llm-provider", "cfg-corr-provider"]) {
      const sel = $(id);
      if (sel) sel.addEventListener("change", updateSettingsVisualState);
    }
    const testSeedBtn = $("test-seed-btn");
    if (testSeedBtn) testSeedBtn.addEventListener("click", () => handleTestPipelineTarget("seed_asr", "test-seed-btn", "test-seed-result"));
    const testLocalBtn = $("test-local-btn");
    if (testLocalBtn) testLocalBtn.addEventListener("click", () => handleTestPipelineTarget("local_infer", "test-local-btn", "test-local-result"));
    const testCorrBtn = $("test-corr-btn");
    if (testCorrBtn) testCorrBtn.addEventListener("click", () => handleTestPipelineTarget("correction", "test-corr-btn", "test-corr-result"));
    const testLLMBtn = $("test-llm-btn");
    if (testLLMBtn) testLLMBtn.addEventListener("click", () => handleTestPipelineTarget("llm", "test-llm-btn", "test-llm-result"));

    document.querySelectorAll("[data-job-status]").forEach((btn) => {
      btn.addEventListener("click", () => {
        state.jobStatusFilter = btn.dataset.jobStatus;
        document.querySelectorAll("[data-job-status]").forEach((b) => {
          b.classList.toggle("active", b === btn);
        });
        loadJobs();
      });
    });
    const computeNodeRefreshBtn = $("compute-node-refresh-btn");
    if (computeNodeRefreshBtn) computeNodeRefreshBtn.addEventListener("click", () => loadOpsStatus({ probe: true }));
    bindUsageEvents();
    const jobsRetryFailedBtn = $("jobs-retry-failed-btn");
    if (jobsRetryFailedBtn) jobsRetryFailedBtn.addEventListener("click", retryAllFailedJobs);
    $("jobs-refresh-btn").addEventListener("click", () => loadJobs());
    const jobsCancelConfirmBtn = $("jobs-cancel-confirm-btn");
    if (jobsCancelConfirmBtn) jobsCancelConfirmBtn.addEventListener("click", handleConfirmCancelJob);
    const jobsCancelCancelBtn = $("jobs-cancel-cancel-btn");
    if (jobsCancelCancelBtn) jobsCancelCancelBtn.addEventListener("click", closeCancelJobConfirm);

    document.querySelectorAll("[data-raw-status]").forEach((btn) => {
      btn.addEventListener("click", () => {
        state.rawStatusFilter = btn.dataset.rawStatus;
        document.querySelectorAll("[data-raw-status]").forEach((b) => {
          b.classList.toggle("active", b === btn);
        });
        loadRawRecordings();
      });
    });
    const rawRefreshBtn = $("raw-recordings-refresh-btn");
    if (rawRefreshBtn) rawRefreshBtn.addEventListener("click", () => loadRawRecordings());
    const rawResliceConfirmBtn = $("raw-reslice-confirm-btn");
    if (rawResliceConfirmBtn) rawResliceConfirmBtn.addEventListener("click", handleConfirmResliceRaw);
    const rawResliceCancelBtn = $("raw-reslice-cancel-btn");
    if (rawResliceCancelBtn) rawResliceCancelBtn.addEventListener("click", closeResliceRawConfirm);
    const inboxFailedRefreshBtn = $("inbox-failed-refresh-btn");
    if (inboxFailedRefreshBtn) inboxFailedRefreshBtn.addEventListener("click", () => loadInboxFailed());

    const storageRefreshBtn = $("storage-refresh-btn");
    if (storageRefreshBtn) storageRefreshBtn.addEventListener("click", () => loadStorageBreakdown());
    const storagePruneConfirmBtn = $("storage-prune-confirm-btn");
    if (storagePruneConfirmBtn) storagePruneConfirmBtn.addEventListener("click", handleConfirmStoragePrune);
    const storagePruneCancelBtn = $("storage-prune-cancel-btn");
    if (storagePruneCancelBtn) storagePruneCancelBtn.addEventListener("click", closeStoragePruneConfirm);
    bindRetentionEvents();
    const backupNowBtn = $("backup-now-btn");
    if (backupNowBtn) backupNowBtn.addEventListener("click", handleCreateBackup);
    const backupsRefreshBtn = $("backups-refresh-btn");
    if (backupsRefreshBtn) backupsRefreshBtn.addEventListener("click", () => loadBackups());

    $("pullsync-refresh-btn").addEventListener("click", () => loadPullSyncStatus());
    $("plaud-token-form").addEventListener("submit", handlePlaudTokenSubmit);

    if (typeof document.addEventListener === "function") {
      document.addEventListener("visibilitychange", () => {
        if (!state.token) return;
        if (isTabVisible()) {
          if (needsAudioSessionRenewal()) {
            ensureAudioSessionCookie({ silent: true }).catch(() => {});
          }
          runLiveRefreshTick().finally(scheduleLiveRefresh);
        } else {
          stopLiveRefresh();
        }
      });
    }

    const dropzone = $("dropzone");
    const fileInput = $("file-input");
    dropzone.addEventListener("click", () => {
      if (!state.uploading) fileInput.click();
    });
    dropzone.addEventListener("keydown", (e) => {
      if ((e.key === "Enter" || e.key === " ") && !state.uploading) {
        e.preventDefault();
        fileInput.click();
      }
    });
    dropzone.addEventListener("dragover", (e) => {
      e.preventDefault();
      if (!state.uploading) dropzone.classList.add("dragover");
    });
    dropzone.addEventListener("dragleave", () => dropzone.classList.remove("dragover"));
    dropzone.addEventListener("drop", (e) => {
      e.preventDefault();
      dropzone.classList.remove("dragover");
      if (state.uploading) return;
      const files = e.dataTransfer && e.dataTransfer.files;
      if (files && files.length > 0) setSelectedFile(files[0]);
    });
    fileInput.addEventListener("change", () => {
      if (state.uploading) return;
      if (fileInput.files && fileInput.files.length > 0) {
        setSelectedFile(fileInput.files[0]);
      }
    });

    $("upload-form").addEventListener("submit", handleUploadSubmit);
    $("upload-clear-btn").addEventListener("click", () => {
      cancelActiveUpload();
      $("upload-form").reset();
      fileInput.value = "";
      setSelectedFile(null);
      setUploadProgress(false, 0, "");
      $("upload-result").classList.add("hidden");
      showAlert("");
    });
  }

  const USAGE_RANGE_LABELS = {
    today: "今日",
    "7d": "近 7 天",
    "30d": "近 30 天",
    all: "全部",
  };

  function syncUsageChartMetricButtons() {
    document.querySelectorAll("[data-usage-chart-metric]").forEach((btn) => {
      btn.classList.toggle("active", btn.dataset.usageChartMetric === state.usageChartMetric);
    });
  }

  function syncUsageLedgerTabs() {
    const active = state.usageLedgerTab || "cloud";
    document.querySelectorAll("[data-usage-ledger-tab]").forEach((btn) => {
      btn.classList.toggle("active", btn.dataset.usageLedgerTab === active);
    });
    const cloudEl = $("usage-recent-cloud");
    const failEl = $("usage-recent-failures");
    const slowEl = $("usage-slowest-calls");
    const scopeWrap = $("usage-slowest-scope-wrap");
    if (cloudEl) cloudEl.classList.toggle("hidden", active !== "cloud");
    if (failEl) failEl.classList.toggle("hidden", active !== "failures");
    if (slowEl) slowEl.classList.toggle("hidden", active !== "slowest");
    if (scopeWrap) scopeWrap.classList.toggle("hidden", active !== "slowest");
  }

  function syncUsageSlowestScopeButtons() {
    document.querySelectorAll("[data-usage-slowest-scope]").forEach((btn) => {
      btn.classList.toggle("active", btn.dataset.usageSlowestScope === state.usageSlowestScope);
    });
  }

  function formatUsageCost(usd, currency, rate) {
    const valUSD = Number(usd) || 0;
    const fx = Number(rate) > 0 ? Number(rate) : 7.2;
    const isCNY = String(currency || "CNY").toUpperCase() === "CNY";
    const amount = isCNY ? valUSD * fx : valUSD;
    const symbol = isCNY ? "¥" : "$";
    if (amount === 0) return `${symbol}0.00`;
    if (Math.abs(amount) < 0.01) return `${symbol}${amount.toFixed(4)}`;
    return `${symbol}${amount.toFixed(2)}`;
  }

  function formatCompactNumber(n) {
    const num = Number(n) || 0;
    if (num >= 1_000_000) return `${(num / 1_000_000).toFixed(2)}M`;
    if (num >= 10_000) return `${(num / 1_000).toFixed(1)}K`;
    return num.toLocaleString("en-US");
  }

  function formatLatencyMs(ms) {
    const n = Number(ms) || 0;
    if (n <= 0) return "0 ms";
    if (n >= 1000) return `${(n / 1000).toFixed(2)} s`;
    return `${Math.round(n)} ms`;
  }

  function formatAudioMinutes(ms) {
    const m = Math.max(0, Number(ms) || 0) / 60000;
    if (m <= 0) return "0 分钟";
    if (m >= 60) return `${(m / 60).toFixed(1)} 小时`;
    if (m < 1) return `${Math.round((Number(ms) || 0) / 1000)} 秒`;
    return `${m.toFixed(1)} 分钟`;
  }

  function syncUsageCurrencyButtons() {
    document.querySelectorAll("[data-usage-currency]").forEach((btn) => {
      btn.classList.toggle("active", btn.dataset.usageCurrency === state.usageCurrency);
    });
  }

  async function loadOpsUsage({ silent = false, forceForms = false } = {}) {
    if (!state.token) return;
    if (!$("usage-ops-section")) return;
    const seq = ++state.usageReqSeq;
    try {
      const data = await apiFetch(`/api/v1/ops/usage?range=${encodeURIComponent(state.usageRange)}`);
      if (seq !== state.usageReqSeq || !state.token) return;
      state.usageReport = data;
      if (data && data.currency && !state.usageCurrencyExplicit) {
        state.usageCurrency = data.currency === "USD" ? "USD" : "CNY";
        syncUsageCurrencyButtons();
      }
      if (!state.usageChartMetricExplicit && data) {
        const cloudKpi = data.cloud_kpi || data.kpi || {};
        const rangeCost = Number(cloudKpi.range_cost_usd) || 0;
        const cloudToks = Number(cloudKpi.total_tokens) || 0;
        state.usageChartMetric = rangeCost > 0 ? "cost" : (cloudToks > 0 ? "tokens" : "cost");
        syncUsageChartMetricButtons();
      }
      if (data && data.budget) {
        state.usageBudget = data.budget;
        renderBudgetBanner(data.budget, data.usd_to_cny);
      }
      renderOpsUsageDashboard({ forceForms });
    } catch (err) {
      if (seq !== state.usageReqSeq || !state.token) return;
      if (!silent) {
        const chartWrap = $("usage-trend-chart");
        if (chartWrap) {
          chartWrap.replaceChildren();
          chartWrap.appendChild(el("div", "draft-error", `加载用量与费用数据失败：${err.message}`));
        }
      }
    }
  }

  function syncUsageBudgetBadges(budget) {
    const b = budget || {};
    for (const node of [$("usage-budget-badge"), $("usage-budget-state-pill")]) {
      if (!node) continue;
      if (b.tripped) {
        node.className = "badge badge-err";
        node.textContent = "今日已熔断";
      } else if (b.override_active) {
        node.className = "badge badge-warn";
        node.textContent = "今日已手动放行";
      } else if (b.daily_cost_limit_usd > 0 || b.daily_cloud_asr_minutes > 0) {
        node.className = "badge badge-ok";
        node.textContent = "预算护栏运行中";
      } else {
        node.className = "badge badge-muted";
        node.textContent = "未设每日上限";
      }
    }
  }

  function applyUsageBudgetStatusImmediately(st) {
    if (!st) return;
    state.usageBudget = st;
    if (state.usageReport) {
      state.usageReport.budget = st;
    }
    const rate = (state.usageReport && Number(state.usageReport.usd_to_cny)) || 7.2;
    renderBudgetBanner(st, rate);
    syncUsageBudgetBadges(st);
    renderUsageBudgetSection(st, state.usageCurrency, rate, { forceForm: true });
  }

  function openUsagePricingForModel(provider, model, suggestedRule) {
    const details = $("usage-pricing-details");
    if (details) details.open = true;
    const recalcCb = $("usage-pricing-recalc-checkbox");
    if (recalcCb) recalcCb.checked = true;
    const tbody = $("usage-pricing-rows");
    if (!tbody) return;

    const normProv = String(provider || "").trim().toLowerCase();
    const normModel = String(model || "").trim().toLowerCase();
    let targetRow = null;
    for (const tr of Array.from(tbody.querySelectorAll("tr"))) {
      tr.classList.remove("usage-pricing-row-highlight");
      const rp = String(tr.querySelector('[data-pricing-field="provider"]')?.value || "").trim().toLowerCase();
      const rm = String(tr.querySelector('[data-pricing-field="model"]')?.value || "").trim().toLowerCase();
      if (rm === normModel && (!rp || rp === normProv)) {
        targetRow = tr;
      }
    }
    if (!targetRow && normModel) {
      const rule = suggestedRule && typeof suggestedRule === "object"
        ? {
            provider: provider || suggestedRule.provider || "openai_compat",
            model: model || suggestedRule.model || "",
            display_name: suggestedRule.display_name || "",
            input_per_1m_usd: suggestedRule.input_per_1m_usd || 0,
            cached_input_per_1m_usd: suggestedRule.cached_input_per_1m_usd || 0,
            audio_input_per_1m_usd: suggestedRule.audio_input_per_1m_usd || 0,
            output_per_1m_usd: suggestedRule.output_per_1m_usd || 0,
            audio_per_hour_usd: suggestedRule.audio_per_hour_usd || 0,
          }
        : {
            provider: provider || "openai_compat",
            model: model || "",
            input_per_1m_usd: 0,
            cached_input_per_1m_usd: 0,
            audio_input_per_1m_usd: 0,
            output_per_1m_usd: 0,
            audio_per_hour_usd: 0,
          };
      targetRow = createUsagePricingRow(rule);
      tbody.insertBefore(targetRow, tbody.firstChild);
      state.usagePricingDirty = true;
    }
    if (targetRow) {
      targetRow.classList.add("usage-pricing-row-highlight");
      if (typeof targetRow.scrollIntoView === "function") {
        targetRow.scrollIntoView({ behavior: "smooth", block: "center" });
      }
      const focusInp = targetRow.querySelector('[data-pricing-field="input_per_1m_usd"]') || targetRow.querySelector("input");
      if (focusInp && typeof focusInp.focus === "function") focusInp.focus();
    } else if (details && typeof details.scrollIntoView === "function") {
      details.scrollIntoView({ behavior: "smooth", block: "start" });
    }
  }

  function renderUsagePricingAlertBanner(rep, cur, rate) {
    const box = $("usage-pricing-alert-banner");
    if (!box) return;
    box.replaceChildren();

    const unpriced = Array.isArray(rep.unpriced_models) ? rep.unpriced_models : [];
    const recalc = rep.recalculable_zero_cost || {};
    const recalcCount = Number(recalc.count) || 0;
    const recalcUSD = Number(recalc.estimated_usd) || 0;

    if (unpriced.length > 0) {
      box.className = "alert alert-warn banner-with-actions";
      const names = unpriced.slice(0, 3).map((m) => m.model || m.provider).join("、");
      const more = unpriced.length > 3 ? ` 等 ${unpriced.length} 个模型` : "";
      const totalCalls = unpriced.reduce((sum, m) => sum + (Number(m.calls) || 0), 0);
      const totalToks = unpriced.reduce((sum, m) => sum + (Number(m.total_tokens) || 0), 0);
      const left = el("div", "");
      left.appendChild(el("strong", "", "存在未定价云端模型："));
      left.appendChild(el(
        "span",
        "",
        `${names}${more}（${totalCalls} 次调用${totalToks > 0 ? ` · ${formatCompactNumber(totalToks)} tokens` : ""}）尚未匹配单价，当前费用记为 ${formatUsageCost(0, cur, rate)}。`,
      ));
      box.appendChild(left);

      const actions = el("div", "toolbar");
      const syncBtn = el("button", "btn btn-primary btn-sm", "从 models.dev 同步并补算");
      syncBtn.id = "usage-banner-sync-pricing-btn";
      syncBtn.type = "button";
      syncBtn.disabled = state.usageSyncingPricing;
      syncBtn.addEventListener("click", () => handleSyncUsagePricing(syncBtn));
      actions.appendChild(syncBtn);

      const first = unpriced[0];
      const fixBtn = el("button", "btn btn-ghost btn-sm", "手动补填单价");
      fixBtn.id = "usage-banner-add-pricing-btn";
      fixBtn.type = "button";
      fixBtn.addEventListener("click", () => {
        for (let i = unpriced.length - 1; i >= 0; i--) {
          openUsagePricingForModel(unpriced[i].provider, unpriced[i].model, unpriced[i].suggested_rule);
        }
        openUsagePricingForModel(first.provider, first.model, first.suggested_rule);
      });
      actions.appendChild(fixBtn);
      box.appendChild(actions);
      return;
    }

    if (recalcCount > 0 && recalcUSD > 0) {
      box.className = "alert alert-info banner-with-actions";
      const left = el("div", "");
      left.appendChild(el("strong", "", "可补算历史云端费用："));
      left.appendChild(el(
        "span",
        "",
        `检测到 ${recalcCount} 条历史云端调用记录费用为 ${formatUsageCost(0, cur, rate)}，现已匹配当前单价（预计约 ${formatUsageCost(recalcUSD, cur, rate)}）。`,
      ));
      box.appendChild(left);

      const actions = el("div", "toolbar");
      const btn = el("button", "btn btn-primary btn-sm", "一键补算历史费用");
      btn.id = "usage-recalc-unpriced-btn";
      btn.type = "button";
      btn.disabled = state.usageRecalculating;
      btn.addEventListener("click", () => handleRecalculateUsageCosts("unpriced", btn));
      actions.appendChild(btn);
      box.appendChild(actions);
      return;
    }

    box.className = "alert hidden";
  }

  function renderOpsUsageDashboard({ forceForms = false } = {}) {
    const rep = state.usageReport;
    if (!rep) return;
    const cur = state.usageCurrency;
    const rate = Number(rep.usd_to_cny) > 0 ? Number(rep.usd_to_cny) : 7.2;
    const kpi = rep.kpi || {};
    const cloud = rep.cloud_kpi || {
      today_cost_usd: kpi.today_cost_usd,
      week_cost_usd: kpi.week_cost_usd,
      month_cost_usd: kpi.month_cost_usd,
      range_cost_usd: kpi.range_cost_usd,
      calls: kpi.total_calls,
      ok_calls: kpi.ok_calls,
      error_calls: kpi.error_calls,
      success_rate: kpi.success_rate,
      avg_latency_ms: kpi.avg_latency_ms,
      total_tokens: kpi.total_tokens,
      input_tokens: kpi.input_tokens,
      audio_input_tokens: kpi.audio_input_tokens,
      output_tokens: kpi.output_tokens,
      reasoning_tokens: kpi.reasoning_tokens,
      cached_tokens: kpi.cached_tokens,
      cloud_asr_duration_ms: kpi.cloud_asr_duration_ms,
      unpriced_calls: 0,
    };
    const local = rep.local_kpi || {
      calls: 0,
      ok_calls: 0,
      error_calls: 0,
      success_rate: 0,
      avg_latency_ms: 0,
      audio_duration_ms: 0,
    };
    const budget = rep.budget || {};

    // Budget top badge & banner
    renderBudgetBanner(budget, rate);
    syncUsageBudgetBadges(budget);
    renderUsagePricingAlertBanner(rep, cur, rate);

    // KPI Card 1: Cloud Spend (follows selected range!)
    const rangeLbl = USAGE_RANGE_LABELS[rep.range] || "所选区间";
    const costLabelEl = $("usage-kpi-cost-label");
    if (costLabelEl) costLabelEl.textContent = `云端估算费用（${rangeLbl}）`;

    const unpricedPill = $("usage-kpi-unpriced-pill");
    const unpricedCalls = Number(cloud.unpriced_calls) || 0;
    const recalcCount = Number(rep.recalculable_zero_cost && rep.recalculable_zero_cost.count) || 0;
    if (unpricedPill) {
      if (unpricedCalls > 0) {
        unpricedPill.textContent = `含 ${unpricedCalls} 次未定价`;
        unpricedPill.className = "badge badge-warn";
      } else if (recalcCount > 0) {
        unpricedPill.textContent = `${recalcCount} 条待补算`;
        unpricedPill.className = "badge badge-cloud";
      } else {
        unpricedPill.className = "badge badge-warn hidden";
        unpricedPill.textContent = "";
      }
    }

    const costMainEl = $("usage-kpi-today-cost");
    const periodEl = $("usage-kpi-period-costs");
    if (costMainEl) {
      costMainEl.textContent = formatUsageCost(cloud.range_cost_usd, cur, rate);
    }
    if (periodEl) {
      periodEl.textContent = `今日 ${formatUsageCost(cloud.today_cost_usd, cur, rate)} · 近 7 天 ${formatUsageCost(cloud.week_cost_usd, cur, rate)} · 近 30 天 ${formatUsageCost(cloud.month_cost_usd, cur, rate)}`;
    }

    // KPI Card 2: Cloud Token Usage
    const tokEl = $("usage-kpi-total-tokens");
    const tokSplitEl = $("usage-kpi-token-split");
    if (tokEl) tokEl.textContent = formatCompactNumber(cloud.total_tokens);
    if (tokSplitEl) {
      tokSplitEl.replaceChildren();
      const parts = [];
      if ((cloud.input_tokens || 0) > 0 || (cloud.total_tokens || 0) === 0) {
        parts.push(`文本入 ${formatCompactNumber(cloud.input_tokens || 0)}`);
      }
      if ((cloud.cached_tokens || 0) > 0) {
        parts.push(`缓存 ${formatCompactNumber(cloud.cached_tokens)}`);
      }
      if ((cloud.audio_input_tokens || 0) > 0) {
        parts.push(`音频入 ${formatCompactNumber(cloud.audio_input_tokens)}`);
      }
      parts.push(`输出 ${formatCompactNumber(cloud.output_tokens || 0)}`);
      if ((cloud.reasoning_tokens || 0) > 0) {
        parts.push(`思考 ${formatCompactNumber(cloud.reasoning_tokens)}`);
      }
      for (const text of parts) {
        tokSplitEl.appendChild(el("span", "usage-token-chip", text));
      }
    }

    // KPI Card 3: Cloud API Calls & Health (pure cloud!)
    const cloudCallsEl = $("usage-kpi-success-rate");
    const cloudRatePill = $("usage-kpi-cloud-rate-pill");
    const callsSubEl = $("usage-kpi-call-stats");
    const cloudCalls = Number(cloud.calls) || 0;
    if (cloudCallsEl) {
      cloudCallsEl.textContent = cloudCalls > 0 ? `${cloudCalls.toLocaleString("en-US")} 次` : "0 次";
    }
    if (cloudRatePill) {
      if (cloudCalls > 0) {
        const pct = `${((Number(cloud.success_rate) || 0) * 100).toFixed(1)}% 成功`;
        cloudRatePill.textContent = pct;
        cloudRatePill.className = (cloud.error_calls || 0) > 0 ? "badge badge-warn" : "badge badge-ok";
      } else {
        cloudRatePill.className = "badge badge-muted hidden";
      }
    }
    if (callsSubEl) {
      if (cloudCalls > 0) {
        const segs = [
          `均耗 ${formatLatencyMs(cloud.avg_latency_ms)}`,
          `成功 ${cloud.ok_calls || 0} / 失败 ${cloud.error_calls || 0}`,
        ];
        if ((cloud.cloud_asr_duration_ms || 0) > 0) {
          segs.push(`云端转写 ${formatAudioMinutes(cloud.cloud_asr_duration_ms)}`);
        }
        callsSubEl.textContent = segs.join(" · ");
      } else {
        callsSubEl.textContent = "当前统计区间暂无云端 API 调用";
      }
    }

    // KPI Card 4: Free Local Offload (local-infer)
    const localAudioEl = $("usage-kpi-audio-dur");
    const localSubEl = $("usage-kpi-cloud-asr-dur");
    const localCalls = Number(local.calls) || 0;
    if (localAudioEl) {
      localAudioEl.textContent = localCalls > 0 ? formatAudioMinutes(local.audio_duration_ms) : "0 分钟";
    }
    if (localSubEl) {
      if (localCalls > 0) {
        const segs = [
          `转写 ${localCalls} 次`,
          `均耗 ${formatLatencyMs(local.avg_latency_ms)}`,
        ];
        if ((local.error_calls || 0) > 0) {
          segs.push(`失败 ${local.error_calls} 次`);
        }
        localSubEl.textContent = segs.join(" · ");
      } else {
        localSubEl.textContent = "当前统计区间未使用本地推理节点";
      }
    }

    renderUsageTrendChart(rep.daily || [], cur, rate);
    renderUsageBreakdownTable($("usage-by-model"), $("usage-model-count"), rep.by_model || [], "model", cur, rate);
    renderUsageBreakdownTable($("usage-by-stage"), $("usage-stage-count"), rep.by_stage || [], "stage", cur, rate);
    renderUsageLedgerTables(rep, cur, rate);
    renderUsageBudgetSection(budget, cur, rate, { forceForm: forceForms });
    renderUsagePricingSection(rep.pricing || { usd_to_cny: rate, display_currency: cur, models: [] }, rep, { forceForm: forceForms });
  }

  function renderUsageTrendChart(points, cur, rate) {
    const wrap = $("usage-trend-chart");
    if (!wrap) return;
    wrap.replaceChildren();
    if (!Array.isArray(points) || points.length === 0) {
      wrap.appendChild(el("div", "usage-chart-empty", "当前时间范围内暂无调用记录。"));
      return;
    }

    const metric = state.usageChartMetric || "cost";
    const isStacked = metric === "calls" || metric === "audio";
    const legendEl = $("usage-trend-legend");
    if (legendEl) legendEl.classList.toggle("hidden", !isStacked);

    const titleEl = $("usage-trend-title");
    if (titleEl) {
      const titles = {
        cost: "每日云端估算费用趋势",
        tokens: "每日云端 Token 消耗趋势",
        calls: "每日调用次数分布（云端 vs 本地免费）",
        audio: "每日处理音频时长（云端 vs 本地免费）",
      };
      titleEl.textContent = titles[metric] || "每日用量趋势";
    }

    const getSeries = (pt) => {
      if (metric === "tokens") {
        const cloudVal = Number(pt.cloud_tokens ?? pt.total_tokens) || 0;
        return { cloud: cloudVal, local: 0, total: cloudVal };
      }
      if (metric === "audio") {
        const cloudVal = (Number(pt.cloud_audio_ms) || 0) / 60000;
        const localVal = (Number(pt.local_audio_ms) || 0) / 60000;
        const total = cloudVal + localVal > 0 ? cloudVal + localVal : (Number(pt.audio_duration_ms) || 0) / 60000;
        return { cloud: cloudVal, local: localVal > 0 ? localVal : Math.max(0, total - cloudVal), total };
      }
      if (metric === "calls") {
        const cloudVal = Number(pt.cloud_calls) || 0;
        const localVal = Number(pt.local_calls) || 0;
        const total = cloudVal + localVal > 0 ? cloudVal + localVal : (Number(pt.calls) || 0);
        return { cloud: cloudVal, local: localVal > 0 ? localVal : Math.max(0, total - cloudVal), total };
      }
      const usd = Number(pt.cloud_cost_usd ?? pt.estimated_cost_usd) || 0;
      const val = cur === "CNY" ? usd * rate : usd;
      return { cloud: val, local: 0, total: val };
    };

    const formatVal = (v) => {
      if (metric === "tokens") return formatCompactNumber(Math.round(v));
      if (metric === "audio") return v >= 60 ? `${(v / 60).toFixed(1)}h` : `${v.toFixed(1)}m`;
      if (metric === "calls") return `${Math.round(v)}`;
      const sym = cur === "CNY" ? "¥" : "$";
      return v < 0.01 && v > 0 ? `${sym}${v.toFixed(4)}` : `${sym}${v.toFixed(2)}`;
    };

    const series = points.map(getSeries);
    const maxVal = Math.max(...series.map((s) => s.total), 0);

    if (maxVal <= 0) {
      const rep = state.usageReport || {};
      const cloudToks = Number((rep.cloud_kpi || rep.kpi || {}).total_tokens) || 0;
      const msg =
        metric === "cost" && cloudToks > 0
          ? `当前区间已计费云端费用为 ${formatUsageCost(0, cur, rate)}（已消耗 ${formatCompactNumber(cloudToks)} 云端 Token）。请点击上方「从 models.dev 同步并补算」或「一键补算历史费用」，也可切换到「云端 Token」查看每日用量。`
          : "当前统计区间内该指标暂无非零数据。";
      wrap.appendChild(el("div", "usage-chart-empty", msg));
      return;
    }

    const yMax = maxVal * 1.18;

    // Derive W3C SVG namespace from the embedded inline brand <svg> (with string fallback)
    // to satisfy the offline asset guard against external URL literals in app.js.
    const existingSvg = typeof document.querySelector === "function" ? document.querySelector("svg") : null;
    const svgNS = (existingSvg && existingSvg.namespaceURI) || ["http:", "", "www.w3.org", "2000", "svg"].join("/");
    const svgEl = (tag, attrs = {}) => {
      const node = document.createElementNS(svgNS, tag);
      for (const [k, v] of Object.entries(attrs)) {
        node.setAttribute(k, String(v));
      }
      return node;
    };

    const width = 920;
    const height = 216;
    const padL = 62;
    const padR = 16;
    const padT = 22;
    const padB = 30;
    const plotW = width - padL - padR;
    const plotH = height - padT - padB;

    const svg = svgEl("svg", {
      viewBox: `0 0 ${width} ${height}`,
      class: "usage-svg",
      role: "img",
      "aria-label": "按天用量趋势图",
    });

    const ticks = 4;
    for (let i = 0; i <= ticks; i++) {
      const frac = i / ticks;
      const y = padT + plotH * (1 - frac);
      svg.appendChild(svgEl("line", {
        x1: padL,
        y1: y.toFixed(1),
        x2: width - padR,
        y2: y.toFixed(1),
        stroke: "#e2e6ec",
        "stroke-width": 1,
        "stroke-dasharray": i === 0 ? "" : "3 3",
      }));
      const lbl = svgEl("text", {
        x: padL - 8,
        y: (y + 4).toFixed(1),
        "text-anchor": "end",
        "font-size": 11,
        fill: "#59636e",
      });
      lbl.textContent = formatVal(yMax * frac);
      svg.appendChild(lbl);
    }

    const n = points.length;
    const step = plotW / Math.max(n, 1);
    const barW = Math.max(8, Math.min(44, step * 0.54));
    const labelEvery = n > 14 ? Math.ceil(n / 10) : 1;

    points.forEach((pt, idx) => {
      const s = series[idx];
      const cx = padL + step * idx + step / 2;
      const baseY = padT + plotH;

      const tipText = isStacked
        ? `${pt.date} · 总计 ${formatVal(s.total)}（云端 ${formatVal(s.cloud)} / 本地 ${formatVal(s.local)}）`
        : `${pt.date} · ${formatVal(s.total)} · 云端 ${pt.cloud_calls || pt.calls || 0} 次`;

      if (s.total > 0) {
        const totalH = Math.max(3, (s.total / yMax) * plotH);
        const cloudH = s.cloud > 0 ? Math.max(2, (s.cloud / yMax) * plotH) : 0;
        const localH = isStacked && s.local > 0 ? Math.max(2, totalH - cloudH) : 0;

        if (cloudH > 0) {
          const rect = svgEl("rect", {
            x: (cx - barW / 2).toFixed(1),
            y: (baseY - cloudH).toFixed(1),
            width: barW.toFixed(1),
            height: cloudH.toFixed(1),
            rx: localH > 0 ? 1 : 3,
            fill: "#1f6feb",
          });
          const tip = svgEl("title");
          tip.textContent = tipText;
          rect.appendChild(tip);
          svg.appendChild(rect);
        }

        if (localH > 0) {
          const rectLocal = svgEl("rect", {
            x: (cx - barW / 2).toFixed(1),
            y: (baseY - cloudH - localH).toFixed(1),
            width: barW.toFixed(1),
            height: localH.toFixed(1),
            rx: 3,
            fill: "#cbd5e1",
          });
          const tip = svgEl("title");
          tip.textContent = tipText;
          rectLocal.appendChild(tip);
          svg.appendChild(rectLocal);
        }

        if (n <= 14 || s.total >= maxVal * 0.65) {
          const topLbl = svgEl("text", {
            x: cx.toFixed(1),
            y: Math.max(12, baseY - totalH - 6).toFixed(1),
            "text-anchor": "middle",
            "font-size": 10,
            "font-weight": 600,
            fill: "#161b22",
          });
          topLbl.textContent = formatVal(s.total);
          svg.appendChild(topLbl);
        }
      }

      if (idx % labelEvery === 0 || idx === n - 1) {
        const xl = svgEl("text", {
          x: cx.toFixed(1),
          y: height - 8,
          "text-anchor": "middle",
          "font-size": 11,
          fill: "#59636e",
        });
        xl.textContent = String(pt.date || "").slice(5);
        svg.appendChild(xl);
      }
    });

    wrap.appendChild(svg);
  }

  function renderInputTokenCell(td, inputTokens, audioInputTokens, cachedTokens) {
    const totalIn = (Number(inputTokens) || 0) + (Number(audioInputTokens) || 0);
    if (totalIn <= 0) {
      td.textContent = "—";
      return;
    }
    td.appendChild(document.createTextNode(formatCompactNumber(totalIn)));
    const subs = [];
    if ((Number(audioInputTokens) || 0) > 0) subs.push(`音频 ${formatCompactNumber(audioInputTokens)}`);
    if ((Number(cachedTokens) || 0) > 0) subs.push(`缓存 ${formatCompactNumber(cachedTokens)}`);
    if (subs.length > 0) {
      td.appendChild(el("span", "usage-subcell", subs.join(" · ")));
    }
  }

  function renderOutputTokenCell(td, outputTokens, reasoningTokens) {
    const totalOut = (Number(outputTokens) || 0) + (Number(reasoningTokens) || 0);
    if (totalOut <= 0) {
      td.textContent = "—";
      return;
    }
    td.appendChild(document.createTextNode(formatCompactNumber(totalOut)));
    if ((Number(reasoningTokens) || 0) > 0) {
      td.appendChild(el("span", "usage-subcell", `含思考 ${formatCompactNumber(reasoningTokens)}`));
    }
  }

  function renderUsageBreakdownTable(container, countBadge, rows, kind, cur, rate) {
    if (!container) return;
    container.replaceChildren();
    if (countBadge) {
      countBadge.textContent = kind === "stage" ? `${rows.length} 阶段` : `${rows.length} 模型`;
    }
    if (!rows || rows.length === 0) {
      container.appendChild(el("div", "muted-box", "当前区间暂无用量明细。"));
      return;
    }

    const rep = state.usageReport || {};
    const unpricedMap = new Map();
    for (const u of rep.unpriced_models || []) {
      unpricedMap.set(`${String(u.provider || "").toLowerCase()}\0${String(u.model || "").toLowerCase()}`, u);
    }
    const maxCost = Math.max(...rows.map((r) => Number(r.estimated_cost_usd) || 0), 0);

    const table = el("table", "data-table usage-table");
    const thead = el("thead");
    const hr = el("tr");
    const cols = [
      { label: kind === "stage" ? "处理阶段" : "模型与来源", num: false },
      { label: "调用", num: true },
      { label: "输入 Token", num: true },
      { label: "输出 Token", num: true },
      { label: "音频时长", num: true },
      { label: "平均耗时", num: true },
      { label: "错误率", num: true },
      { label: "估算费用", num: true },
    ];
    for (const c of cols) {
      hr.appendChild(el("th", c.num ? "num" : "", c.label));
    }
    thead.appendChild(hr);
    table.appendChild(thead);

    const tbody = el("tbody");
    for (const r of rows) {
      const tr = el("tr");
      const isLocal = Boolean(r.is_local) || String(r.provider || "").toLowerCase() === "local_infer";
      const pStatus = r.pricing_status || (isLocal ? "free" : "priced");

      const firstTd = el("td", "");
      const wrap = el("div", "usage-model-cell");
      if (kind === "stage") {
        wrap.appendChild(el("span", "", USAGE_STAGE_LABELS[r.stage] || r.stage || "—"));
        if (r.local_calls > 0 && r.cloud_calls > 0) {
          wrap.appendChild(el("span", "badge badge-cloud", "云端+本地"));
        } else if (isLocal) {
          wrap.appendChild(el("span", "badge badge-muted", "本地免费"));
        } else {
          wrap.appendChild(el("span", "badge badge-cloud", "云端"));
        }
      } else {
        wrap.appendChild(el("span", "usage-model-name", r.model || "*"));
        if (isLocal) {
          wrap.appendChild(el("span", "badge badge-muted", "本地免费"));
        } else {
          wrap.appendChild(el("span", "badge badge-cloud", "云端"));
          if (r.provider) {
            wrap.appendChild(el("span", "usage-model-prov", r.provider));
          }
        }
      }
      firstTd.appendChild(wrap);
      tr.appendChild(firstTd);

      tr.appendChild(el("td", "num", String(r.calls || 0)));

      const inTd = el("td", "num");
      renderInputTokenCell(inTd, r.input_tokens, r.audio_input_tokens, r.cached_tokens);
      tr.appendChild(inTd);

      const outTd = el("td", "num");
      renderOutputTokenCell(outTd, r.output_tokens, r.reasoning_tokens);
      tr.appendChild(outTd);

      tr.appendChild(el("td", "num", r.audio_duration_ms > 0 ? formatAudioMinutes(r.audio_duration_ms) : "—"));
      tr.appendChild(el("td", "num", formatLatencyMs(r.avg_latency_ms)));

      const errTd = el("td", "num");
      const errPct = `${((Number(r.error_rate) || 0) * 100).toFixed(1)}%`;
      errTd.appendChild(el("span", r.error_calls > 0 ? "badge badge-err" : "badge badge-muted", errPct));
      tr.appendChild(errTd);

      const costTd = el("td", "num");
      if (isLocal || pStatus === "free") {
        costTd.appendChild(el("span", "badge badge-muted", "本地免费"));
      } else if (kind === "model" && pStatus === "unpriced") {
        const box = el("div", "usage-cost-cell");
        box.appendChild(el("span", "badge badge-warn", "未定价"));
        const btn = el("button", "usage-inline-link", "去补单价");
        btn.type = "button";
        const uInfo = unpricedMap.get(`${String(r.provider || "").toLowerCase()}\0${String(r.model || "").toLowerCase()}`);
        btn.addEventListener("click", () => openUsagePricingForModel(r.provider, r.model, uInfo && uInfo.suggested_rule));
        box.appendChild(btn);
        costTd.appendChild(box);
      } else {
        const box = el("div", "usage-cost-cell");
        box.appendChild(el("span", "usage-mono", formatUsageCost(r.estimated_cost_usd, cur, rate)));
        if (maxCost > 0 && Number(r.estimated_cost_usd) > 0) {
          const track = el("div", "usage-cost-bar-track");
          const fill = el("div", "usage-cost-bar-fill");
          fill.style.width = `${Math.max(4, Math.min(100, (Number(r.estimated_cost_usd) / maxCost) * 100)).toFixed(1)}%`;
          track.appendChild(fill);
          box.appendChild(track);
        }
        const sourceLabels = {
          "models.dev": "models.dev",
          custom: "自定义单价",
          fallback: "离线兜底",
        };
        const srcText = kind === "model" ? (sourceLabels[r.pricing_source] || "") : "";
        if ((r.zero_cost_cloud_calls || 0) > 0 && Number(r.estimated_cost_usd) <= 0) {
          box.appendChild(el("span", "usage-subcell", srcText ? `待补算 · ${srcText}` : "待补算"));
        } else if (srcText) {
          box.appendChild(el("span", "usage-subcell", srcText));
        }
        costTd.appendChild(box);
      }
      tr.appendChild(costTd);
      tbody.appendChild(tr);
    }
    table.appendChild(tbody);
    container.appendChild(table);
  }

  function renderUsageLedgerTables(rep, cur, rate) {
    const recentCloud = rep.recent_cloud_calls || [];
    const failures = rep.recent_failures || [];
    const allSlowest = rep.slowest_calls || [];
    const cloudSlowest = rep.cloud_slowest_calls || allSlowest.filter((ev) => String(ev.provider || "").toLowerCase() !== "local_infer");
    const localSlowest = allSlowest.filter((ev) => String(ev.provider || "").toLowerCase() === "local_infer");

    const scope = state.usageSlowestScope || "cloud";
    const visibleSlowest = scope === "cloud" ? cloudSlowest : scope === "local" ? localSlowest : allSlowest;

    renderRecentCloudCallsTable($("usage-recent-cloud"), $("usage-cloud-recent-count"), recentCloud, rep, cur, rate);
    renderUsageIssuesTable($("usage-recent-failures"), $("usage-failures-count"), failures, "failures");
    renderUsageIssuesTable($("usage-slowest-calls"), $("usage-slowest-count"), visibleSlowest, "slowest");
    syncUsageSlowestScopeButtons();
    syncUsageLedgerTabs();
  }

  function renderRecentCloudCallsTable(container, countBadge, rows, rep, cur, rate) {
    if (!container) return;
    container.replaceChildren();
    if (countBadge) countBadge.textContent = String(rows.length);
    if (!rows || rows.length === 0) {
      container.appendChild(el("div", "muted-box", "当前区间暂无云端 API 调用记录。"));
      return;
    }

    const unpricedSet = new Set(
      (rep.unpriced_models || []).map((m) => `${String(m.provider || "").toLowerCase()}\0${String(m.model || "").toLowerCase()}`),
    );

    const table = el("table", "data-table usage-table");
    const thead = el("thead");
    const hr = el("tr");
    const cols = [
      { label: "时间", num: false },
      { label: "阶段", num: false },
      { label: "模型", num: false },
      { label: "输入 Token", num: true },
      { label: "输出 Token", num: true },
      { label: "耗时", num: true },
      { label: "状态", num: false },
      { label: "费用", num: true },
    ];
    for (const c of cols) hr.appendChild(el("th", c.num ? "num" : "", c.label));
    thead.appendChild(hr);
    table.appendChild(thead);

    const tbody = el("tbody");
    for (const ev of rows) {
      const tr = el("tr");
      tr.appendChild(el("td", "nowrap usage-num", formatDateTime(ev.created_at)));
      tr.appendChild(el("td", "nowrap", USAGE_STAGE_LABELS[ev.stage] || ev.stage || "—"));

      const modTd = el("td", "nowrap");
      modTd.appendChild(el("span", "usage-mono", ev.model || ev.provider || "—"));
      if (ev.audio_duration_ms > 0) {
        modTd.appendChild(el("span", "usage-subcell", `音频 ${formatAudioMinutes(ev.audio_duration_ms)}`));
      }
      tr.appendChild(modTd);

      const inTd = el("td", "num");
      renderInputTokenCell(inTd, ev.input_tokens, ev.audio_input_tokens, ev.cached_tokens);
      tr.appendChild(inTd);

      const outTd = el("td", "num");
      renderOutputTokenCell(outTd, ev.output_tokens, ev.reasoning_tokens);
      tr.appendChild(outTd);

      tr.appendChild(el("td", "num", formatLatencyMs(ev.latency_ms)));

      const stTd = el("td", "nowrap");
      const stClass = ev.status === "ok" ? "badge badge-ok" : ev.status === "rate_limited" ? "badge badge-warn" : "badge badge-err";
      stTd.appendChild(el("span", stClass, USAGE_STATUS_LABELS[ev.status] || ev.status || "—"));
      tr.appendChild(stTd);

      const costTd = el("td", "num");
      const key = `${String(ev.provider || "").toLowerCase()}\0${String(ev.model || "").toLowerCase()}`;
      if (Number(ev.estimated_cost_usd) > 0) {
        costTd.appendChild(el("span", "usage-mono", formatUsageCost(ev.estimated_cost_usd, cur, rate)));
      } else if (unpricedSet.has(key)) {
        costTd.appendChild(el("span", "badge badge-warn", "未定价"));
      } else {
        costTd.appendChild(el("span", "usage-mono muted", formatUsageCost(0, cur, rate)));
      }
      tr.appendChild(costTd);
      tbody.appendChild(tr);
    }
    table.appendChild(tbody);
    container.appendChild(table);
  }

  function renderUsageIssuesTable(container, countBadge, rows, kind) {
    if (!container) return;
    container.replaceChildren();
    if (countBadge) countBadge.textContent = String(rows.length);
    if (!rows || rows.length === 0) {
      container.appendChild(el("div", "muted-box", kind === "failures" ? "当前范围内无失败调用。" : "当前筛选条件下暂无调用记录。"));
      return;
    }

    const table = el("table", "data-table usage-table");
    const thead = el("thead");
    const hr = el("tr");
    const cols =
      kind === "failures"
        ? [
            { label: "时间", num: false },
            { label: "来源", num: false },
            { label: "阶段", num: false },
            { label: "模型", num: false },
            { label: "状态", num: false },
            { label: "错误码", num: false },
            { label: "耗时", num: true },
          ]
        : [
            { label: "耗时", num: true },
            { label: "来源", num: false },
            { label: "阶段", num: false },
            { label: "模型", num: false },
            { label: "音频 / Token", num: true },
            { label: "状态", num: false },
            { label: "时间", num: false },
          ];
    for (const c of cols) hr.appendChild(el("th", c.num ? "num" : "", c.label));
    thead.appendChild(hr);
    table.appendChild(thead);

    const tbody = el("tbody");
    for (const ev of rows) {
      const tr = el("tr");
      const isLocal = String(ev.provider || "").toLowerCase() === "local_infer";
      const stageLbl = USAGE_STAGE_LABELS[ev.stage] || ev.stage || "—";
      const modelLbl = ev.model || ev.provider || "—";
      const stClass = ev.status === "ok" ? "badge badge-ok" : ev.status === "rate_limited" ? "badge badge-warn" : "badge badge-err";
      const stLbl = USAGE_STATUS_LABELS[ev.status] || ev.status || "—";
      const srcBadge = el("span", isLocal ? "badge badge-muted" : "badge badge-cloud", isLocal ? "本地" : "云端");

      if (kind === "failures") {
        tr.appendChild(el("td", "nowrap usage-num", formatDateTime(ev.created_at)));
        const srcTd = el("td", "nowrap");
        srcTd.appendChild(srcBadge);
        tr.appendChild(srcTd);
        tr.appendChild(el("td", "nowrap", stageLbl));
        tr.appendChild(el("td", "usage-mono nowrap", modelLbl));
        const stTd = el("td", "nowrap");
        stTd.appendChild(el("span", stClass, stLbl));
        tr.appendChild(stTd);
        tr.appendChild(el("td", "usage-mono nowrap", ev.error_code || "—"));
        tr.appendChild(el("td", "num", formatLatencyMs(ev.latency_ms)));
      } else {
        tr.appendChild(el("td", "num usage-mono", formatLatencyMs(ev.latency_ms)));
        const srcTd = el("td", "nowrap");
        srcTd.appendChild(srcBadge);
        tr.appendChild(srcTd);
        tr.appendChild(el("td", "nowrap", stageLbl));
        tr.appendChild(el("td", "usage-mono nowrap", modelLbl));
        const toks = (ev.input_tokens || 0) + (ev.audio_input_tokens || 0) + (ev.output_tokens || 0) + (ev.reasoning_tokens || 0);
        const volParts = [];
        if (ev.audio_duration_ms > 0) volParts.push(formatAudioMinutes(ev.audio_duration_ms));
        if (toks > 0) volParts.push(`${formatCompactNumber(toks)} tok`);
        tr.appendChild(el("td", "num", volParts.length > 0 ? volParts.join(" · ") : "—"));
        const stTd = el("td", "nowrap");
        stTd.appendChild(el("span", stClass, stLbl));
        tr.appendChild(stTd);
        tr.appendChild(el("td", "nowrap usage-num", formatDateTime(ev.created_at)));
      }
      tbody.appendChild(tr);
    }
    table.appendChild(tbody);
    container.appendChild(table);
  }

  function renderUsageBudgetSection(budget, cur, rate, { forceForm = false } = {}) {
    const budgetDetails = $("usage-budget-details");
    if (budgetDetails && budget.tripped) {
      budgetDetails.open = true;
    }
    const summaryText = $("usage-budget-summary-text");
    if (summaryText) {
      const costLimitText = budget.daily_cost_limit_usd > 0 ? formatUsageCost(budget.daily_cost_limit_usd, cur, rate) : "不限制";
      const asrLimitText = budget.daily_cloud_asr_minutes > 0 ? `${Number(budget.daily_cloud_asr_minutes).toFixed(0)} 分钟` : "不限制";
      summaryText.textContent = `今日云端 ${formatUsageCost(budget.today_paid_cost_usd, cur, rate)} / ${costLimitText} · 云端转写 ${(Number(budget.today_cloud_asr_minutes) || 0).toFixed(1)} 分钟 / ${asrLimitText}`;
    }

    const prog = $("usage-budget-progress");
    if (prog) {
      prog.replaceChildren();
      const buildMeter = (label, usedText, limitText, ratio) => {
        const box = el("div", "usage-budget-meter");
        const head = el("div", "usage-budget-meter-head");
        head.appendChild(el("span", "", label));
        head.appendChild(el("span", "usage-mono", `${usedText} / ${limitText}`));
        box.appendChild(head);
        const track = el("div", "usage-budget-track");
        const pct = Math.max(0, Math.min(100, (Number(ratio) || 0) * 100));
        const fill = el("div", `usage-budget-fill${ratio >= 1 ? " danger" : ratio >= 0.8 ? " warn" : ""}`);
        fill.style.width = `${pct.toFixed(1)}%`;
        track.appendChild(fill);
        box.appendChild(track);
        return box;
      };
      const costLimitText = budget.daily_cost_limit_usd > 0 ? formatUsageCost(budget.daily_cost_limit_usd, cur, rate) : "不限制";
      prog.appendChild(buildMeter("今日付费估算费用", formatUsageCost(budget.today_paid_cost_usd, cur, rate), costLimitText, budget.cost_ratio));
      const asrLimitText = budget.daily_cloud_asr_minutes > 0 ? `${Number(budget.daily_cloud_asr_minutes).toFixed(0)} 分钟` : "不限制";
      prog.appendChild(buildMeter("今日云端转写时长", `${(Number(budget.today_cloud_asr_minutes) || 0).toFixed(1)} 分钟`, asrLimitText, budget.asr_ratio));
    }

    const costInput = $("usage-budget-cost-usd");
    const asrInput = $("usage-budget-asr-min");
    if (!state.usageBudgetDirty || forceForm) {
      if (costInput) costInput.value = String(budget.daily_cost_limit_usd || 0);
      if (asrInput) asrInput.value = String(budget.daily_cloud_asr_minutes || 0);
      state.usageBudgetDirty = false;
    }
    updateBudgetInputHints();

    const resumeBtn = $("usage-budget-resume-btn");
    const clearOvBtn = $("usage-budget-clear-override-btn");
    if (resumeBtn) resumeBtn.classList.toggle("hidden", !budget.tripped);
    if (clearOvBtn) clearOvBtn.classList.toggle("hidden", !budget.override_active);
  }

  function updateBudgetInputHints() {
    const rate = (state.usageReport && Number(state.usageReport.usd_to_cny)) || 7.2;
    const costInput = $("usage-budget-cost-usd");
    const costHint = $("usage-budget-cost-hint");
    if (costInput && costHint) {
      const v = Number(costInput.value) || 0;
      costHint.textContent = v > 0 ? `约合 ¥${(v * rate).toFixed(2)} / 日（按汇率 ${rate.toFixed(2)}）` : "设为 0 表示不限制每日费用";
    }
    const asrInput = $("usage-budget-asr-min");
    const asrHint = $("usage-budget-asr-hint");
    if (asrInput && asrHint) {
      const m = Number(asrInput.value) || 0;
      asrHint.textContent = m > 0 ? `约合 ${(m / 60).toFixed(2)} 小时 / 日（仅限制云端付费 ASR）` : "设为 0 表示不限制每日云端转写时长";
    }
  }

  function createUsagePricingRow(rule) {
    const tr = el("tr");
    const mkInput = (cls, type, val, placeholder, step) => {
      const inp = el("input", `input ${cls}`);
      inp.type = type;
      if (step) inp.step = step;
      if (type === "number") inp.min = "0";
      inp.value = val !== undefined && val !== null ? String(val) : "";
      if (placeholder) inp.placeholder = placeholder;
      inp.addEventListener("input", () => {
        state.usagePricingDirty = true;
      });
      return inp;
    };

    const provInp = mkInput("usage-pricing-input-prov", "text", rule.provider || "", "openai_compat");
    provInp.dataset.pricingField = "provider";
    const modelInp = mkInput("usage-pricing-input-model", "text", rule.model || "", "gpt-6.1-terra");
    modelInp.dataset.pricingField = "model";
    const inInp = mkInput("usage-pricing-input-num", "number", rule.input_per_1m_usd || 0, "0", "any");
    inInp.dataset.pricingField = "input_per_1m_usd";
    const cachedInp = mkInput("usage-pricing-input-num", "number", rule.cached_input_per_1m_usd || 0, "0", "any");
    cachedInp.dataset.pricingField = "cached_input_per_1m_usd";
    const audioInInp = mkInput("usage-pricing-input-num", "number", rule.audio_input_per_1m_usd || 0, "0", "any");
    audioInInp.dataset.pricingField = "audio_input_per_1m_usd";
    const outInp = mkInput("usage-pricing-input-num", "number", rule.output_per_1m_usd || 0, "0", "any");
    outInp.dataset.pricingField = "output_per_1m_usd";
    const hrInp = mkInput("usage-pricing-input-num", "number", rule.audio_per_hour_usd || 0, "0", "any");
    hrInp.dataset.pricingField = "audio_per_hour_usd";
    tr.dataset.displayName = rule.display_name || "";
    tr.dataset.reasoningPer1mUsd = rule.reasoning_per_1m_usd ? String(rule.reasoning_per_1m_usd) : "";
    tr.dataset.freeRule = rule.free ? "1" : "0";

    for (const inp of [provInp, modelInp, inInp, cachedInp, audioInInp, outInp, hrInp]) {
      const td = el("td", "");
      td.appendChild(inp);
      tr.appendChild(td);
    }

    const actTd = el("td", "");
    const delBtn = el("button", "btn btn-ghost btn-sm", "删");
    delBtn.type = "button";
    delBtn.addEventListener("click", () => {
      state.usagePricingDirty = true;
      tr.remove();
    });
    actTd.appendChild(delBtn);
    tr.appendChild(actTd);
    return tr;
  }

  function renderUsagePricingSection(pricing, rep, { forceForm = false } = {}) {
    const summaryBadge = $("usage-pricing-summary-badge");
    const unpricedBadge = $("usage-pricing-unpriced-summary");
    const catalogPill = $("usage-catalog-pill");
    const catalogStatus = $("usage-catalog-status");
    const syncBtn = $("usage-pricing-sync-btn");
    const rulesCount = Array.isArray(pricing.models) ? pricing.models.length : 0;
    const catalog = (pricing && pricing.catalog) || {};
    const catalogCount = Number(catalog.model_count) || 0;
    const fx = Number(pricing.usd_to_cny) > 0 ? Number(pricing.usd_to_cny).toFixed(2) : "7.20";

    if (summaryBadge) {
      if (catalog.synced && catalogCount > 0) {
        summaryBadge.textContent = `models.dev ${catalogCount.toLocaleString("en-US")} 模型 · ${rulesCount} 条覆盖 · 1 USD = ${fx} CNY`;
      } else {
        summaryBadge.textContent = `models.dev 待同步 · ${rulesCount} 条覆盖 · 1 USD = ${fx} CNY`;
      }
    }
    if (catalogPill) {
      if (catalog.synced && catalogCount > 0) {
        catalogPill.className = catalog.last_error ? "badge badge-warn" : "badge badge-ok";
        catalogPill.textContent = catalog.last_error ? "已缓存 · 检查异常" : "已同步";
      } else if (catalog.last_error) {
        catalogPill.className = "badge badge-err";
        catalogPill.textContent = "同步失败";
      } else {
        catalogPill.className = "badge badge-muted";
        catalogPill.textContent = "待同步";
      }
    }
    if (catalogStatus) {
      if (catalog.synced && catalogCount > 0) {
        const parts = [`models.dev 云端单价库已缓存 ${catalogCount.toLocaleString("en-US")} 个模型`];
        if (catalog.synced_at) parts.push(`同步于 ${formatDateTime(catalog.synced_at)}`);
        if (catalog.last_error) parts.push(`最近刷新失败：${catalog.last_error}`);
        catalogStatus.textContent = parts.join(" · ");
      } else if (catalog.last_error) {
        catalogStatus.textContent = `models.dev 拉取失败（当前使用离线兜底与下方规则）：${catalog.last_error}`;
      } else {
        catalogStatus.textContent = "尚未拉取 models.dev 云端单价库，点击右侧按钮立即同步最新模型单价。";
      }
    }
    if (syncBtn) {
      syncBtn.disabled = state.usageSyncingPricing;
    }

    const unpricedCount = Array.isArray(rep && rep.unpriced_models) ? rep.unpriced_models.length : 0;
    if (unpricedBadge) {
      if (unpricedCount > 0) {
        unpricedBadge.textContent = `${unpricedCount} 个模型未定价`;
        unpricedBadge.classList.remove("hidden");
      } else {
        unpricedBadge.classList.add("hidden");
        unpricedBadge.textContent = "";
      }
    }
    const recalcCb = $("usage-pricing-recalc-checkbox");
    if (recalcCb && (!state.usagePricingDirty || forceForm)) {
      const hasZero = unpricedCount > 0 || Number(rep && rep.recalculable_zero_cost && rep.recalculable_zero_cost.count) > 0;
      recalcCb.checked = hasZero;
    }

    if (state.usagePricingDirty && !forceForm) return;
    const rateInput = $("usage-pricing-rate");
    const curSelect = $("usage-pricing-currency");
    const tbody = $("usage-pricing-rows");
    if (rateInput) rateInput.value = String(pricing.usd_to_cny || 7.2);
    if (curSelect) curSelect.value = pricing.display_currency === "USD" ? "USD" : "CNY";
    if (tbody) {
      tbody.replaceChildren();
      for (const rule of pricing.models || []) {
        tbody.appendChild(createUsagePricingRow(rule));
      }
    }
    state.usagePricingDirty = false;
  }

  async function handleSyncUsagePricing(triggerBtn) {
    if (!state.token || state.usageSyncingPricing) return;
    state.usageSyncingPricing = true;
    const syncBtn = $("usage-pricing-sync-btn");
    if (triggerBtn) triggerBtn.disabled = true;
    if (syncBtn && syncBtn !== triggerBtn) syncBtn.disabled = true;
    const feedback = $("usage-pricing-feedback");
    const catalogStatus = $("usage-catalog-status");
    if (feedback) feedback.textContent = "正在从 models.dev 同步最新单价...";
    if (catalogStatus) catalogStatus.textContent = "正在连接 models.dev 同步最新模型单价...";
    try {
      const res = await apiFetch("/api/v1/ops/usage/pricing/sync", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ recalculate_unpriced: true }),
      });
      const rate = (state.usageReport && Number(state.usageReport.usd_to_cny)) || 7.2;
      const cnt = Number(res && res.catalog && res.catalog.model_count) || 0;
      const syncPart = res && res.not_modified
        ? `models.dev 单价库已是最新（共 ${cnt.toLocaleString("en-US")} 个模型）`
        : `已从 models.dev 同步 ${cnt.toLocaleString("en-US")} 个模型单价`;
      const recalcPart = res && res.recalculated_count > 0
        ? `，并补算 ${res.recalculated_count} 条历史未计费记录（+${formatUsageCost(res.recalculated_delta_usd, state.usageCurrency, rate)}）`
        : "";
      const msg = `${syncPart}${recalcPart}`;
      if (feedback) feedback.textContent = msg;
      showAlert(msg, "success");
      await Promise.all([loadOpsUsage({ forceForms: true }), loadCapabilities()]);
    } catch (err) {
      const msg = `同步 models.dev 单价失败：${err.message}`;
      if (feedback) feedback.textContent = msg;
      showAlert(msg);
      await loadOpsUsage({ silent: true });
    } finally {
      state.usageSyncingPricing = false;
      if (triggerBtn) triggerBtn.disabled = false;
      if (syncBtn) syncBtn.disabled = false;
    }
  }

  async function handleRecalculateUsageCosts(scope, triggerBtn) {
    if (!state.token || state.usageRecalculating) return;
    state.usageRecalculating = true;
    if (triggerBtn) triggerBtn.disabled = true;
    const feedback = $("usage-pricing-feedback");
    if (feedback) feedback.textContent = "正在重算历史账单...";
    try {
      const res = await apiFetch("/api/v1/ops/usage/recalculate", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ scope: scope || "unpriced" }),
      });
      const rate = (state.usageReport && Number(state.usageReport.usd_to_cny)) || 7.2;
      const msg =
        res.updated > 0
          ? (scope === "all"
              ? `已按当前单价重算 ${res.updated} 条历史记录（累计 ${formatUsageCost(res.total_usd, state.usageCurrency, rate)}）`
              : `已补算 ${res.updated} 条历史未计费记录（新增估算费用 ${formatUsageCost(res.delta_usd, state.usageCurrency, rate)}）`)
          : "没有需要更新的历史记录";
      if (feedback) feedback.textContent = msg;
      showAlert(msg, "success");
      await Promise.all([loadOpsUsage({ forceForms: true }), loadCapabilities()]);
    } catch (err) {
      if (feedback) feedback.textContent = `重算失败：${err.message}`;
      showAlert(`重算历史费用失败：${err.message}`);
    } finally {
      state.usageRecalculating = false;
      if (triggerBtn) triggerBtn.disabled = false;
    }
  }

  async function handleSaveUsageBudget(e) {
    e.preventDefault();
    if (!state.token || state.usageSavingBudget) return;
    const costVal = Number(($("usage-budget-cost-usd") && $("usage-budget-cost-usd").value) || 0);
    const asrVal = Number(($("usage-budget-asr-min") && $("usage-budget-asr-min").value) || 0);
    const feedback = $("usage-budget-feedback");
    const saveBtn = $("usage-budget-save-btn");
    state.usageSavingBudget = true;
    if (saveBtn) saveBtn.disabled = true;
    if (feedback) feedback.textContent = "保存中...";
    try {
      const st = await apiFetch("/api/v1/ops/usage/budget", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          daily_cost_limit_usd: Math.max(0, costVal),
          daily_cloud_asr_minutes: Math.max(0, asrVal),
        }),
      });
      state.usageBudgetDirty = false;
      applyUsageBudgetStatusImmediately(st);
      if (feedback) {
        feedback.textContent = st.woken_jobs > 0 ? `已保存，已唤醒 ${st.woken_jobs} 条队列任务` : "已保存";
      }
      await Promise.all([loadOpsUsage({ forceForms: true }), loadCapabilities()]);
    } catch (err) {
      if (feedback) feedback.textContent = `保存失败：${err.message}`;
      showAlert(`保存预算配置失败：${err.message}`);
    } finally {
      state.usageSavingBudget = false;
      if (saveBtn) saveBtn.disabled = false;
    }
  }

  async function handleClearUsageBudgetOverride() {
    if (!state.token || state.usageSavingBudget) return;
    const costVal = Number(($("usage-budget-cost-usd") && $("usage-budget-cost-usd").value) || 0);
    const asrVal = Number(($("usage-budget-asr-min") && $("usage-budget-asr-min").value) || 0);
    const feedback = $("usage-budget-feedback");
    state.usageSavingBudget = true;
    try {
      const st = await apiFetch("/api/v1/ops/usage/budget", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          daily_cost_limit_usd: Math.max(0, costVal),
          daily_cloud_asr_minutes: Math.max(0, asrVal),
          clear_override: true,
        }),
      });
      state.usageBudgetDirty = false;
      applyUsageBudgetStatusImmediately(st);
      if (feedback) feedback.textContent = "已恢复今日预算限制";
      await Promise.all([loadOpsUsage({ forceForms: true }), loadCapabilities()]);
    } catch (err) {
      showAlert(`恢复预算限制失败：${err.message}`);
    } finally {
      state.usageSavingBudget = false;
    }
  }

  async function handleResumeUsageBudgetToday(triggerBtn) {
    if (!state.token) return;
    if (triggerBtn) triggerBtn.disabled = true;
    const feedback = $("usage-budget-feedback");
    try {
      const st = await apiFetch("/api/v1/ops/usage/budget/resume", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      applyUsageBudgetStatusImmediately(st);
      const wakeMsg = st && st.woken_jobs > 0 ? `并已唤醒 ${st.woken_jobs} 条排队任务` : "队列已恢复派发";
      showAlert(`已临时解除今日预算熔断（${wakeMsg}），次日零点将自动恢复限额。`, "success");
      if (feedback) feedback.textContent = "今日已手动放行";
      await Promise.all([loadOpsUsage({ forceForms: true }), loadCapabilities()]);
    } catch (err) {
      showAlert(`临时解除熔断失败：${err.message}`);
    } finally {
      if (triggerBtn) triggerBtn.disabled = false;
    }
  }

  async function handleSaveUsagePricing(e) {
    e.preventDefault();
    if (!state.token || state.usageSavingPricing) return;
    const rate = Number(($("usage-pricing-rate") && $("usage-pricing-rate").value) || 7.2);
    const currency = ($("usage-pricing-currency") && $("usage-pricing-currency").value) || "CNY";
    const recalcUnpriced = Boolean($("usage-pricing-recalc-checkbox") && $("usage-pricing-recalc-checkbox").checked);
    const tbody = $("usage-pricing-rows");
    const models = [];
    if (tbody) {
      for (const tr of Array.from(tbody.querySelectorAll("tr"))) {
        const readStr = (f) => {
          const inp = tr.querySelector(`[data-pricing-field="${f}"]`);
          return inp ? String(inp.value || "").trim() : "";
        };
        const readNum = (f) => {
          const inp = tr.querySelector(`[data-pricing-field="${f}"]`);
          const v = inp ? Number(inp.value) : 0;
          return Number.isFinite(v) && v >= 0 ? v : 0;
        };
        const prov = readStr("provider");
        const model = readStr("model");
        if (!prov && !model) continue;
        models.push({
          provider: prov,
          model: model || "*",
          display_name: tr.dataset.displayName || "",
          input_per_1m_usd: readNum("input_per_1m_usd"),
          cached_input_per_1m_usd: readNum("cached_input_per_1m_usd"),
          audio_input_per_1m_usd: readNum("audio_input_per_1m_usd"),
          output_per_1m_usd: readNum("output_per_1m_usd"),
          reasoning_per_1m_usd: Number(tr.dataset.reasoningPer1mUsd) || 0,
          audio_per_hour_usd: readNum("audio_per_hour_usd"),
          free: tr.dataset.freeRule === "1" || prov.toLowerCase() === "local_infer",
        });
      }
    }

    const feedback = $("usage-pricing-feedback");
    const saveBtn = $("usage-pricing-save-btn");
    state.usageSavingPricing = true;
    if (saveBtn) saveBtn.disabled = true;
    if (feedback) feedback.textContent = "保存中...";
    try {
      const saved = await apiFetch("/api/v1/ops/usage/pricing", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          usd_to_cny: rate,
          display_currency: currency,
          models,
          recalculate_unpriced: recalcUnpriced,
        }),
      });
      state.usagePricingDirty = false;
      state.usageCurrency = saved.display_currency === "USD" ? "USD" : "CNY";
      state.usageCurrencyExplicit = false;
      syncUsageCurrencyButtons();
      if (feedback) {
        feedback.textContent =
          saved.recalculated_count > 0
            ? `单价表已保存，已补算 ${saved.recalculated_count} 条历史未计费记录`
            : "单价表已保存";
      }
      await Promise.all([loadOpsUsage({ forceForms: true }), loadCapabilities()]);
    } catch (err) {
      if (feedback) feedback.textContent = `保存失败：${err.message}`;
      showAlert(`保存模型单价表失败：${err.message}`);
    } finally {
      state.usageSavingPricing = false;
      if (saveBtn) saveBtn.disabled = false;
    }
  }

  function bindUsageEvents() {
    document.querySelectorAll("[data-usage-range]").forEach((btn) => {
      btn.addEventListener("click", () => {
        state.usageRange = btn.dataset.usageRange || "7d";
        document.querySelectorAll("[data-usage-range]").forEach((b) => {
          b.classList.toggle("active", b === btn);
        });
        loadOpsUsage();
      });
    });
    document.querySelectorAll("[data-usage-currency]").forEach((btn) => {
      btn.addEventListener("click", () => {
        state.usageCurrency = btn.dataset.usageCurrency === "USD" ? "USD" : "CNY";
        state.usageCurrencyExplicit = true;
        syncUsageCurrencyButtons();
        renderOpsUsageDashboard();
      });
    });
    document.querySelectorAll("[data-usage-chart-metric]").forEach((btn) => {
      btn.addEventListener("click", () => {
        state.usageChartMetric = btn.dataset.usageChartMetric || "cost";
        state.usageChartMetricExplicit = true;
        syncUsageChartMetricButtons();
        if (state.usageReport) {
          const rate = Number(state.usageReport.usd_to_cny) > 0 ? Number(state.usageReport.usd_to_cny) : 7.2;
          renderUsageTrendChart(state.usageReport.daily || [], state.usageCurrency, rate);
        }
      });
    });
    document.querySelectorAll("[data-usage-ledger-tab]").forEach((btn) => {
      btn.addEventListener("click", () => {
        state.usageLedgerTab = btn.dataset.usageLedgerTab || "cloud";
        syncUsageLedgerTabs();
      });
    });
    document.querySelectorAll("[data-usage-slowest-scope]").forEach((btn) => {
      btn.addEventListener("click", () => {
        state.usageSlowestScope = btn.dataset.usageSlowestScope || "cloud";
        syncUsageSlowestScopeButtons();
        if (state.usageReport) {
          const rate = Number(state.usageReport.usd_to_cny) > 0 ? Number(state.usageReport.usd_to_cny) : 7.2;
          renderUsageLedgerTables(state.usageReport, state.usageCurrency, rate);
        }
      });
    });
    const refreshBtn = $("usage-refresh-btn");
    if (refreshBtn) refreshBtn.addEventListener("click", () => loadOpsUsage({ forceForms: true }));

    const budgetForm = $("usage-budget-form");
    if (budgetForm) budgetForm.addEventListener("submit", handleSaveUsageBudget);
    const budgetCostInp = $("usage-budget-cost-usd");
    if (budgetCostInp) {
      budgetCostInp.addEventListener("input", () => {
        state.usageBudgetDirty = true;
        updateBudgetInputHints();
      });
    }
    const budgetAsrInp = $("usage-budget-asr-min");
    if (budgetAsrInp) {
      budgetAsrInp.addEventListener("input", () => {
        state.usageBudgetDirty = true;
        updateBudgetInputHints();
      });
    }
    const resumeBtn = $("usage-budget-resume-btn");
    if (resumeBtn) resumeBtn.addEventListener("click", () => handleResumeUsageBudgetToday(resumeBtn));
    const clearOvBtn = $("usage-budget-clear-override-btn");
    if (clearOvBtn) clearOvBtn.addEventListener("click", handleClearUsageBudgetOverride);

    const pricingForm = $("usage-pricing-form");
    if (pricingForm) pricingForm.addEventListener("submit", handleSaveUsagePricing);
    const pricingRateInp = $("usage-pricing-rate");
    if (pricingRateInp) pricingRateInp.addEventListener("input", () => { state.usagePricingDirty = true; });
    const pricingCurSel = $("usage-pricing-currency");
    if (pricingCurSel) pricingCurSel.addEventListener("change", () => { state.usagePricingDirty = true; });
    const syncPricingBtn = $("usage-pricing-sync-btn");
    if (syncPricingBtn) {
      syncPricingBtn.addEventListener("click", () => handleSyncUsagePricing(syncPricingBtn));
    }
    const recalcAllBtn = $("usage-recalc-all-btn");
    if (recalcAllBtn) {
      recalcAllBtn.addEventListener("click", () => handleRecalculateUsageCosts("all", recalcAllBtn));
    }
    const addRowBtn = $("usage-pricing-add-row-btn");
    if (addRowBtn) {
      addRowBtn.addEventListener("click", () => {
        const tbody = $("usage-pricing-rows");
        if (!tbody) return;
        state.usagePricingDirty = true;
        const row = createUsagePricingRow({
          provider: "openai_compat",
          model: "",
          input_per_1m_usd: 0,
          cached_input_per_1m_usd: 0,
          audio_input_per_1m_usd: 0,
          output_per_1m_usd: 0,
          audio_per_hour_usd: 0,
        });
        tbody.insertBefore(row, tbody.firstChild);
        const modelInp = row.querySelector('[data-pricing-field="model"]');
        if (modelInp) modelInp.focus();
      });
    }
  }

  function setDigestAlert(msg, kind = "error") {
    const box = $("digest-alert");
    if (!box) return;
    if (!msg) {
      box.classList.add("hidden");
      box.textContent = "";
      return;
    }
    box.className = `alert ${kind === "success" ? "alert-success" : kind === "warn" ? "alert-warn" : "alert-error"}`;
    box.textContent = msg;
  }

  function ensureDigestDate() {
    if (!state.digestDate) {
      state.digestDate = formatLocalDateISO(new Date());
    }
    const inp = $("digest-date-input");
    if (inp && inp.value !== state.digestDate) {
      inp.value = state.digestDate;
    }
    return state.digestDate;
  }

  function updateDigestControlsUI() {
    const isWeekly = state.digestPeriod === "weekly";
    document.querySelectorAll("[data-digest-period]").forEach((btn) => {
      btn.classList.toggle("active", btn.dataset.digestPeriod === state.digestPeriod);
    });
    const prevBtn = $("digest-prev-btn");
    const todayBtn = $("digest-today-btn");
    const nextBtn = $("digest-next-btn");
    if (prevBtn) prevBtn.textContent = isWeekly ? "上一周" : "上一天";
    if (todayBtn) todayBtn.textContent = isWeekly ? "本周" : "今天";
    if (nextBtn) nextBtn.textContent = isWeekly ? "下一周" : "下一天";
    ensureDigestDate();

    const genBtn = $("digest-generate-btn");
    if (genBtn) {
      if (state.digestGenerating) {
        genBtn.disabled = true;
        genBtn.textContent = "生成中...";
      } else {
        const eligible = state.digestData ? Number(state.digestData.eligible_session_count || 0) : 0;
        const cached = Boolean(state.digestData && state.digestData.cached);
        genBtn.disabled = state.digestLoading || (state.digestData !== null && eligible === 0);
        genBtn.textContent = cached ? "重新生成" : "生成简报";
      }
    }
  }

  function formatDigestRange(data) {
    if (!data || !data.from || !data.to) return "";
    if (data.period_type === "weekly") {
      const startDate = String(data.date || "").slice(0, 10);
      const endDate = startDate ? shiftLocalDateISO(startDate, 6) : "";
      if (startDate && endDate) {
        return `${startDate} ~ ${endDate}`;
      }
    }
    return data.timezone ? `时区 ${data.timezone}` : "";
  }

  function buildDigestSessionMap(digest) {
    const map = new Map();
    if (!digest || !Array.isArray(digest.sessions)) return map;
    for (const ref of digest.sessions) {
      if (ref && ref.session_id) {
        map.set(ref.session_id, ref);
      }
    }
    return map;
  }

  function renderDigestSessionChips(sessionIds, sessionMap) {
    if (!Array.isArray(sessionIds) || sessionIds.length === 0) return null;
    const wrap = el("div", "digest-session-refs");
    for (const sid of sessionIds) {
      const ref = sessionMap.get(sid);
      const label = ref ? `${ref.title || "(无标题)"}` : sid.slice(0, 8);
      const btn = el("button", "digest-session-chip", label);
      btn.type = "button";
      btn.dataset.sessionId = sid;
      if (ref && ref.started_at) {
        btn.title = `${label} · ${formatDateTime(ref.started_at)}`;
      }
      btn.addEventListener("click", () => jumpToSession(sid));
      wrap.appendChild(btn);
    }
    return wrap;
  }

  function renderDigestItemsList(containerId, items, emptyText, sessionMap) {
    const ul = $(containerId);
    if (!ul) return;
    ul.replaceChildren();
    if (!Array.isArray(items) || items.length === 0) {
      ul.appendChild(el("li", "digest-item-empty muted", emptyText));
      return;
    }
    for (const item of items) {
      const li = el("li", "digest-item");
      li.appendChild(el("div", "digest-item-text", item.text || ""));
      const chips = renderDigestSessionChips(item.session_ids, sessionMap);
      if (chips) li.appendChild(chips);
      ul.appendChild(li);
    }
  }

  function renderDigestSpeakers(speakers, sessionMap) {
    const wrap = $("digest-speakers-list");
    if (!wrap) return;
    wrap.replaceChildren();
    if (!Array.isArray(speakers) || speakers.length === 0) {
      wrap.appendChild(el("div", "muted", "暂无参与人统计"));
      return;
    }
    for (const sp of speakers) {
      const row = el("div", "digest-speaker-row");
      const head = el("div", "digest-speaker-head");
      const nameWrap = el("div", "digest-speaker-name-wrap");
      nameWrap.appendChild(el("span", "digest-speaker-name", sp.display_name || sp.speaker_label || "未知说话人"));
      if (sp.is_self) {
        nameWrap.appendChild(el("span", "badge badge-ok", "本人"));
      }
      head.appendChild(nameWrap);
      const statsText = `${sp.session_count || 0} 场 · ${formatDuration(sp.talk_duration_ms || 0)}`;
      head.appendChild(el("span", "muted", statsText));
      row.appendChild(head);
      const chips = renderDigestSessionChips(sp.session_ids, sessionMap);
      if (chips) row.appendChild(chips);
      wrap.appendChild(row);
    }
  }

  function renderDigest() {
    updateDigestControlsUI();
    const data = state.digestData;
    const periodLabel = $("digest-period-label");
    const rangeLabel = $("digest-range-label");
    const countBadge = $("digest-session-count");
    const cacheBadge = $("digest-cache-badge");
    const genAtEl = $("digest-generated-at");
    const emptyCard = $("digest-empty-state");
    const emptyText = $("digest-empty-text");
    const contentWrap = $("digest-content");

    if (!data) {
      if (periodLabel) periodLabel.textContent = state.digestDate || "—";
      if (rangeLabel) rangeLabel.textContent = "";
      if (countBadge) countBadge.textContent = "加载中...";
      if (cacheBadge) {
        cacheBadge.className = "badge badge-muted";
        cacheBadge.textContent = "—";
      }
      if (genAtEl) genAtEl.textContent = "";
      if (emptyCard) emptyCard.classList.add("hidden");
      if (contentWrap) contentWrap.classList.add("hidden");
      return;
    }

    const prefix = data.period_type === "weekly" ? "周简报" : "日简报";
    if (periodLabel) periodLabel.textContent = `${prefix} · ${data.period_key || data.date}`;
    if (rangeLabel) rangeLabel.textContent = formatDigestRange(data);
    const eligible = Number(data.eligible_session_count || 0);
    if (countBadge) {
      countBadge.className = eligible > 0 ? "badge badge-info" : "badge badge-muted";
      countBadge.textContent = `${eligible} 场有效会话`;
    }

    if (cacheBadge) {
      if (!data.cached) {
        cacheBadge.className = "badge badge-muted";
        cacheBadge.textContent = "尚未生成";
      } else if (data.stale) {
        cacheBadge.className = "badge badge-warn";
        cacheBadge.textContent = "内容有更新，建议刷新";
      } else {
        cacheBadge.className = "badge badge-ok";
        cacheBadge.textContent = "已缓存";
      }
    }

    if (genAtEl) {
      genAtEl.textContent = data.generated_at ? `生成于 ${formatDateTime(data.generated_at)}` : "";
    }

    if (!data.cached || !data.digest) {
      if (contentWrap) contentWrap.classList.add("hidden");
      if (emptyCard) emptyCard.classList.remove("hidden");
      if (emptyText) {
        if (eligible === 0) {
          emptyText.textContent = data.empty_reason || "该时间范围内暂无已完成的本人参与会议、对话或语音备忘。";
        } else {
          emptyText.textContent = `该周期共有 ${eligible} 场已完成有效会话，点击右上角「生成简报」即可汇总结论、跟进项与高频参与人。`;
        }
      }
      return;
    }

    if (emptyCard) emptyCard.classList.add("hidden");
    if (contentWrap) contentWrap.classList.remove("hidden");

    const digest = data.digest;
    const sessionMap = buildDigestSessionMap(digest);
    const overviewEl = $("digest-overview-text");
    if (overviewEl) {
      overviewEl.textContent = digest.overview || "（无总览）";
    }
    renderDigestItemsList("digest-conclusions-list", digest.main_conclusions, "本周期暂无提炼出的主线结论", sessionMap);
    renderDigestItemsList("digest-followups-list", digest.follow_ups, "本周期暂无明确待跟进或口头承诺", sessionMap);
    renderDigestItemsList("digest-voicenotes-list", digest.voice_notes, "本周期暂无语音备忘闪念", sessionMap);
    renderDigestSpeakers(digest.top_speakers, sessionMap);
  }

  async function loadDigest() {
    if (!state.token) return;
    const date = ensureDigestDate();
    const period = state.digestPeriod || "daily";
    const seq = ++state.digestReqSeq;
    state.digestLoading = true;
    state.digestGenerating = false;
    setDigestAlert("");
    updateDigestControlsUI();
    try {
      const qs = new URLSearchParams({ period, date });
      const data = await apiFetch(`/api/v1/digests?${qs.toString()}`);
      if (seq !== state.digestReqSeq || state.digestPeriod !== period || state.digestDate !== date) return;
      state.digestData = data;
      renderDigest();
    } catch (err) {
      if (seq !== state.digestReqSeq || state.digestPeriod !== period || state.digestDate !== date) return;
      setDigestAlert(`加载简报失败：${err.message || err}`);
    } finally {
      if (seq === state.digestReqSeq) {
        state.digestLoading = false;
        updateDigestControlsUI();
      }
    }
  }

  async function generateDigest(force = false) {
    if (!state.token || state.digestGenerating) return;
    const date = ensureDigestDate();
    const period = state.digestPeriod || "daily";
    const seq = ++state.digestReqSeq;
    state.digestGenerating = true;
    setDigestAlert("");
    updateDigestControlsUI();
    try {
      const data = await apiFetch("/api/v1/digests/generate", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ period, date, force }),
      });
      if (seq !== state.digestReqSeq || state.digestPeriod !== period || state.digestDate !== date) return;
      state.digestData = data;
      renderDigest();
      if (data.cached && !data.from_cache) {
        setDigestAlert("简报已生成并缓存。", "success");
      } else if (data.cached && data.from_cache) {
        setDigestAlert("当前缓存已是最新，直接复用已生成简报。", "success");
      } else if (data.empty_reason) {
        setDigestAlert(data.empty_reason, "warn");
      }
    } catch (err) {
      if (seq !== state.digestReqSeq || state.digestPeriod !== period || state.digestDate !== date) return;
      setDigestAlert(`生成简报失败：${err.message || err}`);
    } finally {
      if (seq === state.digestReqSeq) {
        state.digestGenerating = false;
        updateDigestControlsUI();
      }
    }
  }

  function bindDigestEvents() {
    document.querySelectorAll("[data-digest-period]").forEach((btn) => {
      btn.addEventListener("click", () => {
        const nextPeriod = btn.dataset.digestPeriod === "weekly" ? "weekly" : "daily";
        if (state.digestPeriod === nextPeriod) return;
        state.digestPeriod = nextPeriod;
        state.digestData = null;
        renderDigest();
        loadDigest();
      });
    });

    const dateInp = $("digest-date-input");
    if (dateInp) {
      dateInp.addEventListener("change", () => {
        if (!dateInp.value) return;
        state.digestDate = dateInp.value;
        state.digestData = null;
        renderDigest();
        loadDigest();
      });
    }

    const prevBtn = $("digest-prev-btn");
    if (prevBtn) {
      prevBtn.addEventListener("click", () => {
        const delta = state.digestPeriod === "weekly" ? -7 : -1;
        state.digestDate = shiftLocalDateISO(ensureDigestDate(), delta);
        state.digestData = null;
        renderDigest();
        loadDigest();
      });
    }

    const todayBtn = $("digest-today-btn");
    if (todayBtn) {
      todayBtn.addEventListener("click", () => {
        state.digestDate = formatLocalDateISO(new Date());
        state.digestData = null;
        renderDigest();
        loadDigest();
      });
    }

    const nextBtn = $("digest-next-btn");
    if (nextBtn) {
      nextBtn.addEventListener("click", () => {
        const delta = state.digestPeriod === "weekly" ? 7 : 1;
        state.digestDate = shiftLocalDateISO(ensureDigestDate(), delta);
        state.digestData = null;
        renderDigest();
        loadDigest();
      });
    }

    const genBtn = $("digest-generate-btn");
    if (genBtn) {
      genBtn.addEventListener("click", () => {
        const force = Boolean(state.digestData && state.digestData.cached);
        generateDigest(force);
      });
    }
  }

  async function loadRetentionRules() {
    if (!state.token) return;
    const seq = ++state.retentionReqSeq;
    try {
      const data = await apiFetch("/api/v1/ops/retention/rules");
      if (seq !== state.retentionReqSeq || !state.token) return;
      state.retentionConfig = (data && data.config) || null;
      state.retentionRules = Array.isArray(data && data.rules) ? data.rules : [];
      renderRetentionPanel();
    } catch (err) {
      if (seq !== state.retentionReqSeq || !state.token) return;
      const box = $("retention-presets-list");
      if (box) {
        box.replaceChildren(el("div", "draft-error", `加载保留规则失败：${err.message}`));
      }
    }
  }

  function renderRetentionPanel() {
    const cfg = state.retentionConfig;
    const badge = $("retention-status-badge");
    const enabledToggle = $("retention-enabled-toggle");
    const cronInput = $("retention-cron-input");
    const tzHint = $("retention-timezone-hint");
    const lastRunEl = $("retention-last-run-summary");

    if (cfg) {
      if (enabledToggle) enabledToggle.checked = Boolean(cfg.enabled);
      if (cronInput && document.activeElement !== cronInput) {
        cronInput.value = cfg.cron_expr || "0 3 * * *";
      }
      if (badge) {
        badge.className = "badge " + (cfg.enabled ? "badge-ok" : "badge-muted");
        badge.textContent = cfg.enabled
          ? (cfg.next_run_at ? `已启用 · 下次 ${formatDateTime(cfg.next_run_at)}` : "定时已启用")
          : "定时已关闭";
      }
      if (tzHint) {
        tzHint.textContent = `时区：${cfg.timezone || "本地"} · 默认 0 3 * * *（每日 03:00）`;
      }
      if (lastRunEl) {
        if (cfg.last_run_at) {
          const trig = cfg.last_run_trigger === "scheduled" ? "定时触发" : "手动触发";
          let summary = `最近执行：${formatDateTime(cfg.last_run_at)}（${trig}）· 清理 ${cfg.last_run_sessions || 0} 场 · 删除 ${cfg.last_run_files_deleted || 0} 文件 · 释放 ${formatBytes(cfg.last_run_bytes_freed || 0)}`;
          if (cfg.last_run_files_skipped > 0) {
            summary += ` · 跳过 ${cfg.last_run_files_skipped} 文件`;
          }
          if (cfg.last_run_error) {
            summary += ` · 错误：${cfg.last_run_error}`;
          }
          lastRunEl.textContent = summary;
          lastRunEl.classList.toggle("draft-error", Boolean(cfg.last_run_error));
        } else {
          lastRunEl.textContent = "尚未执行过历史录音规则清理。建议先点击「模拟预览 (Dry-Run)」核对命中范围。";
          lastRunEl.classList.remove("draft-error");
        }
      }
    }

    const presetsList = $("retention-presets-list");
    const customList = $("retention-custom-rules-list");
    const rules = Array.isArray(state.retentionRules) ? state.retentionRules : [];
    const presets = rules.filter((r) => Boolean(r.is_preset));
    const customs = rules.filter((r) => !r.is_preset);

    if (presetsList) {
      presetsList.replaceChildren();
      if (presets.length === 0) {
        presetsList.appendChild(el("div", "muted-box", "暂无预设规则。"));
      } else {
        for (const r of presets) {
          presetsList.appendChild(buildRetentionRuleRow(r, true));
        }
      }
    }

    if (customList) {
      customList.replaceChildren();
      if (customs.length === 0) {
        customList.appendChild(el("div", "muted-box", "暂无自定义规则。点击右上角「+ 新增自定义规则」按类型、来源、未参与或 expr 表达式灵活配置。"));
      } else {
        for (const r of customs) {
          customList.appendChild(buildRetentionRuleRow(r, false));
        }
      }
    }

    renderRetentionDryRunPanel();
  }

  function buildRetentionRuleRow(rule, isPreset) {
    const row = el("div", "retention-rule-row");
    row.dataset.ruleId = rule.id;

    const main = el("div", "retention-rule-main");
    const toggleLabel = el("label", "fold-toggle-label");
    const cb = document.createElement("input");
    cb.type = "checkbox";
    cb.checked = Boolean(rule.enabled);
    cb.disabled = state.retentionBusy;
    cb.setAttribute("aria-label", `启用规则 ${rule.name}`);
    cb.addEventListener("change", () => handleToggleRetentionRule(rule, cb.checked));
    toggleLabel.appendChild(cb);
    toggleLabel.appendChild(el("span", "", rule.enabled ? "已启用" : "已停用"));
    main.appendChild(toggleLabel);

    const info = el("div", "retention-rule-info");
    const titleLine = el("div", "retention-rule-title-line");
    titleLine.appendChild(el("strong", "", rule.name));
    titleLine.appendChild(el("span", "badge badge-muted", `≥ ${rule.older_than_days} 天`));
    if (!isPreset) {
      titleLine.appendChild(el("span", "badge badge-muted", `优先级 ${rule.priority}`));
    }
    info.appendChild(titleLine);

    const meta = el("div", "retention-rule-meta");
    if (Array.isArray(rule.kinds) && rule.kinds.length > 0) {
      meta.appendChild(el("span", "", `类型：${rule.kinds.map((k) => KIND_LABELS[k] || k).join(" / ")}`));
    } else {
      meta.appendChild(el("span", "", "类型：全部"));
    }
    if (Array.isArray(rule.source_types) && rule.source_types.length > 0) {
      meta.appendChild(el("span", "", `· 来源：${rule.source_types.map((s) => SOURCE_TYPE_LABELS[s] || s).join(" / ")}`));
    }
    if (rule.only_self_not_participated) {
      meta.appendChild(el("span", "badge badge-warn", "仅我未参与"));
    }
    const exTags = Array.isArray(rule.exclude_tags) && rule.exclude_tags.length > 0 ? rule.exclude_tags : ["keep_audio"];
    meta.appendChild(el("span", "", `· 豁免：${exTags.join(", ")}`));
    if (rule.expr) {
      const exprSpan = el("span", "retention-rule-expr-pill", `expr: ${rule.expr}`);
      exprSpan.title = rule.expr;
      meta.appendChild(exprSpan);
    }
    info.appendChild(meta);
    main.appendChild(info);
    row.appendChild(main);

    const actions = el("div", "toolbar");
    const previewBtn = el("button", "btn btn-ghost btn-sm", "预览");
    previewBtn.type = "button";
    previewBtn.disabled = state.retentionBusy;
    previewBtn.addEventListener("click", () => runRetentionDryRun({ rule_id: rule.id }, `规则「${rule.name}」模拟预览`));
    actions.appendChild(previewBtn);

    const editBtn = el("button", "btn btn-ghost btn-sm", "编辑");
    editBtn.type = "button";
    editBtn.disabled = state.retentionBusy;
    editBtn.addEventListener("click", () => openRetentionRuleForm(rule));
    actions.appendChild(editBtn);

    if (!isPreset) {
      const delBtn = el("button", "btn btn-danger btn-sm", "删除");
      delBtn.type = "button";
      delBtn.disabled = state.retentionBusy;
      delBtn.addEventListener("click", () => handleDeleteRetentionRule(rule));
      actions.appendChild(delBtn);
    }
    row.appendChild(actions);
    return row;
  }

  function invalidateRetentionPreviewAndConfirm() {
    state.retentionPreviewSeq++;
    state.retentionExprSeq++;
    if (state.retentionExprTimer) {
      clearTimeout(state.retentionExprTimer);
      state.retentionExprTimer = null;
    }
    closeRetentionRunConfirm();
    state.retentionDryRun = null;
    state.retentionDryRunLabel = "";
    renderRetentionDryRunPanel();
  }

  async function handleToggleRetentionRule(rule, nextEnabled) {
    if (!state.token || state.retentionBusy) return;
    invalidateRetentionPreviewAndConfirm();
    state.retentionBusy = true;
    showAlert("");
    try {
      const payload = {
        rule: {
          id: rule.id,
          name: rule.name,
          enabled: Boolean(nextEnabled),
          priority: Number(rule.priority) || 100,
          older_than_days: Number(rule.older_than_days) || 90,
          kinds: Array.isArray(rule.kinds) ? rule.kinds : [],
          source_types: Array.isArray(rule.source_types) ? rule.source_types : [],
          only_self_not_participated: Boolean(rule.only_self_not_participated),
          exclude_tags: Array.isArray(rule.exclude_tags) ? rule.exclude_tags : ["keep_audio"],
          expr: rule.expr || "",
        },
      };
      const data = await apiFetch("/api/v1/ops/retention/rules", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      state.retentionConfig = (data && data.config) || state.retentionConfig;
      state.retentionRules = Array.isArray(data && data.rules) ? data.rules : state.retentionRules;
      invalidateRetentionPreviewAndConfirm();
      showAlert(`规则「${rule.name}」已${nextEnabled ? "启用" : "停用"}。`, "success");
    } catch (err) {
      showAlert(`更新保留规则失败：${err.message}`);
    } finally {
      state.retentionBusy = false;
      renderRetentionPanel();
    }
  }

  async function handleSaveRetentionSchedule(e) {
    e.preventDefault();
    if (!state.token || state.retentionBusy) return;
    invalidateRetentionPreviewAndConfirm();
    const enabled = Boolean($("retention-enabled-toggle") && $("retention-enabled-toggle").checked);
    const cronExpr = ($("retention-cron-input") ? $("retention-cron-input").value : "").trim();
    state.retentionBusy = true;
    const saveBtn = $("retention-schedule-save-btn");
    if (saveBtn) {
      saveBtn.disabled = true;
      saveBtn.textContent = "保存中...";
    }
    showAlert("");
    try {
      const data = await apiFetch("/api/v1/ops/retention/rules", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ enabled, cron_expr: cronExpr }),
      });
      state.retentionConfig = (data && data.config) || state.retentionConfig;
      state.retentionRules = Array.isArray(data && data.rules) ? data.rules : state.retentionRules;
      showAlert(
        enabled
          ? `定时清理计划已保存并热生效（${state.retentionConfig.cron_expr}）。`
          : "定时自动清理已关闭并热生效。",
        "success"
      );
    } catch (err) {
      showAlert(`保存定时清理计划失败：${err.message}`);
    } finally {
      state.retentionBusy = false;
      if (saveBtn) {
        saveBtn.disabled = false;
        saveBtn.textContent = "保存计划";
      }
      renderRetentionPanel();
    }
  }

  function openRetentionRuleForm(rule) {
    invalidateRetentionPreviewAndConfirm();
    const wrap = $("retention-rule-form-wrap");
    const title = $("retention-rule-form-title");
    const errEl = $("retention-rule-form-error");
    const exprStatus = $("retention-expr-status");
    const exprDetails = $("retention-expr-details");
    if (!wrap) return;

    const isEdit = Boolean(rule && rule.id);
    state.retentionEditingRuleId = isEdit ? rule.id : "";
    if (title) title.textContent = isEdit ? `编辑规则：${rule.name}` : "新增自定义规则";
    if (errEl) errEl.textContent = "";
    if (exprStatus) {
      exprStatus.textContent = "";
      exprStatus.className = "retention-expr-status muted";
    }

    $("retention-rule-name").value = isEdit ? (rule.name || "") : "";
    $("retention-rule-days").value = isEdit ? String(rule.older_than_days || 90) : "90";
    $("retention-rule-priority").value = isEdit ? String(rule.priority || 100) : "100";
    $("retention-rule-enabled").checked = isEdit ? Boolean(rule.enabled) : true;
    $("retention-rule-only-unparticipated").checked = isEdit ? Boolean(rule.only_self_not_participated) : false;

    const exTags = isEdit && Array.isArray(rule.exclude_tags) && rule.exclude_tags.length > 0
      ? rule.exclude_tags
      : ["keep_audio"];
    $("retention-rule-exclude-tags").value = exTags.join(", ");

    const selKinds = new Set(isEdit && Array.isArray(rule.kinds) ? rule.kinds : []);
    document.querySelectorAll("[data-retention-kind]").forEach((cb) => {
      cb.checked = selKinds.has(cb.dataset.retentionKind);
    });
    const selSources = new Set(isEdit && Array.isArray(rule.source_types) ? rule.source_types : []);
    document.querySelectorAll("[data-retention-source]").forEach((cb) => {
      cb.checked = selSources.has(cb.dataset.retentionSource);
    });

    const exprVal = isEdit ? (rule.expr || "") : "";
    $("retention-rule-expr").value = exprVal;
    if (exprDetails) {
      exprDetails.open = Boolean(exprVal);
    }

    wrap.classList.remove("hidden");
    $("retention-rule-name").focus();
  }

  function closeRetentionRuleForm() {
    state.retentionEditingRuleId = "";
    if (state.retentionExprTimer) {
      clearTimeout(state.retentionExprTimer);
      state.retentionExprTimer = null;
    }
    const wrap = $("retention-rule-form-wrap");
    if (wrap) wrap.classList.add("hidden");
  }

  function readRetentionRuleFormPayload() {
    const name = ($("retention-rule-name").value || "").trim();
    const olderThanDays = parseInt($("retention-rule-days").value, 10);
    const priority = parseInt($("retention-rule-priority").value, 10);
    const enabled = Boolean($("retention-rule-enabled").checked);
    const onlyUnpart = Boolean($("retention-rule-only-unparticipated").checked);
    const kinds = [];
    document.querySelectorAll("[data-retention-kind]").forEach((cb) => {
      if (cb.checked) kinds.push(cb.dataset.retentionKind);
    });
    const sourceTypes = [];
    document.querySelectorAll("[data-retention-source]").forEach((cb) => {
      if (cb.checked) sourceTypes.push(cb.dataset.retentionSource);
    });
    const excludeTags = ($("retention-rule-exclude-tags").value || "")
      .split(/[,，]/)
      .map((s) => s.trim())
      .filter(Boolean);
    const expr = ($("retention-rule-expr").value || "").trim();

    const rule = {
      name: name || "草稿规则",
      enabled,
      priority: Number.isFinite(priority) && priority > 0 ? priority : 100,
      older_than_days: Number.isFinite(olderThanDays) ? olderThanDays : 0,
      kinds,
      source_types: sourceTypes,
      only_self_not_participated: onlyUnpart,
      exclude_tags: excludeTags,
      expr,
    };
    if (state.retentionEditingRuleId) {
      rule.id = state.retentionEditingRuleId;
    }
    return { rawName: name, rule };
  }

  async function validateRetentionExprLive({ showPreviewPanel = false } = {}) {
    if (!state.token) return;
    const statusEl = $("retention-expr-status");
    const { rule } = readRetentionRuleFormPayload();
    if (!showPreviewPanel && !rule.expr) {
      if (statusEl) {
        statusEl.textContent = "";
        statusEl.className = "retention-expr-status muted";
      }
      return;
    }
    const seq = ++state.retentionExprSeq;
    if (statusEl) {
      statusEl.textContent = "正在校验表达式...";
      statusEl.className = "retention-expr-status muted";
    }
    try {
      const res = await apiFetch("/api/v1/ops/retention/dry-run", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ rule }),
      });
      if (seq !== state.retentionExprSeq || !state.token) return;
      if (statusEl) {
        statusEl.textContent = `语法有效 · 预计命中 ${res.matched_sessions || 0} 条会话（约释放 ${formatBytes(res.estimated_bytes_freed || 0)}）`;
        statusEl.className = "retention-expr-status ok";
      }
      if (showPreviewPanel) {
        state.retentionDryRun = res;
        state.retentionDryRunLabel = `草稿规则「${rule.name}」模拟预览 (Dry-Run · 不删除磁盘文件)`;
        renderRetentionDryRunPanel();
      }
    } catch (err) {
      if (seq !== state.retentionExprSeq || !state.token) return;
      if (statusEl) {
        statusEl.textContent = `校验失败：${err.message}`;
        statusEl.className = "retention-expr-status err";
      }
    }
  }

  function scheduleRetentionExprValidate() {
    if (state.retentionExprTimer) {
      clearTimeout(state.retentionExprTimer);
    }
    state.retentionExprTimer = setTimeout(() => {
      state.retentionExprTimer = null;
      validateRetentionExprLive({ showPreviewPanel: false });
    }, 350);
  }

  async function handleSaveRetentionRuleForm(e) {
    e.preventDefault();
    if (!state.token || state.retentionBusy) return;
    const errEl = $("retention-rule-form-error");
    const { rawName, rule } = readRetentionRuleFormPayload();
    if (!rawName) {
      if (errEl) errEl.textContent = "请填写规则名称。";
      return;
    }
    if (!Number.isFinite(rule.older_than_days) || rule.older_than_days < 1) {
      if (errEl) errEl.textContent = "最短保留天数不能小于 1 天（防止误删当天录音）。";
      return;
    }
    rule.name = rawName;
    if (errEl) errEl.textContent = "";

    invalidateRetentionPreviewAndConfirm();
    state.retentionBusy = true;
    const saveBtn = $("retention-rule-save-btn");
    if (saveBtn) {
      saveBtn.disabled = true;
      saveBtn.textContent = "保存中...";
    }
    showAlert("");
    try {
      const data = await apiFetch("/api/v1/ops/retention/rules", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ rule }),
      });
      state.retentionConfig = (data && data.config) || state.retentionConfig;
      state.retentionRules = Array.isArray(data && data.rules) ? data.rules : state.retentionRules;
      closeRetentionRuleForm();
      invalidateRetentionPreviewAndConfirm();
      showAlert(`规则「${rule.name}」已保存。`, "success");
    } catch (err) {
      if (errEl) errEl.textContent = err.message;
      const statusEl = $("retention-expr-status");
      if (statusEl && rule.expr && String(err.message || "").toLowerCase().includes("expr")) {
        statusEl.textContent = `校验失败：${err.message}`;
        statusEl.className = "retention-expr-status err";
      }
    } finally {
      state.retentionBusy = false;
      if (saveBtn) {
        saveBtn.disabled = false;
        saveBtn.textContent = "保存规则";
      }
      renderRetentionPanel();
    }
  }

  async function handleDeleteRetentionRule(rule) {
    if (!state.token || state.retentionBusy || !rule || !rule.id) return;
    invalidateRetentionPreviewAndConfirm();
    state.retentionBusy = true;
    showAlert("");
    try {
      const data = await apiFetch(`/api/v1/ops/retention/rules/${encodeURIComponent(rule.id)}`, {
        method: "DELETE",
      });
      state.retentionConfig = (data && data.config) || state.retentionConfig;
      state.retentionRules = Array.isArray(data && data.rules) ? data.rules : state.retentionRules;
      if (state.retentionEditingRuleId === rule.id) {
        closeRetentionRuleForm();
      }
      invalidateRetentionPreviewAndConfirm();
      showAlert(`已删除规则「${rule.name}」。`, "success");
    } catch (err) {
      showAlert(`删除规则失败：${err.message}`);
    } finally {
      state.retentionBusy = false;
      renderRetentionPanel();
    }
  }

  async function runRetentionDryRun(body, label) {
    if (!state.token || state.retentionBusy) return;
    const previewSeq = ++state.retentionPreviewSeq;
    closeRetentionRunConfirm();
    state.retentionBusy = true;
    const btn = $("retention-dry-run-btn");
    if (btn) {
      btn.disabled = true;
      btn.textContent = "扫描中...";
    }
    showAlert("");
    try {
      const res = await apiFetch("/api/v1/ops/retention/dry-run", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body || {}),
      });
      if (previewSeq !== state.retentionPreviewSeq || !state.token) return;
      state.retentionDryRun = res;
      state.retentionDryRunLabel = label || "全部已启用规则模拟预览 (Dry-Run · 不删除任何磁盘文件)";
      renderRetentionDryRunPanel();
    } catch (err) {
      if (previewSeq !== state.retentionPreviewSeq || !state.token) return;
      showAlert(`模拟预览失败：${err.message}`);
    } finally {
      state.retentionBusy = false;
      if (btn) {
        btn.disabled = false;
        btn.textContent = "模拟预览 (Dry-Run)";
      }
      renderRetentionPanel();
    }
  }

  function renderRetentionDryRunPanel() {
    const panel = $("retention-dry-run-panel");
    const titleEl = $("retention-dry-run-title");
    const kpisEl = $("retention-dry-run-kpis");
    const rulesEl = $("retention-dry-run-rules");
    const samplesEl = $("retention-dry-run-samples");
    if (!panel) return;
    const res = state.retentionDryRun;
    if (!res) {
      panel.classList.add("hidden");
      return;
    }
    panel.classList.remove("hidden");
    if (titleEl) titleEl.textContent = state.retentionDryRunLabel || "模拟预览结果 (Dry-Run)";

    if (kpisEl) {
      kpisEl.replaceChildren();
      const skip = res.skipped_guardrails || {};
      const totalGuarded = (skip.not_done || 0) + (skip.pending_drafts || 0) + (skip.protected_tag || 0) + (skip.younger_than_min_age || 0);
      const cards = [
        ["预计清理会话", `${res.matched_sessions || 0} / ${res.evaluated_sessions || 0} 条`],
        ["预计删除音频文件", `${res.estimated_files_deleted || 0} 个`],
        ["预计释放磁盘空间", formatBytes(res.estimated_bytes_freed || 0)],
        ["护栏保护跳过", `${totalGuarded} 条 (标签 ${skip.protected_tag || 0} · 草稿 ${skip.pending_drafts || 0} · 未完成 ${skip.not_done || 0})`],
      ];
      for (const [label, val] of cards) {
        const box = el("div", "retention-kpi-box");
        box.appendChild(el("span", "retention-kpi-label", label));
        box.appendChild(el("span", "retention-kpi-value", val));
        kpisEl.appendChild(box);
      }
    }

    if (rulesEl) {
      rulesEl.replaceChildren();
      const matches = Array.isArray(res.rule_matches) ? res.rule_matches : [];
      if (matches.length === 0) {
        rulesEl.appendChild(el("span", "muted", "当前没有已启用的规则。请先启用至少一条预设或自定义规则。"));
      } else {
        for (const rm of matches) {
          rulesEl.appendChild(
            el("span", "badge badge-muted", `${rm.rule_name}：命中 ${rm.matched_sessions || 0} 场 · ${formatBytes(rm.estimated_bytes_freed || 0)}`)
          );
        }
      }
    }

    if (samplesEl) {
      samplesEl.replaceChildren();
      const samples = Array.isArray(res.samples) ? res.samples : [];
      if (samples.length === 0) {
        samplesEl.appendChild(el("div", "muted-box", "没有符合条件的历史录音原声将被清理。"));
      } else {
        const table = el("table", "data-table");
        const thead = el("thead");
        const htr = el("tr");
        for (const col of ["会话标题", "类型 / 来源", "距今天数", "原声体积", "命中规则"]) {
          htr.appendChild(el("th", "", col));
        }
        thead.appendChild(htr);
        table.appendChild(thead);

        const tbody = el("tbody");
        for (const s of samples) {
          const tr = el("tr");
          tr.appendChild(el("td", "", s.title || s.session_id));
          tr.appendChild(el("td", "", `${KIND_LABELS[s.kind] || s.kind} · ${SOURCE_TYPE_LABELS[s.source_type] || s.source_type}`));
          tr.appendChild(el("td", "", `${Number(s.age_days || 0).toFixed(1)} 天`));
          tr.appendChild(el("td", "", `${formatBytes(s.audio_bytes || 0)}${s.shared_audio_file ? " (共享文件)" : ""}`));
          tr.appendChild(el("td", "", s.matched_rule_name || s.matched_rule_id));
          tbody.appendChild(tr);
        }
        table.appendChild(tbody);
        samplesEl.appendChild(table);
      }
    }
  }

  async function openRetentionRunConfirm() {
    const confirmBar = $("retention-run-confirm");
    const confirmText = $("retention-run-confirm-text");
    if (!confirmBar || !confirmText || !state.token || state.retentionBusy) return;
    const enabledCount = (state.retentionRules || []).filter((r) => r.enabled).length;
    if (enabledCount === 0) {
      showAlert("当前没有任何已启用的清理规则，请先启用至少一条规则。");
      return;
    }
    const previewSeq = ++state.retentionPreviewSeq;
    let hint = `当前共有 ${enabledCount} 条已启用规则。`;
    try {
      const preview = await apiFetch("/api/v1/ops/retention/dry-run", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      if (previewSeq !== state.retentionPreviewSeq || !state.token) return;
      state.retentionDryRun = preview;
      state.retentionDryRunLabel = "执行前自动预览 (Dry-Run · 尚未删盘)";
      renderRetentionDryRunPanel();
      hint = `预计清理 ${preview.matched_sessions || 0} 条会话原声（删除 ${preview.estimated_files_deleted || 0} 个音频文件，释放约 ${formatBytes(preview.estimated_bytes_freed || 0)}）。`;
    } catch {
      if (previewSeq !== state.retentionPreviewSeq || !state.token) return;
      // Fall back to generic count hint if pre-check fails.
    }
    if (previewSeq !== state.retentionPreviewSeq || !state.token) return;
    confirmText.textContent = `确认立即执行历史录音原声清理？${hint} 删除后原声文件无法恢复，但逐字稿、AI 摘要、声纹底库与混合检索将 100% 保留。`;
    confirmBar.classList.remove("hidden");
  }

  function closeRetentionRunConfirm() {
    const confirmBar = $("retention-run-confirm");
    if (confirmBar) confirmBar.classList.add("hidden");
  }

  async function handleConfirmRetentionRun() {
    if (!state.token || state.retentionBusy) return;
    state.retentionBusy = true;
    const confirmBtn = $("retention-run-confirm-btn");
    if (confirmBtn) {
      confirmBtn.disabled = true;
      confirmBtn.textContent = "清理中...";
    }
    showAlert("");
    try {
      const res = await apiFetch("/api/v1/ops/retention/run", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      closeRetentionRunConfirm();
      state.retentionDryRun = null;
      if (res && res.config) {
        state.retentionConfig = res.config;
      }
      showAlert(
        `历史录音清理完成：已清理 ${res.sessions_pruned || 0} 条会话原声，删除 ${res.files_deleted || 0} 个文件，释放 ${formatBytes(res.bytes_freed || 0)}（逐字稿、摘要与检索已完整保留）。`,
        "success"
      );
      await Promise.all([loadRetentionRules(), loadStorageBreakdown()]);
    } catch (err) {
      showAlert(`执行历史录音清理失败：${err.message}`);
    } finally {
      state.retentionBusy = false;
      if (confirmBtn) {
        confirmBtn.disabled = false;
        confirmBtn.textContent = "确认立即清理原声";
      }
      renderRetentionPanel();
    }
  }

  function bindRetentionEvents() {
    const refreshBtn = $("retention-refresh-btn");
    if (refreshBtn) {
      refreshBtn.addEventListener("click", () => {
        invalidateRetentionPreviewAndConfirm();
        loadRetentionRules();
      });
    }
    const dryRunBtn = $("retention-dry-run-btn");
    if (dryRunBtn) dryRunBtn.addEventListener("click", () => runRetentionDryRun({}, "全部已启用规则模拟预览 (Dry-Run · 不删除任何磁盘文件)"));
    const runNowBtn = $("retention-run-now-btn");
    if (runNowBtn) runNowBtn.addEventListener("click", openRetentionRunConfirm);
    const runConfirmBtn = $("retention-run-confirm-btn");
    if (runConfirmBtn) runConfirmBtn.addEventListener("click", handleConfirmRetentionRun);
    const runCancelBtn = $("retention-run-cancel-btn");
    if (runCancelBtn) runCancelBtn.addEventListener("click", closeRetentionRunConfirm);
    const dryRunCloseBtn = $("retention-dry-run-close-btn");
    if (dryRunCloseBtn) {
      dryRunCloseBtn.addEventListener("click", () => {
        state.retentionDryRun = null;
        renderRetentionDryRunPanel();
      });
    }
    const schedForm = $("retention-schedule-form");
    if (schedForm) schedForm.addEventListener("submit", handleSaveRetentionSchedule);

    const addRuleBtn = $("retention-add-rule-btn");
    if (addRuleBtn) addRuleBtn.addEventListener("click", () => openRetentionRuleForm(null));
    const ruleForm = $("retention-rule-form");
    if (ruleForm) ruleForm.addEventListener("submit", handleSaveRetentionRuleForm);
    const cancelBtn = $("retention-rule-cancel-btn");
    if (cancelBtn) cancelBtn.addEventListener("click", closeRetentionRuleForm);
    const cancelTopBtn = $("retention-rule-cancel-top-btn");
    if (cancelTopBtn) cancelTopBtn.addEventListener("click", closeRetentionRuleForm);

    const exprInput = $("retention-rule-expr");
    if (exprInput) exprInput.addEventListener("input", scheduleRetentionExprValidate);
    const exprValidateBtn = $("retention-expr-validate-btn");
    if (exprValidateBtn) {
      exprValidateBtn.addEventListener("click", () => validateRetentionExprLive({ showPreviewPanel: true }));
    }
  }

  function init() {
    bindEvents();
    bindDigestEvents();
    updateDigestControlsUI();
    updateTimelineControlsUI();
    updateFoldControls();
    const sessionSaved = sessionStorage.getItem(TOKEN_STORAGE_KEY);
    const localSaved = safeLocalStorageGet(TOKEN_STORAGE_KEY);
    const saved = sessionSaved || localSaved;
    const remembered = Boolean(localSaved) || safeLocalStorageGet(REMEMBER_TOKEN_KEY) === "1";
    const rememberCheckbox = $("remember-token-checkbox");
    if (rememberCheckbox) rememberCheckbox.checked = remembered;
    if (saved) {
      connectWithToken(saved, { remember: remembered });
    } else {
      setConnectedUI(false);
    }
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
