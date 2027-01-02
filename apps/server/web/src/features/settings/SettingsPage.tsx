import {
  Activity,
  AlertCircle,
  Check,
  ChevronDown,
  Lock,
  LogOut,
  RefreshCw,
  ShieldCheck,
  X,
} from "lucide-react";
import { useCallback, useEffect, useMemo, useState } from "react";
import { useShell } from "@/app/shell-context";
import { Badge, Button } from "@/components/ui";
import { notify } from "@/lib/toast";
import type { LocalInferNodeStatus } from "@/lib/types";
import { useUnsavedChangesGuard } from "@/lib/unsaved";
import {
  getPipelineSettings,
  testPipelineSettings,
  updatePipelineSettings,
} from "./api";
import "./settings.css";
import {
  DEFAULT_LOCAL_INFER_URL,
  DEFAULT_SEED_ASR_RESOURCE_ID,
  REASONING_EFFORT_OPTIONS,
  asrModeLabel,
  buildPipelineTestPayload,
  buildPipelineUpdatePayload,
  computeSettingsDiffs,
  correctionModeLabel,
  formatFieldSource,
  hasAnyEnvLockedField,
  isFieldLocked,
  isLegacyASRMode,
  llmProviderLabel,
  snapshotToDraft,
  type ASRMode,
  type CloudLLMProvider,
  type CorrectionAudioMode,
  type CorrectionMode,
  type FieldSource,
  type PipelineSettingsResponse,
  type PipelineTestTarget,
  type SettingsDraft,
  type TestStatusState,
} from "./types";

function SourceTag({ source, fallback = "默认" }: { source?: FieldSource; fallback?: string }) {
  const locked = isFieldLocked(source);
  return (
    <span className="settings-source-tag" data-locked={locked ? "true" : "false"}>
      {locked ? <Lock size={11} aria-hidden="true" /> : null}
      <span>{formatFieldSource(source, fallback)}</span>
    </span>
  );
}

function SecretHint({
  configured,
  masked,
  emptyNote,
}: {
  configured: boolean;
  masked: string;
  emptyNote: string;
}) {
  if (configured) {
    return (
      <div className="settings-secret-status" data-testid="secret-configured-hint">
        <ShieldCheck size={12} aria-hidden="true" />
        <span>
          已安全存储（<span className="font-mono-code">{masked || "••••"}</span>
          ）· 永不明文回显，留空保持不变
        </span>
      </div>
    );
  }
  return <div className="settings-field-hint">{emptyNote}</div>;
}

function TestResultInline({ status }: { status?: TestStatusState }) {
  if (!status) {
    return <span className="settings-test-result">未探测</span>;
  }
  if (status.loading) {
    return <span className="settings-test-result">正在探测连通性…</span>;
  }
  return (
    <span className="settings-test-result" data-tone={status.ok ? "ok" : "err"}>
      {status.ok ? (
        <Check size={13} aria-hidden="true" />
      ) : (
        <AlertCircle size={13} aria-hidden="true" />
      )}
      <span>{status.text}</span>
    </span>
  );
}

export function SettingsPage() {
  const { refreshCapabilities, disconnect } = useShell();

  const [snapshot, setSnapshot] = useState<PipelineSettingsResponse | null>(null);
  const [draft, setDraft] = useState<SettingsDraft | null>(null);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState("");
  const [overrideOpen, setOverrideOpen] = useState(false);
  const [testingAll, setTestingAll] = useState(false);
  const [testStatus, setTestStatus] = useState<Partial<Record<PipelineTestTarget, TestStatusState>>>(
    {},
  );
  const [liveNodeOverride, setLiveNodeOverride] = useState<Partial<LocalInferNodeStatus> | null>(
    null,
  );

  const loadSettings = useCallback(async (signal?: AbortSignal) => {
    setLoading(true);
    setLoadError("");
    try {
      const data = await getPipelineSettings(signal);
      if (signal?.aborted) return;
      setSnapshot(data);
      setDraft(snapshotToDraft(data));
      setOverrideOpen(false);
      setLiveNodeOverride(null);
      setSaveError("");
    } catch (err) {
      if (err instanceof DOMException && err.name === "AbortError") return;
      setLoadError(err instanceof Error ? err.message : "加载方案配置失败");
    } finally {
      if (!signal?.aborted) {
        setLoading(false);
      }
    }
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    void loadSettings(controller.signal);
    return () => controller.abort();
  }, [loadSettings]);

  const diffs = useMemo(() => computeSettingsDiffs(snapshot, draft), [snapshot, draft]);
  const isDirty = diffs.length > 0;

  useUnsavedChangesGuard(isDirty, {
    title: "有未保存的方案配置更改",
    description: `当前有 ${diffs.length} 项尚未保存的配置修改，离开页面将丢弃这些修改，确定要继续吗？`,
    confirmLabel: "放弃更改并离开",
    cancelLabel: "留在此页",
  });

  const updateDraft = useCallback((patch: Partial<SettingsDraft>) => {
    setDraft((prev) => (prev ? { ...prev, ...patch } : prev));
    setSaveError("");
  }, []);

  const handleRevert = useCallback(() => {
    if (!snapshot) return;
    setDraft(snapshotToDraft(snapshot));
    setOverrideOpen(false);
    setSaveError("");
    notify.info("已还原为当前运行中的生效配置");
  }, [snapshot]);

  const handleSave = useCallback(async () => {
    if (!snapshot || !draft || saving || !isDirty) return;
    setSaving(true);
    setSaveError("");
    try {
      const payload = buildPipelineUpdatePayload(snapshot, draft, { forTest: false });
      const updated = await updatePipelineSettings(payload);
      setSnapshot(updated);
      setDraft(snapshotToDraft(updated));
      setLiveNodeOverride(null);
      notify.success("方案配置已保存并在进程内热切换生效，密钥已脱敏落盘");
      await refreshCapabilities();
    } catch (err) {
      const msg = err instanceof Error ? err.message : "保存方案配置失败";
      setSaveError(msg);
      notify.error({ title: "保存方案配置失败", description: msg });
    } finally {
      setSaving(false);
    }
  }, [snapshot, draft, saving, isDirty, refreshCapabilities]);

  const runSingleTest = useCallback(
    async (target: PipelineTestTarget): Promise<boolean> => {
      if (!snapshot || !draft) return false;
      setTestStatus((prev) => ({
        ...prev,
        [target]: { loading: true, text: "正在探测连通性…" },
      }));
      try {
        const req = buildPipelineTestPayload(target, snapshot, draft);
        const res = await testPipelineSettings(req);
        const latencySuffix = res.latency_ms > 0 ? ` (${res.latency_ms} ms)` : "";
        const text = `${res.message || "探测完成"}${latencySuffix}`;
        setTestStatus((prev) => ({
          ...prev,
          [target]: { ok: res.ok, text },
        }));
        if (target === "local_infer" && res.ok && res.details) {
          setLiveNodeOverride({
            online: true,
            device: typeof res.details.device === "string" ? res.details.device : undefined,
            asr_backend:
              typeof res.details.asr_backend === "string" ? res.details.asr_backend : undefined,
            aligner_backend:
              typeof res.details.aligner_backend === "string"
                ? res.details.aligner_backend
                : undefined,
          });
        }
        return res.ok;
      } catch (err) {
        const msg = err instanceof Error ? err.message : "连通性测试失败";
        setTestStatus((prev) => ({
          ...prev,
          [target]: { ok: false, text: msg },
        }));
        return false;
      }
    },
    [snapshot, draft],
  );

  const handleTestAll = useCallback(async () => {
    if (!snapshot || !draft || testingAll) return;
    setTestingAll(true);
    try {
      const targets: PipelineTestTarget[] = [];
      if (draft.asrMode === "seed_asr") targets.push("seed_asr");
      else if (draft.asrMode === "local_infer") targets.push("local_infer");
      if (draft.llmModel.trim() || snapshot.llm.api_key_configured || draft.llmApiKeyInput.trim()) {
        targets.push("llm");
      }
      if (draft.correctionMode !== "off") {
        targets.push("correction");
      }
      if (targets.length === 0) {
        notify.info("当前未启用需要探测的转写或 LLM 服务");
        return;
      }
      const results = await Promise.all(targets.map((t) => runSingleTest(t)));
      const okCount = results.filter(Boolean).length;
      if (okCount === results.length) {
        notify.success(`全链路自检通过（${okCount}/${results.length} 项连通正常）`);
      } else {
        notify.warning(`全链路自检完成：${okCount}/${results.length} 项通过，请查看左侧错误详情`);
      }
    } finally {
      setTestingAll(false);
    }
  }, [snapshot, draft, testingAll, runSingleTest]);

  const handleMobileDisconnect = useCallback(async () => {
    await disconnect();
    notify.info("已断开当前连接");
  }, [disconnect]);

  if (loading && !snapshot) {
    return (
      <div className="settings-b-layout" aria-busy="true">
        <div className="settings-b-main">
          <div className="settings-page-head">
            <div>
              <h1 className="settings-page-title">方案配置</h1>
              <p className="settings-page-desc">正在读取服务端运行时配置…</p>
            </div>
          </div>
          <div className="settings-step-card">
            <div className="settings-field-hint">正在加载转写引擎、基础 LLM 与校对增强配置…</div>
          </div>
        </div>
      </div>
    );
  }

  if (loadError && (!snapshot || !draft)) {
    return (
      <div className="settings-b-layout">
        <div className="settings-b-main">
          <div className="settings-page-head">
            <div>
              <h1 className="settings-page-title">方案配置</h1>
              <p className="settings-page-desc">
                按「转写引擎 → 基础 LLM → 可选校对增强」顺序配置，保存后立即在进程内热切换生效。
              </p>
            </div>
          </div>
          <div className="settings-error-box" role="alert">
            <span>加载方案配置失败：{loadError}</span>
            <Button variant="secondary" size="sm" onClick={() => void loadSettings()}>
              <RefreshCw size={13} aria-hidden="true" />
              <span>重试</span>
            </Button>
          </div>
        </div>
      </div>
    );
  }

  if (!snapshot || !draft) return null;

  const anyLocked = hasAnyEnvLockedField(snapshot);
  const asrLocked = isFieldLocked(snapshot.asr_mode_source);
  const isGemini = draft.llmProvider === "gemini";
  const corrEnabledLocked = isFieldLocked(snapshot.correction.enabled_source);
  const corrAudioLocked = isFieldLocked(snapshot.correction.audio_grounded_source);

  const isCorrectionOptionDisabled = (targetMode: CorrectionMode): boolean => {
    const baseEnabled = snapshot.correction.enabled;
    const baseAudio = snapshot.correction.audio_grounded;
    if (targetMode === "off") {
      return (corrEnabledLocked && baseEnabled) || (corrAudioLocked && baseAudio);
    }
    if (targetMode === "text_sparse") {
      return (corrEnabledLocked && !baseEnabled) || (corrAudioLocked && baseAudio);
    }
    return (corrEnabledLocked && !baseEnabled) || (corrAudioLocked && !baseAudio);
  };

  const mergedNode: LocalInferNodeStatus | undefined = snapshot.local_infer.node
    ? { ...snapshot.local_infer.node, ...liveNodeOverride }
    : liveNodeOverride
      ? ({
          configured: true,
          discovered: false,
          active: false,
          online: Boolean(liveNodeOverride.online),
          models_loaded: false,
          active_jobs: 0,
          queued_jobs: 0,
          max_queue_size: 0,
          queue_depth: 0,
          paused: false,
          ...liveNodeOverride,
        } as LocalInferNodeStatus)
      : undefined;

  const asrReady = draft.asrMode !== "disabled";
  const legacyAsrActive = isLegacyASRMode(draft.asrMode);
  const snapLegacyAsr = isLegacyASRMode(snapshot.asr_mode);
  const llmReady = Boolean(
    draft.llmModel.trim() &&
      (snapshot.llm.api_key_configured || draft.llmApiKeyInput.trim()) &&
      (isGemini || draft.llmBaseUrl.trim()),
  );
  const corrReady = draft.correctionMode !== "off";
  const inheritedDesc = `${llmProviderLabel(draft.llmProvider)} · ${draft.llmModel.trim() || "未配置模型"}`;
  const summaryCorrText =
    draft.correctionMode === "off"
      ? "已关闭"
      : draft.correctionMode === "text_sparse"
        ? "纯文本稀疏校对"
        : `多模态精校 · ${draft.correctionAudioMode === "auto" ? "自动全量" : "仅手动按需"}`;

  const handleSelectLlmProvider = (next: CloudLLMProvider) => {
    if (isFieldLocked(snapshot.llm.provider_source) || draft.llmProvider === next) return;
    const nextPatch: Partial<SettingsDraft> = { llmProvider: next };
    if (!isFieldLocked(snapshot.llm.model_source)) {
      if (next === "openai_compat" && draft.llmModel.trim() === "gemini-2.5-flash") {
        nextPatch.llmModel = "gpt-4o-mini";
      } else if (next === "gemini" && draft.llmModel.trim() === "gpt-4o-mini") {
        nextPatch.llmModel = "gemini-2.5-flash";
      }
    }
    updateDraft(nextPatch);
  };

  return (
    <div className="settings-b-layout" data-testid="settings-page">
      {/* Left Column: 3-Step Natural Mental-Model Flow */}
      <div className="settings-b-main">
        <div className="settings-page-head">
          <div>
            <h1 className="settings-page-title">方案配置</h1>
            <p className="settings-page-desc">
              按「转写引擎 → 基础 LLM → 可选校对增强」顺序配置，保存后立即在进程内热切换生效。
            </p>
          </div>
        </div>

        {/* Quiet summary strip on narrow/mobile screens */}
        <div className="settings-summary-strip" aria-label="当前生效配置摘要">
          <span className="settings-summary-item">
            <span className="settings-dot" data-tone={asrReady ? "ok" : "muted"} />
            转写：<strong>{asrModeLabel(draft.asrMode)}</strong>
          </span>
          <span className="settings-summary-item">
            <span className="settings-dot" data-tone={llmReady ? "ok" : "muted"} />
            基础 LLM：
            <strong>
              {draft.llmProvider === "gemini" ? "Gemini" : "OpenAI 兼容"} ·{" "}
              {draft.llmModel.trim() || "未填"}
            </strong>
          </span>
          <span className="settings-summary-item">
            <span className="settings-dot" data-tone={corrReady ? "ok" : "muted"} />
            校对增强：<strong>{summaryCorrText}</strong>
          </span>
        </div>

        {anyLocked ? (
          <div className="settings-notice-box" data-testid="env-locked-notice">
            <Lock size={14} className="mt-0.5 shrink-0" aria-hidden="true" />
            <div>
              <strong>部分字段已由服务端环境变量锁定</strong>（优先级：环境变量 &gt; Web 配置 &gt;
              YAML）。锁定项呈只读态，如需修改请调整部署环境变量后重启服务。
            </div>
          </div>
        ) : null}

        {saveError ? (
          <div className="settings-error-box" role="alert" data-testid="settings-save-error">
            <span>{saveError}</span>
            <button
              type="button"
              onClick={() => setSaveError("")}
              aria-label="关闭错误提示"
              className="border-0 bg-transparent p-0 text-current cursor-pointer"
            >
              <X size={14} />
            </button>
          </div>
        ) : null}

        <fieldset
          disabled={saving}
          className="m-0 min-w-0 border-0 p-0"
          data-testid="settings-form-fieldset"
        >
        {/* STEP 01: ASR Mode Mutually Exclusive 3-Way Radio Group */}
        <section className="settings-step-card" aria-labelledby="step1-asr-title">
          <div className="settings-step-header">
            <div className="settings-step-header-left">
              <span className="settings-step-num">01</span>
              <div>
                <h2 className="settings-step-title" id="step1-asr-title">
                  转写引擎（ASR 模式）
                </h2>
                <p className="settings-step-subtitle">
                  决定新录制的双轨音频由哪一端转为逐字稿，三项互斥单选。
                </p>
              </div>
            </div>
            <SourceTag source={snapshot.asr_mode_source} />
          </div>

          {legacyAsrActive ? (
            <div className="settings-notice-box" data-testid="legacy-asr-notice">
              <AlertCircle size={14} className="mt-0.5 shrink-0" aria-hidden="true" />
              <div>
                当前正在运行旧版转写引擎{" "}
                <strong className="font-mono-code">{draft.asrMode}</strong>
                （来自现有配置）。保存其他设置不会改动当前转写引擎；如需切换或彻底停用云端转写，请显式选择下方选项。
              </div>
            </div>
          ) : snapLegacyAsr ? (
            <div className="settings-notice-box" data-testid="legacy-asr-migrating-notice">
              <AlertCircle size={14} className="mt-0.5 shrink-0" aria-hidden="true" />
              <div>
                即将从旧版转写引擎{" "}
                <strong className="font-mono-code">{snapshot.asr_mode}</strong> 切换为{" "}
                <strong>{asrModeLabel(draft.asrMode)}</strong>，保存后生效。
              </div>
            </div>
          ) : null}

          <div
            className="settings-radio-cards"
            role="radiogroup"
            aria-label="转写引擎模式"
            data-testid="asr-mode-radiogroup"
          >
            {/* Option 1: Seed-ASR 2.0 */}
            <div
              className="settings-radio-card"
              data-selected={draft.asrMode === "seed_asr" ? "true" : "false"}
            >
              <button
                type="button"
                role="radio"
                aria-checked={draft.asrMode === "seed_asr"}
                disabled={asrLocked}
                onClick={() => updateDraft({ asrMode: "seed_asr" as ASRMode })}
                className="settings-radio-head"
                data-testid="asr-radio-seed_asr"
              >
                <span className="settings-radio-lead">
                  <span className="settings-radio-dot">
                    <span className="settings-radio-dot-inner" />
                  </span>
                  <span>
                    <span className="settings-radio-title-row">
                      <span className="settings-radio-title">云端 Seed-ASR 2.0</span>
                      <Badge tone="neutral">推荐</Badge>
                    </span>
                    <div className="settings-radio-desc">
                      火山引擎高精度中英转写与场内说话人分离，适配 1C1G 低配 VPS
                    </div>
                  </span>
                </span>
                <span className="settings-radio-meta tabular-nums">约 ¥0.80 / 小时</span>
              </button>

              {draft.asrMode === "seed_asr" ? (
                <div className="settings-radio-body" data-testid="asr-panel-seed_asr">
                  <div className="settings-field-grid">
                    <div className="settings-field settings-field-full">
                      <div className="settings-field-label-row">
                        <label className="settings-field-label" htmlFor="settings-seed-key">
                          火山引擎 X-Api-Key
                        </label>
                        <SourceTag source={snapshot.seed_asr.api_key_source} />
                      </div>
                      <input
                        id="settings-seed-key"
                        data-testid="input-seed-api-key"
                        data-agent-secret=""
                        className="settings-input font-mono-code"
                        type="password"
                        autoComplete="new-password"
                        value={draft.seedAsrApiKeyInput}
                        disabled={isFieldLocked(snapshot.seed_asr.api_key_source)}
                        placeholder={
                          snapshot.seed_asr.api_key_configured
                            ? `已配置 (${snapshot.seed_asr.api_key_masked || "••••"}) · 留空保持不变`
                            : "填写火山引擎 X-Api-Key"
                        }
                        onChange={(e) => updateDraft({ seedAsrApiKeyInput: e.target.value })}
                      />
                      <SecretHint
                        configured={snapshot.seed_asr.api_key_configured}
                        masked={snapshot.seed_asr.api_key_masked}
                        emptyNote="尚未配置密钥，启用 Seed-ASR 2.0 时必填。"
                      />
                    </div>

                    <div className="settings-field">
                      <div className="settings-field-label-row">
                        <label className="settings-field-label" htmlFor="settings-seed-res">
                          Resource ID
                        </label>
                        <SourceTag source={snapshot.seed_asr.resource_id_source} />
                      </div>
                      <input
                        id="settings-seed-res"
                        className="settings-input font-mono-code"
                        type="text"
                        value={draft.seedAsrResourceId}
                        disabled={isFieldLocked(snapshot.seed_asr.resource_id_source)}
                        placeholder={DEFAULT_SEED_ASR_RESOURCE_ID}
                        onChange={(e) => updateDraft({ seedAsrResourceId: e.target.value })}
                      />
                    </div>

                    <div className="settings-field">
                      <div className="settings-field-label-row">
                        <label className="settings-field-label" htmlFor="settings-seed-url">
                          自定义接口地址（可选）
                        </label>
                        <SourceTag source={snapshot.seed_asr.base_url_source} />
                      </div>
                      <input
                        id="settings-seed-url"
                        className="settings-input font-mono-code"
                        type="url"
                        value={draft.seedAsrBaseUrl}
                        disabled={isFieldLocked(snapshot.seed_asr.base_url_source)}
                        placeholder="留空使用官方默认地址"
                        onChange={(e) => updateDraft({ seedAsrBaseUrl: e.target.value })}
                      />
                    </div>
                  </div>

                  <div className="settings-footer-bar">
                    <TestResultInline status={testStatus.seed_asr} />
                    <Button
                      variant="secondary"
                      size="sm"
                      disabled={Boolean(testStatus.seed_asr?.loading)}
                      onClick={() => void runSingleTest("seed_asr")}
                    >
                      <Activity size={13} aria-hidden="true" />
                      <span>测试连接</span>
                    </Button>
                  </div>
                </div>
              ) : null}
            </div>

            {/* Option 2: Local-Infer */}
            <div
              className="settings-radio-card"
              data-selected={draft.asrMode === "local_infer" ? "true" : "false"}
            >
              <button
                type="button"
                role="radio"
                aria-checked={draft.asrMode === "local_infer"}
                disabled={asrLocked}
                onClick={() => updateDraft({ asrMode: "local_infer" as ASRMode })}
                className="settings-radio-head"
                data-testid="asr-radio-local_infer"
              >
                <span className="settings-radio-lead">
                  <span className="settings-radio-dot">
                    <span className="settings-radio-dot-inner" />
                  </span>
                  <span>
                    <span className="settings-radio-title-row">
                      <span className="settings-radio-title">本地推理 local-infer</span>
                    </span>
                    <div className="settings-radio-desc">
                      连接 Apple Silicon 局域网算力节点（mlx-audio），音频全程留在私网
                    </div>
                  </span>
                </span>
                <span className="settings-radio-meta">本地免费</span>
              </button>

              {draft.asrMode === "local_infer" ? (
                <div className="settings-radio-body" data-testid="asr-panel-local_infer">
                  <div className="settings-field-grid">
                    <div className="settings-field">
                      <div className="settings-field-label-row">
                        <label className="settings-field-label" htmlFor="settings-local-url">
                          推理节点地址
                        </label>
                        <SourceTag source={snapshot.local_infer.url_source} />
                      </div>
                      <input
                        id="settings-local-url"
                        className="settings-input font-mono-code"
                        type="url"
                        value={draft.localInferUrl}
                        disabled={isFieldLocked(snapshot.local_infer.url_source)}
                        placeholder={DEFAULT_LOCAL_INFER_URL}
                        onChange={(e) => updateDraft({ localInferUrl: e.target.value })}
                      />
                    </div>

                    <div className="settings-field">
                      <div className="settings-field-label-row">
                        <label className="settings-field-label" htmlFor="settings-local-key">
                          访问令牌（跨机可选）
                        </label>
                        <SourceTag source={snapshot.local_infer.api_key_source} />
                      </div>
                      <input
                        id="settings-local-key"
                        data-testid="input-local-infer-api-key"
                        data-agent-secret=""
                        className="settings-input font-mono-code"
                        type="password"
                        autoComplete="new-password"
                        value={draft.localInferApiKeyInput}
                        disabled={isFieldLocked(snapshot.local_infer.api_key_source)}
                        placeholder={
                          snapshot.local_infer.api_key_configured
                            ? `已配置 (${snapshot.local_infer.api_key_masked || "••••"}) · 留空保持不变`
                            : "本机回环可留空，跨机访问填写"
                        }
                        onChange={(e) => updateDraft({ localInferApiKeyInput: e.target.value })}
                      />
                      {snapshot.local_infer.api_key_configured ? (
                        <SecretHint
                          configured={snapshot.local_infer.api_key_configured}
                          masked={snapshot.local_infer.api_key_masked}
                          emptyNote=""
                        />
                      ) : null}
                    </div>
                  </div>

                  <div className="settings-node-box">
                    <div className="settings-node-specs">
                      <span
                        className="settings-dot"
                        data-tone={
                          mergedNode?.paused
                            ? "warn"
                            : mergedNode?.online
                              ? "ok"
                              : "muted"
                        }
                      />
                      <strong>
                        {mergedNode?.paused
                          ? "节点已暂停派发"
                          : mergedNode?.online
                            ? "节点在线"
                            : "节点未连通或未探测"}
                      </strong>
                      {mergedNode?.device ? <span>{mergedNode.device}</span> : null}
                      {mergedNode?.asr_backend ? (
                        <>
                          <span>·</span>
                          <span className="font-mono-code">{mergedNode.asr_backend}</span>
                        </>
                      ) : null}
                      {mergedNode?.aligner_backend ? (
                        <>
                          <span>+</span>
                          <span className="font-mono-code">{mergedNode.aligner_backend}</span>
                        </>
                      ) : null}
                      {!mergedNode?.online && mergedNode?.last_error ? (
                        <span>· {mergedNode.last_error}</span>
                      ) : null}
                    </div>
                    {mergedNode?.runtime?.idle_unload_sec ? (
                      <span className="settings-source-tag">
                        闲置 {Math.max(1, Math.round(mergedNode.runtime.idle_unload_sec / 60))}{" "}
                        分钟自动释放显存
                      </span>
                    ) : null}
                  </div>

                  <div className="settings-footer-bar">
                    <TestResultInline status={testStatus.local_infer} />
                    <Button
                      variant="secondary"
                      size="sm"
                      disabled={Boolean(testStatus.local_infer?.loading)}
                      onClick={() => void runSingleTest("local_infer")}
                    >
                      <Activity size={13} aria-hidden="true" />
                      <span>测试节点连通</span>
                    </Button>
                  </div>
                </div>
              ) : null}
            </div>

            {/* Option 3: Disabled */}
            <div
              className="settings-radio-card"
              data-selected={draft.asrMode === "disabled" ? "true" : "false"}
            >
              <button
                type="button"
                role="radio"
                aria-checked={draft.asrMode === "disabled"}
                disabled={asrLocked}
                onClick={() => updateDraft({ asrMode: "disabled" as ASRMode })}
                className="settings-radio-head"
                data-testid="asr-radio-disabled"
              >
                <span className="settings-radio-lead">
                  <span className="settings-radio-dot">
                    <span className="settings-radio-dot-inner" />
                  </span>
                  <span>
                    <span className="settings-radio-title-row">
                      <span className="settings-radio-title">暂不启用转写（仅归档）</span>
                    </span>
                    <div className="settings-radio-desc">
                      只保留原始录音文件与时间线记录，暂不调用任何转写服务
                    </div>
                  </span>
                </span>
                <span className="settings-radio-meta">零消耗</span>
              </button>

              {draft.asrMode === "disabled" ? (
                <div className="settings-radio-body" data-testid="asr-panel-disabled">
                  <div className="settings-field-hint">
                    当前仅接收并归档录音音频切片，不触发云端或本地语音转写，不产生转写费用。后续切换回
                    Seed-ASR 2.0 或 local-infer 后，可在会话页按需补转写。
                  </div>
                </div>
              ) : null}
            </div>
          </div>
        </section>

        {/* STEP 02: Base LLM Configuration (Always BEFORE Step 03 Correction) */}
        <section className="settings-step-card" aria-labelledby="step2-llm-title">
          <div className="settings-step-header">
            <div className="settings-step-header-left">
              <span className="settings-step-num">02</span>
              <div>
                <h2 className="settings-step-title" id="step2-llm-title">
                  基础 LLM 配置
                </h2>
                <p className="settings-step-subtitle">
                  用于自动生成会议纪要、标题摘要、每日/每周简报与默认校对继承。
                </p>
              </div>
            </div>

            <div className="flex flex-wrap items-center gap-2">
              {isFieldLocked(snapshot.llm.provider_source) ? (
                <SourceTag source={snapshot.llm.provider_source} />
              ) : null}
              <div className="settings-seg-control" role="tablist" aria-label="LLM 接口协议">
                <button
                  type="button"
                  role="tab"
                  aria-selected={!isGemini}
                  data-active={!isGemini ? "true" : "false"}
                  disabled={isFieldLocked(snapshot.llm.provider_source)}
                  onClick={() => handleSelectLlmProvider("openai_compat")}
                  className="settings-seg-btn"
                >
                  OpenAI 兼容
                </button>
                <button
                  type="button"
                  role="tab"
                  aria-selected={isGemini}
                  data-active={isGemini ? "true" : "false"}
                  disabled={isFieldLocked(snapshot.llm.provider_source)}
                  onClick={() => handleSelectLlmProvider("gemini")}
                  className="settings-seg-btn"
                >
                  Gemini (AI Studio)
                </button>
              </div>
            </div>
          </div>

          <div className="settings-field-grid">
            <div className="settings-field">
              <div className="settings-field-label-row">
                <label className="settings-field-label" htmlFor="settings-llm-model">
                  模型名称
                </label>
                <SourceTag source={snapshot.llm.model_source} />
              </div>
              <input
                id="settings-llm-model"
                className="settings-input font-mono-code"
                type="text"
                value={draft.llmModel}
                disabled={isFieldLocked(snapshot.llm.model_source)}
                placeholder={isGemini ? "gemini-2.5-flash" : "gpt-4o-mini"}
                onChange={(e) => updateDraft({ llmModel: e.target.value })}
              />
            </div>

            <div className="settings-field">
              <div className="settings-field-label-row">
                <label className="settings-field-label" htmlFor="settings-llm-effort">
                  推理强度（可选）
                </label>
                <SourceTag source={snapshot.llm.reasoning_effort_source} />
              </div>
              <select
                id="settings-llm-effort"
                className="settings-select"
                value={draft.llmReasoningEffort}
                disabled={isFieldLocked(snapshot.llm.reasoning_effort_source)}
                onChange={(e) => updateDraft({ llmReasoningEffort: e.target.value })}
              >
                {REASONING_EFFORT_OPTIONS.map((opt) => (
                  <option key={opt.value || "default"} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
            </div>

            <div className="settings-field settings-field-full">
              <div className="settings-field-label-row">
                <label className="settings-field-label" htmlFor="settings-llm-key">
                  {isGemini ? "Gemini API Key" : "OpenAI 兼容 API Key"}
                </label>
                <SourceTag source={snapshot.llm.api_key_source} />
              </div>
              <input
                id="settings-llm-key"
                data-testid="input-llm-api-key"
                data-agent-secret=""
                className="settings-input font-mono-code"
                type="password"
                autoComplete="new-password"
                value={draft.llmApiKeyInput}
                disabled={isFieldLocked(snapshot.llm.api_key_source)}
                placeholder={
                  snapshot.llm.api_key_configured
                    ? `已配置 (${snapshot.llm.api_key_masked || "••••"}) · 留空保持不变`
                    : "填写 API Key"
                }
                onChange={(e) => updateDraft({ llmApiKeyInput: e.target.value })}
              />
              <SecretHint
                configured={snapshot.llm.api_key_configured}
                masked={snapshot.llm.api_key_masked}
                emptyNote="填写后将用于生成会议纪要、简报与默认校对继承。"
              />
            </div>

            <div className="settings-field settings-field-full">
              <div className="settings-field-label-row">
                <label className="settings-field-label" htmlFor="settings-llm-url">
                  接口地址 Base URL
                </label>
                <SourceTag
                  source={snapshot.llm.base_url_source}
                  fallback={isGemini ? "官方默认" : "默认"}
                />
              </div>
              <input
                id="settings-llm-url"
                className="settings-input font-mono-code"
                type="url"
                value={draft.llmBaseUrl}
                disabled={isFieldLocked(snapshot.llm.base_url_source)}
                placeholder={
                  isGemini
                    ? "留空直连 generativelanguage.googleapis.com"
                    : "https://api.openai.com/v1"
                }
                onChange={(e) => updateDraft({ llmBaseUrl: e.target.value })}
              />
            </div>
          </div>

          <div className="settings-footer-bar">
            <TestResultInline status={testStatus.llm} />
            <Button
              variant="secondary"
              size="sm"
              disabled={Boolean(testStatus.llm?.loading)}
              onClick={() => void runSingleTest("llm")}
            >
              <Activity size={13} aria-hidden="true" />
              <span>测试 LLM 连接</span>
            </Button>
          </div>
        </section>

        {/* STEP 03: Optional Enhancement — 3-Way Correction Mode + Collapsible Override */}
        <section className="settings-step-card" aria-labelledby="step3-corr-title">
          <div className="settings-step-header">
            <div className="settings-step-header-left">
              <span className="settings-step-num">03</span>
              <div>
                <h2 className="settings-step-title" id="step3-corr-title">
                  可选增强 · 逐字稿校对与多模态音频精校
                </h2>
                <p className="settings-step-subtitle">
                  在原始逐字稿之上生成校对层（不覆盖原始转写），按需选择增强级别。
                </p>
              </div>
            </div>
            <SourceTag
              source={
                isFieldLocked(snapshot.correction.audio_grounded_source)
                  ? "env_locked"
                  : snapshot.correction.enabled_source
              }
            />
          </div>

          <div
            className="settings-radio-cards"
            role="radiogroup"
            aria-label="校对增强模式"
            data-testid="correction-mode-radiogroup"
          >
            {/* Mode 1: Off */}
            <div
              className="settings-radio-card"
              data-selected={draft.correctionMode === "off" ? "true" : "false"}
            >
              <button
                type="button"
                role="radio"
                aria-checked={draft.correctionMode === "off"}
                disabled={isCorrectionOptionDisabled("off")}
                onClick={() => updateDraft({ correctionMode: "off" as CorrectionMode })}
                className="settings-radio-head"
                data-testid="corr-radio-off"
              >
                <span className="settings-radio-lead">
                  <span className="settings-radio-dot">
                    <span className="settings-radio-dot-inner" />
                  </span>
                  <span>
                    <span className="settings-radio-title-row">
                      <span className="settings-radio-title">关闭</span>
                    </span>
                    <div className="settings-radio-desc">
                      直接使用转写引擎原始文本，不消耗额外校对 Token
                    </div>
                  </span>
                </span>
                <span className="settings-radio-meta">无额外费用</span>
              </button>
            </div>

            {/* Mode 2: Text Sparse Correction */}
            <div
              className="settings-radio-card"
              data-selected={draft.correctionMode === "text_sparse" ? "true" : "false"}
            >
              <button
                type="button"
                role="radio"
                aria-checked={draft.correctionMode === "text_sparse"}
                disabled={isCorrectionOptionDisabled("text_sparse")}
                onClick={() => updateDraft({ correctionMode: "text_sparse" as CorrectionMode })}
                className="settings-radio-head"
                data-testid="corr-radio-text_sparse"
              >
                <span className="settings-radio-lead">
                  <span className="settings-radio-dot">
                    <span className="settings-radio-dot-inner" />
                  </span>
                  <span>
                    <span className="settings-radio-title-row">
                      <span className="settings-radio-title">纯文本稀疏校对</span>
                    </span>
                    <div className="settings-radio-desc">
                      结合个人热词表与上下文修正专有名词、同音错字，不上传音频
                    </div>
                  </span>
                </span>
                <span className="settings-radio-meta">轻量 · 低成本</span>
              </button>
            </div>

            {/* Mode 3: Multimodal Audio-Grounded Refinement */}
            <div
              className="settings-radio-card"
              data-selected={draft.correctionMode === "audio_grounded" ? "true" : "false"}
            >
              <button
                type="button"
                role="radio"
                aria-checked={draft.correctionMode === "audio_grounded"}
                disabled={isCorrectionOptionDisabled("audio_grounded")}
                onClick={() =>
                  updateDraft({ correctionMode: "audio_grounded" as CorrectionMode })
                }
                className="settings-radio-head"
                data-testid="corr-radio-audio_grounded"
              >
                <span className="settings-radio-lead">
                  <span className="settings-radio-dot">
                    <span className="settings-radio-dot-inner" />
                  </span>
                  <span>
                    <span className="settings-radio-title-row">
                      <span className="settings-radio-title">多模态音频精校</span>
                      <Badge tone="neutral">需多模态模型</Badge>
                    </span>
                    <div className="settings-radio-desc">
                      抽取低置信语音段（Ogg Opus）交由多模态模型复听纠错，显著改善专有名词与口音
                    </div>
                  </span>
                </span>
                <span className="settings-radio-meta">含音频输入</span>
              </button>

              {draft.correctionMode === "audio_grounded" ? (
                <div className="settings-radio-body" data-testid="audio-trigger-mode-panel">
                  <div className="settings-field">
                    <div className="settings-field-label-row">
                      <span className="settings-field-label">多模态音频精校触发时机</span>
                      <SourceTag source={snapshot.correction.audio_mode_source} />
                    </div>
                    <div
                      className="settings-trigger-grid"
                      role="radiogroup"
                      aria-label="多模态音频精校触发时机"
                    >
                      <button
                        type="button"
                        role="radio"
                        aria-checked={draft.correctionAudioMode === "auto"}
                        data-selected={draft.correctionAudioMode === "auto" ? "true" : "false"}
                        disabled={isFieldLocked(snapshot.correction.audio_mode_source)}
                        onClick={() =>
                          updateDraft({ correctionAudioMode: "auto" as CorrectionAudioMode })
                        }
                        className="settings-trigger-opt"
                        data-testid="audio-mode-auto"
                      >
                        <span className="settings-radio-dot">
                          <span className="settings-radio-dot-inner" />
                        </span>
                        <span>
                          <div className="settings-trigger-title">自动全量</div>
                          <div className="settings-trigger-desc">
                            每场转写完成后自动切片复听疑难段
                          </div>
                        </span>
                      </button>

                      <button
                        type="button"
                        role="radio"
                        aria-checked={draft.correctionAudioMode === "manual"}
                        data-selected={draft.correctionAudioMode === "manual" ? "true" : "false"}
                        disabled={isFieldLocked(snapshot.correction.audio_mode_source)}
                        onClick={() =>
                          updateDraft({ correctionAudioMode: "manual" as CorrectionAudioMode })
                        }
                        className="settings-trigger-opt"
                        data-testid="audio-mode-manual"
                      >
                        <span className="settings-radio-dot">
                          <span className="settings-radio-dot-inner" />
                        </span>
                        <span>
                          <div className="settings-trigger-title">仅手动按需</div>
                          <div className="settings-trigger-desc">
                            在会话详情页手动点击「复听精校」时调用，最省 Token
                          </div>
                        </span>
                      </button>
                    </div>
                  </div>
                </div>
              ) : null}
            </div>
          </div>

          {/* Default-collapsed Advanced Independent Correction Override */}
          {draft.correctionMode !== "off" ? (
            <div className="settings-adv-box">
              <button
                type="button"
                aria-expanded={overrideOpen}
                onClick={() => setOverrideOpen((prev) => !prev)}
                className="settings-adv-trigger"
                data-testid="correction-override-toggle"
              >
                <span>
                  <span>高级 · 独立校对模型覆盖</span>
                  <span className="settings-adv-inherit">默认继承：{inheritedDesc}</span>
                </span>
                <ChevronDown
                  size={15}
                  className="settings-adv-chevron"
                  data-open={overrideOpen ? "true" : "false"}
                  aria-hidden="true"
                />
              </button>

              {overrideOpen ? (
                <div className="settings-adv-body" data-testid="correction-override-body">
                  <div className="settings-field-grid">
                    <div className="settings-field">
                      <div className="settings-field-label-row">
                        <label className="settings-field-label" htmlFor="settings-corr-prov">
                          独立提供商
                        </label>
                        <SourceTag source={snapshot.correction.provider_source} fallback="留空继承" />
                      </div>
                      <select
                        id="settings-corr-prov"
                        className="settings-select"
                        value={draft.correctionProvider}
                        disabled={isFieldLocked(snapshot.correction.provider_source)}
                        onChange={(e) => updateDraft({ correctionProvider: e.target.value })}
                      >
                        <option value="">跟随基础 LLM</option>
                        <option value="gemini">Gemini (AI Studio)</option>
                        <option value="openai_compat">OpenAI 兼容</option>
                      </select>
                    </div>

                    <div className="settings-field">
                      <div className="settings-field-label-row">
                        <label className="settings-field-label" htmlFor="settings-corr-model">
                          独立模型名称
                        </label>
                        <SourceTag source={snapshot.correction.model_source} fallback="留空继承" />
                      </div>
                      <input
                        id="settings-corr-model"
                        className="settings-input font-mono-code"
                        type="text"
                        value={draft.correctionModel}
                        disabled={isFieldLocked(snapshot.correction.model_source)}
                        placeholder={
                          snapshot.correction.model_effective
                            ? `继承：${snapshot.correction.model_effective}`
                            : "例如 gemini-2.5-pro"
                        }
                        onChange={(e) => updateDraft({ correctionModel: e.target.value })}
                      />
                    </div>

                    <div className="settings-field">
                      <div className="settings-field-label-row">
                        <label className="settings-field-label" htmlFor="settings-corr-url">
                          独立 Base URL
                        </label>
                        <SourceTag source={snapshot.correction.base_url_source} fallback="留空继承" />
                      </div>
                      <input
                        id="settings-corr-url"
                        className="settings-input font-mono-code"
                        type="url"
                        value={draft.correctionBaseUrl}
                        disabled={isFieldLocked(snapshot.correction.base_url_source)}
                        placeholder="留空沿用基础 LLM 地址"
                        onChange={(e) => updateDraft({ correctionBaseUrl: e.target.value })}
                      />
                    </div>

                    <div className="settings-field">
                      <div className="settings-field-label-row">
                        <label className="settings-field-label" htmlFor="settings-corr-key">
                          独立 API Key
                        </label>
                        <SourceTag source={snapshot.correction.api_key_source} fallback="留空继承" />
                      </div>
                      <input
                        id="settings-corr-key"
                        data-testid="input-correction-api-key"
                        data-agent-secret=""
                        className="settings-input font-mono-code"
                        type="password"
                        autoComplete="new-password"
                        value={draft.correctionApiKeyInput}
                        disabled={isFieldLocked(snapshot.correction.api_key_source)}
                        placeholder={
                          snapshot.correction.api_key_configured
                            ? `已配置 (${snapshot.correction.api_key_masked || "••••"}) · 留空保持不变`
                            : "留空自动继承基础 LLM Key"
                        }
                        onChange={(e) => updateDraft({ correctionApiKeyInput: e.target.value })}
                      />
                      {snapshot.correction.api_key_configured ? (
                        <SecretHint
                          configured={snapshot.correction.api_key_configured}
                          masked={snapshot.correction.api_key_masked}
                          emptyNote=""
                        />
                      ) : null}
                    </div>

                    <div className="settings-field settings-field-full">
                      <div className="settings-field-label-row">
                        <label className="settings-field-label" htmlFor="settings-corr-effort">
                          独立推理强度（可选）
                        </label>
                        <SourceTag
                          source={snapshot.correction.reasoning_effort_source}
                          fallback="留空继承"
                        />
                      </div>
                      <select
                        id="settings-corr-effort"
                        className="settings-select"
                        value={draft.correctionReasoningEffort}
                        disabled={isFieldLocked(snapshot.correction.reasoning_effort_source)}
                        onChange={(e) => updateDraft({ correctionReasoningEffort: e.target.value })}
                      >
                        {REASONING_EFFORT_OPTIONS.map((opt) => (
                          <option key={opt.value || "default"} value={opt.value}>
                            {opt.label}
                          </option>
                        ))}
                      </select>
                    </div>
                  </div>

                  <div className="settings-footer-bar">
                    <TestResultInline status={testStatus.correction} />
                    <Button
                      variant="secondary"
                      size="sm"
                      disabled={Boolean(testStatus.correction?.loading)}
                      onClick={() => void runSingleTest("correction")}
                    >
                      <Activity size={13} aria-hidden="true" />
                      <span>测试校对模型</span>
                    </Button>
                  </div>
                </div>
              ) : null}
            </div>
          ) : null}
        </section>
        </fieldset>

        {/* Mobile Bottom Disconnect Strip (retains Phase 0 disconnect ergonomics inside settings) */}
        <div className="settings-mob-disconnect">
          <span className="settings-summary-item">
            <span className="settings-dot" data-tone="ok" />
            <span>已连接个人语音记忆库</span>
          </span>
          <Button
            variant="secondary"
            size="sm"
            data-testid="settings-mobile-disconnect-btn"
            onClick={() => void handleMobileDisconnect()}
          >
            <LogOut size={12} aria-hidden="true" />
            <span>断开连接</span>
          </Button>
        </div>
      </div>

      {/* Right Column: 316px Sticky Effective Pipeline & Actions Inspector */}
      <aside className="settings-sticky-aside" aria-label="生效配置链路总览">
        <div className="settings-panel-card">
          <div className="settings-panel-head">
            <h3 className="settings-panel-title">当前生效处理链路</h3>
            <span className="settings-source-tag">{isDirty ? "草稿预览中" : "已热生效"}</span>
          </div>

          <div className="settings-pipe-flow">
            <div className="settings-pipe-node">
              <span className="settings-pipe-icon" data-ready="true">
                <Check size={11} aria-hidden="true" />
              </span>
              <div className="settings-pipe-body">
                <div className="settings-pipe-label">入库收件箱</div>
                <div className="settings-pipe-val">双轨切片与归档</div>
                <div className="settings-pipe-sub">SQLite WAL + Ogg Opus</div>
              </div>
            </div>

            <div className="settings-pipe-node">
              <span className="settings-pipe-icon" data-ready={asrReady ? "true" : "false"}>
                {asrReady ? <Check size={11} aria-hidden="true" /> : <X size={11} aria-hidden="true" />}
              </span>
              <div className="settings-pipe-body">
                <div className="settings-pipe-label">01 转写引擎</div>
                <div className="settings-pipe-val">{asrModeLabel(draft.asrMode)}</div>
                <div className="settings-pipe-sub">
                  {draft.asrMode === "local_infer"
                    ? `${mergedNode?.device || "局域网节点"} · 零云端费`
                    : draft.asrMode === "seed_asr"
                      ? snapshot.seed_asr.api_key_configured || draft.seedAsrApiKeyInput.trim()
                        ? "火山引擎 · 密钥已脱敏"
                        : "待填写火山引擎密钥"
                      : draft.asrMode === "disabled"
                        ? "仅归档，待后续补转写"
                        : "旧版引擎运行中，可选新模式迁移或停用"}
                </div>
              </div>
            </div>

            <div className="settings-pipe-node">
              <span className="settings-pipe-icon" data-ready={llmReady ? "true" : "false"}>
                {llmReady ? <Check size={11} aria-hidden="true" /> : <X size={11} aria-hidden="true" />}
              </span>
              <div className="settings-pipe-body">
                <div className="settings-pipe-label">02 基础 LLM</div>
                <div className="settings-pipe-val">{draft.llmModel.trim() || "未配置"}</div>
                <div className="settings-pipe-sub">
                  {llmProviderLabel(draft.llmProvider)} · 纪要与简报
                </div>
              </div>
            </div>

            <div className="settings-pipe-node">
              <span className="settings-pipe-icon" data-ready={corrReady ? "true" : "false"}>
                {corrReady ? <Check size={11} aria-hidden="true" /> : <X size={11} aria-hidden="true" />}
              </span>
              <div className="settings-pipe-body">
                <div className="settings-pipe-label">03 校对增强</div>
                <div className="settings-pipe-val">{correctionModeLabel(draft.correctionMode)}</div>
                <div className="settings-pipe-sub">
                  {draft.correctionMode === "audio_grounded"
                    ? draft.correctionAudioMode === "auto"
                      ? "自动全量音频复听"
                      : "会话页按需手动复听"
                    : draft.correctionMode === "text_sparse"
                      ? "热词稀疏纠错"
                      : "保留原始逐字稿"}
                </div>
              </div>
            </div>
          </div>

          <div className="settings-panel-foot">
            <span className="settings-source-tag">优先级：ENV &gt; Web &gt; YAML</span>
            <Button
              variant="secondary"
              size="sm"
              disabled={testingAll}
              onClick={() => void handleTestAll()}
            >
              {testingAll ? "自检中…" : "全链路自检"}
            </Button>
          </div>
        </div>

        <div className="settings-panel-card" data-testid="settings-changes-panel">
          <div className="settings-panel-head">
            <h3 className="settings-panel-title">
              {isDirty ? `待保存变更（${diffs.length} 项）` : "变更状态"}
            </h3>
            {isDirty ? <span className="settings-dot" data-tone="danger" /> : null}
          </div>

          {isDirty ? (
            <ul className="settings-diff-list" data-testid="settings-diff-list">
              {diffs.map((item) => (
                <li key={item.key} className="settings-diff-item">
                  <strong>{item.label}</strong>：{item.value}
                </li>
              ))}
            </ul>
          ) : (
            <div className="settings-field-hint">
              当前表单与服务端运行中配置完全一致。修改左侧任意项将在此实时预览差异。
            </div>
          )}

          <div className="settings-aside-actions">
            <Button
              variant="secondary"
              size="sm"
              className="settings-btn-revert"
              disabled={!isDirty || saving}
              onClick={handleRevert}
              data-testid="settings-revert-btn"
            >
              还原
            </Button>
            <Button
              variant="primary"
              size="sm"
              className="settings-btn-save"
              disabled={!isDirty || saving}
              onClick={() => void handleSave()}
              data-testid="settings-save-btn"
            >
              {saving ? "保存中…" : "保存并立即生效"}
            </Button>
          </div>
        </div>
      </aside>

      {/* Narrow / Mobile Floating Unsaved Bar */}
      <div
        className="settings-floating-bar-wrap"
        data-visible={isDirty ? "true" : "false"}
        aria-hidden={!isDirty}
      >
        <div className="settings-floating-bar" role="region" aria-label="未保存修改操作条">
          <div className="settings-floating-info">
            <span className="settings-dot" data-tone="danger" />
            <span>已改 {diffs.length} 项</span>
          </div>
          <div className="settings-floating-actions">
            <button
              type="button"
              className="settings-island-ghost"
              disabled={saving}
              onClick={handleRevert}
            >
              还原
            </button>
            <button
              type="button"
              className="settings-island-primary"
              disabled={saving}
              onClick={() => void handleSave()}
            >
              {saving ? "保存中…" : "保存生效"}
            </button>
          </div>
        </div>
      </div>
    </div>
  );
}
