import { Headphones, SlidersHorizontal, Upload } from "lucide-react";
import { useEffect, useState } from "react";
import { useShell } from "@/app/shell-context";
import { Badge, Button, Card } from "@/components/ui";
import { listSessions } from "@/lib/api";
import { useRouter } from "@/lib/router";
import type { SessionSummary } from "@/lib/types";

export interface SessionsPageProps {
  sessionId?: string;
}

function formatLocalDateTime(iso: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  const y = d.getFullYear();
  const m = String(d.getMonth() + 1).padStart(2, "0");
  const day = String(d.getDate()).padStart(2, "0");
  const hh = String(d.getHours()).padStart(2, "0");
  const mm = String(d.getMinutes()).padStart(2, "0");
  return `${y}-${m}-${day} ${hh}:${mm}`;
}

function formatDuration(ms: number): string {
  const totalSec = Math.max(0, Math.round(ms / 1000));
  const min = Math.floor(totalSec / 60);
  const sec = totalSec % 60;
  return `${String(min).padStart(2, "0")}:${String(sec).padStart(2, "0")}`;
}

/**
 * Phase 0 workspace landing view for `#/sessions` and `#/sessions/:id`.
 *
 * Phase 1 (#131) ownership boundary:
 * - Replace this file and add siblings inside `src/features/sessions/`.
 * - Inject the full session list into the left rail via `useRegisterRailSlot("memories", <SessionRailList />)`.
 * - Hide the mobile bottom dock when entering session detail with `useHideMobileBottomNav(Boolean(sessionId))`.
 */
export function SessionsPage({ sessionId }: SessionsPageProps) {
  const { navigate } = useRouter();
  const { capabilities, openUploadDrawer } = useShell();
  const [sessions, setSessions] = useState<SessionSummary[]>([]);
  const [loaded, setLoaded] = useState(false);

  useEffect(() => {
    let cancelled = false;
    void (async () => {
      try {
        const res = await listSessions({ limit: 10 });
        if (!cancelled) {
          setSessions(res.sessions ?? []);
          setLoaded(true);
        }
      } catch {
        if (!cancelled) setLoaded(true);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, []);

  const activeSession = sessionId
    ? sessions.find((s) => s.session_id === sessionId) ?? null
    : sessions[0] ?? null;

  return (
    <div className="mx-auto max-w-[960px]">
      {activeSession ? (
        <div className="grid grid-cols-1 gap-8 lg:grid-cols-[1.05fr_0.95fr]">
          <div>
            <h1 className="m-0 mb-2 text-2xl font-semibold leading-[1.3] tracking-[-0.02em] text-[var(--color-text)]">
              {activeSession.title || "未命名会话"}
            </h1>
            <div className="tabular-nums mb-5 flex flex-wrap items-center gap-2 text-xs text-[var(--color-text-muted)]">
              <span>{formatLocalDateTime(activeSession.started_at)}</span>
              <span>·</span>
              <span>时长 {formatDuration(activeSession.duration_ms)}</span>
              <span>·</span>
              <Badge tone={activeSession.status === "done" ? "ok" : "neutral"}>
                {activeSession.status === "done" ? "已整理" : activeSession.status}
              </Badge>
            </div>
            <div className="mb-2.5 text-xs font-semibold tracking-[0.02em] text-[var(--color-text-muted)]">
              AI 纪要预览
            </div>
            <p className="m-0 text-sm leading-[1.7] text-[var(--color-text-secondary)]">
              {activeSession.summary_preview || "暂无纪要预览；完整纪要、行动项与逐字稿同步回放将在 Phase 1（#131）接入。"}
            </p>
          </div>

          <Card tone="wash">
            <div className="mb-3 text-xs font-semibold tracking-[0.02em] text-[var(--color-text-muted)]">
              逐字稿与音频同步槽位（Phase 1 #131）
            </div>
            <p className="m-0 text-[13.5px] leading-relaxed text-[var(--color-text-secondary)]">
              当前会话 ID：<span className="font-mono-code text-[var(--color-text)]">{activeSession.session_id}</span>。
              Phase 0 已完成统一音频 Cookie 鉴权、单侧栏列表槽位与移动端底栏协同 Hook。
            </p>
          </Card>
        </div>
      ) : (
        <div className="mx-auto max-w-[780px]">
          <div className="mb-1.5 flex items-center gap-2 text-xs text-[var(--color-text-muted)]">
            <Headphones size={14} className="text-[var(--color-text-secondary)]" />
            <span className="font-mono-code">{sessionId ? `#/sessions/${sessionId}` : "#/sessions"}</span>
            <span>·</span>
            <span>会话记忆工作台</span>
          </div>

          <h1 className="m-0 mb-2 text-[24px] font-semibold leading-[1.3] tracking-[-0.02em] text-[var(--color-text)]">
            {loaded ? "你的语音记忆库已就绪" : "正在读取会话记忆…"}
          </h1>
          <p className="m-0 mb-6 text-sm leading-[1.7] text-[var(--color-text-secondary)]">
            当前服务端尚未入库录音会话。你可以随时点击右上角或侧栏底部的「上传」导入音频，或先完成语音转写与大模型方案配置。
          </p>

          <div className="mb-7 flex flex-wrap items-center gap-2.5">
            <Button variant="pill" size="md" onClick={openUploadDrawer}>
              <Upload size={14} />
              <span>上传音频</span>
            </Button>
            <Button
              variant="secondary"
              size="md"
              onClick={() => void navigate({ route: "settings" })}
            >
              <SlidersHorizontal size={14} />
              <span>前往方案配置</span>
            </Button>
          </div>

          <div className="border-t border-[var(--color-separator)]">
            <div className="flex items-center justify-between gap-4 border-b border-[var(--color-separator)] px-1 py-3.5">
              <div>
                <div className="text-sm font-medium text-[var(--color-text)]">语音转写引擎（ASR）</div>
                <div className="mt-0.5 text-[12.5px] text-[var(--color-text-muted)]">
                  {capabilities?.asr_configured
                    ? `已配置后端：${capabilities.asr_backend || "可用"}`
                    : "尚未配置，音频将先进入收件箱队列等待转写"}
                </div>
              </div>
              <Badge tone={capabilities?.asr_configured ? "ok" : "warn"}>
                {capabilities?.asr_configured ? "已就绪" : "待配置"}
              </Badge>
            </div>

            <div className="flex items-center justify-between gap-4 border-b border-[var(--color-separator)] px-1 py-3.5">
              <div>
                <div className="text-sm font-medium text-[var(--color-text)]">AI 纪要与稀疏校对（LLM）</div>
                <div className="mt-0.5 text-[12.5px] text-[var(--color-text-muted)]">
                  {capabilities?.llm_configured
                    ? "已启用云端大语言模型摘要与校对"
                    : "尚未配置 LLM，转写后仅保留逐字稿"}
                </div>
              </div>
              <Badge tone={capabilities?.llm_configured ? "ok" : "neutral"}>
                {capabilities?.llm_configured ? "已启用" : "未配置"}
              </Badge>
            </div>

            <div className="flex items-center justify-between gap-4 border-b border-[var(--color-separator)] px-1 py-3.5">
              <div>
                <div className="text-sm font-medium text-[var(--color-text)]">服务端版本与时区</div>
                <div className="tabular-nums mt-0.5 text-[12.5px] text-[var(--color-text-muted)]">
                  {capabilities?.version || "dev"} · {capabilities?.timezone || "UTC"}
                </div>
              </div>
              <Badge tone="ok">Phase 0 就绪</Badge>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
