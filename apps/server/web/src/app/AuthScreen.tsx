import { AlertTriangle, Eye, EyeOff, Headphones, Lock } from "lucide-react";
import { useState, type FormEvent } from "react";
import { BrandLogo, Checkbox } from "@/components/ui";
import {
  ApiClientError,
  getRememberPreference,
  verifyTokenAndConnect,
} from "@/lib/api";
import type { Capabilities } from "@/lib/types";

export interface AuthScreenProps {
  initialError?: string;
  onAuthenticated: (capabilities: Capabilities) => void;
}

/**
 * Standalone Split Authentication Screen (Selected Artideck Variant C: 42% mist left / 58% white form).
 * Completely isolates the shell & navigation until token authentication succeeds.
 */
export function AuthScreen({ initialError = "", onAuthenticated }: AuthScreenProps) {
  const [token, setToken] = useState("");
  const [showToken, setShowToken] = useState(false);
  const [remember, setRemember] = useState<boolean>(() => getRememberPreference());
  const [error, setError] = useState(initialError);
  const [submitting, setSubmitting] = useState(false);

  const storageDescription = remember
    ? "已勾选：令牌保存在本机浏览器（localStorage），下次打开免重复输入；建议仅在个人设备上启用。"
    : "未勾选：令牌仅在当前标签页生效（sessionStorage），关闭标签页后自动清除，适合共享或临时设备。";

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmed = token.trim();
    if (!trimmed) {
      setError("请输入访问令牌后再连接。");
      return;
    }

    setSubmitting(true);
    setError("");
    try {
      const capabilities = await verifyTokenAndConnect(trimmed, remember);
      onAuthenticated(capabilities);
    } catch (err) {
      if (err instanceof ApiClientError) {
        setError(err.message);
      } else {
        setError("连接验证失败，请检查网络或服务端状态后重试。");
      }
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <div className="min-h-screen w-full bg-[var(--color-canvas)] md:grid md:grid-cols-[42%_58%]">
      {/* Left 42% mist-gray editorial intro (desktop) */}
      <aside className="hidden md:flex md:flex-col md:justify-between border-r border-[var(--color-separator)] bg-[var(--color-rail)] px-12 py-14">
        <div>
          <div className="inline-flex items-center gap-2.5">
            <BrandLogo size={36} />
            <span className="text-[19px] font-semibold tracking-[-0.02em] text-[var(--color-text)]">
              heard
            </span>
          </div>

          <h2 className="mt-6 mb-2.5 text-[24px] font-semibold leading-[1.35] tracking-[-0.02em] text-[var(--color-text)]">
            只属于你自己的
            <br />
            离线语音记忆工作台
          </h2>
          <p className="m-0 text-sm leading-[1.7] text-[var(--color-text-secondary)]">
            所有录音、转写逐字稿、说话人声纹与 AI 纪要均保存在你的个人服务器，仅凭访问令牌解锁。
          </p>

          <div className="mt-8 flex flex-col gap-4.5">
            <div className="flex items-start gap-3">
              <span className="inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-[7px] border border-[var(--color-separator)] bg-[var(--color-canvas)] text-[var(--color-text)]">
                <Lock size={14} aria-hidden="true" />
              </span>
              <div>
                <div className="text-[13.5px] font-semibold text-[var(--color-text)]">认证隔离</div>
                <div className="mt-0.5 text-[12.5px] text-[var(--color-text-secondary)]">
                  未登录状态下完全隐藏导航、会话与配置界面
                </div>
              </div>
            </div>

            <div className="flex items-start gap-3">
              <span className="inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-[7px] border border-[var(--color-separator)] bg-[var(--color-canvas)] text-[var(--color-text)]">
                <Headphones size={14} aria-hidden="true" />
              </span>
              <div>
                <div className="text-[13.5px] font-semibold text-[var(--color-text)]">即开即读</div>
                <div className="mt-0.5 text-[12.5px] text-[var(--color-text-secondary)]">
                  验证通过后直接落地「会话记忆」并支持 URL 路由恢复
                </div>
              </div>
            </div>
          </div>
        </div>

        <div className="text-xs text-[var(--color-text-muted)]">
          单二进制零外部 CDN · 严格 CSP 保护
        </div>
      </aside>

      {/* Right 58% pure-white form panel (collapses cleanly to centered single-column on mobile) */}
      <main className="flex min-h-screen w-full items-center justify-center px-5 py-10 sm:px-12">
        <div className="w-full max-w-[380px]">
          <div className="mb-4 inline-flex items-center gap-2.5 md:hidden">
            <BrandLogo size={34} />
            <span className="text-[19px] font-semibold tracking-[-0.02em] text-[var(--color-text)]">
              heard
            </span>
          </div>

          <h1 className="m-0 mb-1.5 text-[22px] font-semibold leading-[1.3] tracking-[-0.02em] text-[var(--color-text)]">
            连接个人语音记忆库
          </h1>
          <p className="m-0 mb-6 text-sm leading-[1.6] text-[var(--color-text-secondary)]">
            未登录前不加载任何控制台导航与历史数据。输入服务端访问令牌即可继续。
          </p>

          {error ? (
            <div
              role="alert"
              data-testid="auth-error-banner"
              className="mb-5 flex items-start gap-2.5 rounded-[var(--radius-md)] border border-[var(--color-danger-border)] bg-[var(--color-danger-bg)] px-3.5 py-2.5 text-[13px] leading-[1.5] text-[var(--color-danger)]"
            >
              <AlertTriangle size={15} className="mt-0.5 shrink-0" aria-hidden="true" />
              <span>{error}</span>
            </div>
          ) : null}

          <form onSubmit={handleSubmit} noValidate>
            <div className="mb-2 flex items-center justify-between text-[13px] font-medium text-[var(--color-text)]">
              <label htmlFor="heard-auth-token">访问令牌</label>
              <span className="font-mono-code text-xs font-normal text-[var(--color-text-muted)]">
                HEARD_AUTH_TOKEN
              </span>
            </div>

            <div className="flex h-11 items-center rounded-[var(--radius-md)] border border-[var(--color-border)] bg-[var(--color-canvas)] pl-3 pr-1.5 transition-colors duration-150 focus-within:border-[var(--color-accent)]">
              <input
                id="heard-auth-token"
                name="auth_token"
                type={showToken ? "text" : "password"}
                value={token}
                onChange={(e) => setToken(e.target.value)}
                placeholder="输入服务端访问令牌"
                autoComplete="current-password"
                autoFocus
                data-agent-secret=""
                className="font-mono-code min-w-0 flex-1 border-0 bg-transparent text-sm text-[var(--color-text)] outline-none placeholder:text-[var(--color-text-muted)]"
              />
              <button
                type="button"
                aria-label={showToken ? "隐藏令牌" : "显示令牌"}
                onClick={() => setShowToken((v) => !v)}
                className="inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-[6px] border-0 bg-transparent text-[var(--color-text-muted)] hover:bg-[var(--color-surface-hover)] hover:text-[var(--color-text)] cursor-pointer"
              >
                {showToken ? <EyeOff size={16} /> : <Eye size={16} />}
              </button>
            </div>

            <div className="mt-4 mb-5.5 rounded-[var(--radius-md)] bg-[var(--color-rail)] px-3.5 py-3">
              <Checkbox
                id="heard-remember-token"
                checked={remember}
                onCheckedChange={(next) => setRemember(next)}
                label="在这台设备上记住登录状态"
                description={storageDescription}
              />
            </div>

            <button
              type="submit"
              disabled={submitting}
              className="inline-flex h-11 w-full items-center justify-center gap-2 rounded-full border-0 bg-[var(--color-accent)] text-sm font-medium text-white transition-[background-color,transform] duration-150 hover:bg-[var(--color-accent-hover)] active:scale-[0.985] disabled:opacity-60 cursor-pointer"
            >
              <Lock size={15} aria-hidden="true" />
              <span>{submitting ? "正在验证…" : "验证并进入控制台"}</span>
            </button>
          </form>

          <div className="mt-4.5 text-xs text-[var(--color-text-muted)]">
            本地单二进制自托管 · 同源加密 Cookie 音频鉴权
          </div>
        </div>
      </main>
    </div>
  );
}
