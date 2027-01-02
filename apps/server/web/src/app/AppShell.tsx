import {
  AlertTriangle,
  BarChart3,
  BookOpen,
  ChevronRight,
  Coins,
  Command as CommandIcon,
  Headphones,
  Inbox,
  LogOut,
  PanelLeft,
  Search,
  Server,
  Settings,
  SlidersHorizontal,
  Tag,
  Upload,
  Users,
} from "lucide-react";
import { Suspense, lazy, useEffect, useState, type ReactNode } from "react";
import { BrandLogo, CommandMenu, ConfirmDialog } from "@/components/ui";
import {
  listHotwords,
  listSessions,
  listSpeakers,
  listVoiceprintClusters,
} from "@/lib/api";
import { cn } from "@/lib/cn";
import {
  SETTINGS_WORKSPACE_TABS,
  getRouteDefinition,
  isSettingsWorkspaceRoute,
  useRouter,
} from "@/lib/router";
import { useGlobalShortcuts } from "@/lib/shortcuts";
import { notify } from "@/lib/toast";
import type {
  RailTab,
  RouteId,
  SessionSummary,
  SpeakerDirectoryItem,
} from "@/lib/types";
import { useUnsavedChangesContext } from "@/lib/unsaved";
const UploadDrawer = lazy(() =>
  import("@/features/upload").then((m) => ({ default: m.UploadDrawer })),
);
import { useMobileChrome, useRailSlots, useShell } from "./shell-context";

interface RailSummaryState {
  sessions: SessionSummary[];
  speakers: SpeakerDirectoryItem[];
  unmatchedClustersCount: number;
  hotwordsCount: number;
  loaded: boolean;
}

function formatShortTime(iso: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return d.toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit", hour12: false });
}

function formatDurationMMSS(ms: number): string {
  const totalSec = Math.max(0, Math.round(ms / 1000));
  const mins = Math.floor(totalSec / 60);
  const secs = totalSec % 60;
  return `${String(mins).padStart(2, "0")}:${String(secs).padStart(2, "0")}`;
}

function dateBucketLabel(iso: string): string {
  if (!iso) return "更早";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "更早";
  const now = new Date();
  const startOfToday = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime();
  const startOfTarget = new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();
  const diffDays = Math.round((startOfToday - startOfTarget) / 86_400_000);
  if (diffDays === 0) return "今天";
  if (diffDays === 1) return "昨天";
  return `${d.getMonth() + 1} 月 ${d.getDate()} 日`;
}

function settingsTabIcon(id: string) {
  switch (id) {
    case "settings":
      return <SlidersHorizontal size={14} />;
    case "usage":
      return <Coins size={14} />;
    case "ops":
      return <Server size={14} />;
    case "hotwords":
      return <Tag size={14} />;
    default:
      return null;
  }
}

export interface AppShellProps {
  children: ReactNode;
}

/**
 * Single-rail desktop shell (Variant A: Classic Direction C) +
 * iOS 27 Liquid Glass bottom capsule mobile shell (Variant B).
 * Strictly single sidebar on desktop, zero horizontal overflow on 390x844 mobile.
 */
export function AppShell({ children }: AppShellProps) {
  const { state, navigate } = useRouter();
  const {
    capabilities,
    pendingDraftsCount,
    railTab,
    setRailTab,
    railCollapsed,
    toggleRail,
    railSearch,
    setRailSearch,
    railFilterOpen,
    setRailFilterOpen,
    uploadOpen,
    openUploadDrawer,
    closeUploadDrawer,
    disconnect,
  } = useShell();
  const { bottomNavHidden } = useMobileChrome();
  const railSlots = useRailSlots();
  const { pendingPrompt, confirmLeave, cancelLeave } = useUnsavedChangesContext();

  const [cmdOpen, setCmdOpen] = useState(false);
  const [railData, setRailData] = useState<RailSummaryState>({
    sessions: [],
    speakers: [],
    unmatchedClustersCount: 0,
    hotwordsCount: 0,
    loaded: false,
  });

  // Lightweight sidebar data fetch for Phase 0 default rail slots.
  // Phase 1 modules can override each tab via useRegisterRailSlot().
  useEffect(() => {
    let cancelled = false;
    void (async () => {
      const [sessRes, spkRes, clusterRes, hwRes] = await Promise.allSettled([
        listSessions({ limit: 20 }),
        listSpeakers(),
        listVoiceprintClusters(),
        listHotwords(),
      ]);
      if (cancelled) return;
      setRailData({
        sessions: sessRes.status === "fulfilled" ? sessRes.value.sessions ?? [] : [],
        speakers: spkRes.status === "fulfilled" ? spkRes.value.speakers ?? [] : [],
        unmatchedClustersCount:
          clusterRes.status === "fulfilled"
            ? (clusterRes.value.clusters?.length ?? clusterRes.value.total_unmatched ?? 0)
            : 0,
        hotwordsCount: hwRes.status === "fulfilled" ? (hwRes.value.hotwords?.length ?? 0) : 0,
        loaded: true,
      });
    })();
    return () => {
      cancelled = true;
    };
  }, [state.route]);

  useGlobalShortcuts({
    enabled: true,
    onToggleCommandMenu: () => setCmdOpen((prev) => !prev),
    onEscape: () => {
      if (cmdOpen) setCmdOpen(false);
      else if (uploadOpen) closeUploadDrawer();
    },
  });

  const routeDef = getRouteDefinition(state.route);
  const inSettingsWorkspace = isSettingsWorkspaceRoute(state.route);
  const showAsrBanner = Boolean(capabilities && !capabilities.asr_configured && state.route !== "settings");
  const budgetTripped = Boolean(capabilities?.budget?.tripped);

  function handleSelectRailTab(tab: RailTab) {
    setRailTab(tab);
    if (tab === "memories") {
      void navigate({ route: "sessions" });
    } else if (tab === "digests") {
      void navigate({ route: "digests" });
    } else if (tab === "people") {
      void navigate({ route: "speakers" });
    }
  }

  function handleNavigateRoute(route: RouteId) {
    if (route === "upload") {
      openUploadDrawer();
      return;
    }
    void navigate({ route });
  }

  async function handleDisconnect() {
    await disconnect();
    notify.info("已断开当前连接");
  }

  const normalizedSearch = railSearch.trim().toLowerCase();
  const filteredSessions = railData.sessions.filter(
    (s) => !normalizedSearch || s.title.toLowerCase().includes(normalizedSearch),
  );

  // Group sessions by calendar day label preserving server order.
  const groupedSessions: Array<{ label: string; items: SessionSummary[] }> = [];
  for (const s of filteredSessions) {
    const label = dateBucketLabel(s.started_at);
    const last = groupedSessions[groupedSessions.length - 1];
    if (last && last.label === label) {
      last.items.push(s);
    } else {
      groupedSessions.push({ label, items: [s] });
    }
  }

  const mobileTitle = inSettingsWorkspace
    ? "设置与运维"
    : state.route === "drafts"
      ? "草稿审阅"
      : railTab === "digests"
        ? "简报"
        : railTab === "people"
          ? "人物"
          : "记忆";

  return (
    <div className="flex h-screen w-full overflow-hidden bg-[var(--color-canvas)]">
      {/* Desktop Single Mist Rail (Variant A — unified 12px horizontal alignment grid) */}
      <aside
        aria-label="主导航侧栏"
        data-collapsed={railCollapsed ? "true" : "false"}
        className="heard-rail hidden md:flex md:flex-col h-full overflow-hidden border-r border-[var(--color-separator)] bg-[var(--color-rail)]"
      >
        {/* Rail Header — 12px horizontal padding */}
        <div className="flex h-[52px] shrink-0 items-center justify-between px-3">
          <button
            type="button"
            onClick={() => handleSelectRailTab("memories")}
            className="inline-flex items-center gap-2 border-0 bg-transparent p-0 text-[15px] font-semibold tracking-[-0.015em] text-[var(--color-text)] cursor-pointer"
          >
            <BrandLogo size={24} />
            <span>heard</span>
          </button>

          <div className="flex items-center gap-0.5">
            <button
              type="button"
              title={pendingDraftsCount > 0 ? `草稿审阅 (${pendingDraftsCount})` : "草稿审阅"}
              aria-label={pendingDraftsCount > 0 ? `草稿审阅，${pendingDraftsCount} 条待审` : "草稿审阅"}
              data-active={state.route === "drafts" ? "true" : "false"}
              aria-current={state.route === "drafts" ? "page" : undefined}
              onClick={() => void navigate({ route: "drafts" })}
              className="heard-rail-icon-btn"
            >
              <Inbox size={16} />
              {pendingDraftsCount > 0 ? (
                <span
                  data-testid="rail-drafts-badge"
                  className="tabular-nums absolute top-[3px] right-[3px] min-w-[15px] h-[15px] rounded-full bg-[var(--color-live)] px-1 text-center text-[10px] font-semibold leading-[15px] text-white"
                >
                  {pendingDraftsCount > 99 ? "99+" : pendingDraftsCount}
                </span>
              ) : null}
            </button>

            <button
              type="button"
              title="系统设置与运维"
              aria-label="系统设置与运维"
              data-active={inSettingsWorkspace ? "true" : "false"}
              aria-current={inSettingsWorkspace ? "page" : undefined}
              onClick={() => void navigate({ route: "settings" })}
              className="heard-rail-icon-btn"
            >
              <Settings size={16} />
            </button>
          </div>
        </div>

        {/* 3-Segment Primary Switcher — exact 12px inset */}
        <div className="shrink-0 px-3 pt-0.5 pb-2.5">
          <div
            role="tablist"
            aria-label="主视图切换"
            className="heard-segmented"
          >
            {(
              [
                { id: "memories", label: "记忆" },
                { id: "digests", label: "简报" },
                { id: "people", label: "人物" },
              ] as const
            ).map((tab) => {
              const active = railTab === tab.id;
              return (
                <button
                  key={tab.id}
                  type="button"
                  role="tab"
                  aria-selected={active}
                  onClick={() => handleSelectRailTab(tab.id)}
                  className="heard-segmented-tab"
                >
                  {tab.label}
                </button>
              );
            })}
          </div>
        </div>

        {/* Integrated full-width search + filter bar when on 记忆 — flush 12px edges */}
        {railTab === "memories" ? (
          <div className="shrink-0 px-3 pb-2.5">
            <div className="flex h-[34px] w-full items-center gap-1.5 rounded-[var(--radius-md)] border border-[var(--color-separator)] bg-white/85 pl-2.5 pr-1 transition-colors duration-150 focus-within:border-[var(--color-border-strong)] focus-within:bg-[var(--color-canvas)]">
              <Search size={14} className="shrink-0 text-[var(--color-text-muted)]" aria-hidden="true" />
              <input
                type="text"
                value={railSearch}
                onChange={(e) => setRailSearch(e.target.value)}
                placeholder="搜索记忆…"
                aria-label="搜索记忆"
                data-heard-search-input=""
                className="min-w-0 flex-1 border-0 bg-transparent text-[13px] text-[var(--color-text)] outline-none placeholder:text-[var(--color-text-muted)]"
              />
              <span className="h-3.5 w-px shrink-0 bg-[var(--color-separator)]" aria-hidden="true" />
              <button
                type="button"
                title="筛选条件"
                aria-label="筛选条件"
                aria-pressed={railFilterOpen}
                onClick={() => setRailFilterOpen(!railFilterOpen)}
                className={cn(
                  "inline-flex h-[26px] w-[26px] shrink-0 items-center justify-center rounded-[6px] border-0 transition-colors duration-150 cursor-pointer",
                  railFilterOpen
                    ? "bg-[var(--color-accent-soft)] text-[var(--color-text)]"
                    : "bg-transparent text-[var(--color-text-secondary)] hover:bg-[var(--color-surface-hover)] hover:text-[var(--color-text)]",
                )}
              >
                <SlidersHorizontal size={13} />
              </button>
            </div>
          </div>
        ) : null}

        {/* Rail Scrollable Body / Injected Slot — exact 12px inset */}
        <div className="heard-scroll flex-1 overflow-y-auto px-3 pb-3">
          {railSlots[railTab] ? (
            railSlots[railTab]
          ) : railTab === "memories" ? (
            <div>
              {groupedSessions.length > 0 ? (
                groupedSessions.map((group) => (
                  <div key={group.label}>
                    <div className="px-1 pt-2.5 pb-1 text-[11px] font-semibold text-[var(--color-text-muted)]">
                      {group.label}
                    </div>
                    {group.items.map((item) => {
                      const activeSessionId =
                        state.sessionId ?? filteredSessions[0]?.session_id;
                      const active =
                        state.route === "sessions" && activeSessionId === item.session_id;
                      return (
                        <button
                          key={item.session_id}
                          type="button"
                          data-active={active ? "true" : "false"}
                          aria-current={active ? "page" : undefined}
                          onClick={() =>
                            void navigate({ route: "sessions", sessionId: item.session_id })
                          }
                          className="heard-rail-item"
                        >
                          <div
                            className={cn(
                              "truncate text-[13px] text-[var(--color-text)]",
                              active ? "font-semibold" : "font-medium",
                            )}
                          >
                            {item.title || "未命名会话"}
                          </div>
                          <div className="tabular-nums flex items-center gap-1.5 text-xs text-[var(--color-text-muted)]">
                            <span>{formatShortTime(item.started_at)}</span>
                            <span>·</span>
                            <span>{formatDurationMMSS(item.duration_ms)}</span>
                          </div>
                        </button>
                      );
                    })}
                  </div>
                ))
              ) : (
                <div className="rounded-[var(--radius-md)] border border-dashed border-[var(--color-border)] bg-white/55 px-3 py-4 text-center text-xs leading-relaxed text-[var(--color-text-muted)]">
                  {railData.loaded
                    ? normalizedSearch
                      ? "没有匹配的会话记录"
                      : "暂无会话记忆，点击下方「上传」导入音频"
                    : "正在加载会话…"}
                </div>
              )}
            </div>
          ) : railTab === "digests" ? (
            <div>
              <button
                type="button"
                data-active={state.route === "stats" ? "true" : "false"}
                aria-current={state.route === "stats" ? "page" : undefined}
                onClick={() => void navigate({ route: "stats" })}
                className="heard-rail-shortcut"
              >
                <span className="inline-flex items-center gap-2">
                  <BarChart3
                    size={15}
                    className={
                      state.route === "stats"
                        ? "text-[var(--color-text)]"
                        : "text-[var(--color-text-secondary)]"
                    }
                  />
                  <span>统计看板</span>
                </span>
                <ChevronRight size={14} className="text-[var(--color-text-muted)]" />
              </button>

              <div className="px-1 pt-2 pb-1 text-[11px] font-semibold text-[var(--color-text-muted)]">
                记忆简报
              </div>
              {(() => {
                const dailyActive =
                  state.route === "digests" && (state.query.period ?? "daily") === "daily";
                const weeklyActive =
                  state.route === "digests" && state.query.period === "weekly";
                return (
                  <>
                    <button
                      type="button"
                      data-active={dailyActive ? "true" : "false"}
                      aria-current={dailyActive ? "page" : undefined}
                      onClick={() => void navigate({ route: "digests", query: { period: "daily" } })}
                      className="heard-rail-item"
                    >
                      <div
                        className={cn(
                          "truncate text-[13px] text-[var(--color-text)]",
                          dailyActive ? "font-semibold" : "font-medium",
                        )}
                      >
                        每日记忆简报
                      </div>
                      <div className="text-xs text-[var(--color-text-muted)]">
                        按日聚合关键结论与待办
                      </div>
                    </button>
                    <button
                      type="button"
                      data-active={weeklyActive ? "true" : "false"}
                      aria-current={weeklyActive ? "page" : undefined}
                      onClick={() => void navigate({ route: "digests", query: { period: "weekly" } })}
                      className="heard-rail-item"
                    >
                      <div
                        className={cn(
                          "truncate text-[13px] text-[var(--color-text)]",
                          weeklyActive ? "font-semibold" : "font-medium",
                        )}
                      >
                        每周记忆周报
                      </div>
                      <div className="text-xs text-[var(--color-text-muted)]">
                        按周回顾主题与核心参与人
                      </div>
                    </button>
                  </>
                );
              })()}
            </div>
          ) : (
            <div>
              {(() => {
                const clustersActive = state.route === "speakers" && !state.query.id;
                const hotwordsActive = state.route === "hotwords";
                return (
                  <>
                    <button
                      type="button"
                      data-active={clustersActive ? "true" : "false"}
                      aria-current={clustersActive ? "page" : undefined}
                      onClick={() => void navigate({ route: "speakers" })}
                      className="heard-rail-shortcut"
                    >
                      <span className="inline-flex items-center gap-2">
                        <Users
                          size={15}
                          className={
                            clustersActive
                              ? "text-[var(--color-text)]"
                              : "text-[var(--color-text-secondary)]"
                          }
                        />
                        <span>未归属声纹簇</span>
                      </span>
                      <span
                        className={cn(
                          "tabular-nums rounded-full px-1.5 py-0.5 text-[11px]",
                          railData.unmatchedClustersCount > 0
                            ? "bg-[var(--color-live-soft)] font-semibold text-[var(--color-live)]"
                            : "bg-[var(--color-surface-subtle)] text-[var(--color-text-secondary)]",
                        )}
                      >
                        {railData.unmatchedClustersCount}
                      </span>
                    </button>

                    <button
                      type="button"
                      data-active={hotwordsActive ? "true" : "false"}
                      aria-current={hotwordsActive ? "page" : undefined}
                      onClick={() => void navigate({ route: "hotwords" })}
                      className="heard-rail-shortcut"
                    >
                      <span className="inline-flex items-center gap-2">
                        <Tag
                          size={15}
                          className={
                            hotwordsActive
                              ? "text-[var(--color-text)]"
                              : "text-[var(--color-text-secondary)]"
                          }
                        />
                        <span>热词表</span>
                      </span>
                      <span className="tabular-nums rounded-full bg-[var(--color-surface-subtle)] px-1.5 py-0.5 text-[11px] text-[var(--color-text-secondary)]">
                        {railData.hotwordsCount}
                      </span>
                    </button>
                  </>
                );
              })()}

              <div className="px-1 pt-2 pb-1 text-[11px] font-semibold text-[var(--color-text-muted)]">
                已建档说话人
              </div>
              {railData.speakers.length > 0 ? (
                railData.speakers.map((sp) => {
                  const active =
                    state.route === "speakers" && state.query.id === sp.speaker_id;
                  return (
                    <button
                      key={sp.speaker_id}
                      type="button"
                      data-active={active ? "true" : "false"}
                      aria-current={active ? "page" : undefined}
                      onClick={() =>
                        void navigate({ route: "speakers", query: { id: sp.speaker_id } })
                      }
                      className="heard-rail-item"
                    >
                      <div
                        className={cn(
                          "truncate text-[13px] text-[var(--color-text)]",
                          active ? "font-semibold" : "font-medium",
                        )}
                      >
                        {sp.display_name || "未命名"}
                      </div>
                      <div className="tabular-nums text-xs text-[var(--color-text-muted)]">
                        {sp.session_count} 场会话 · {sp.verified_embedding_count} 条声纹
                      </div>
                    </button>
                  );
                })
              ) : (
                <div className="px-2 py-2 text-xs text-[var(--color-text-muted)]">
                  暂无已建档说话人
                </div>
              )}
            </div>
          )}
        </div>

        {/* Rail Footer — clean connection status + primary Upload pill, NO duplicate pending-drafts badge */}
        <div className="shrink-0 border-t border-[var(--color-separator)] px-3 py-2.5">
          <div className="flex items-center justify-between gap-2">
            <button
              type="button"
              title="点击断开当前连接"
              aria-label="已连接，点击断开"
              onClick={() => void handleDisconnect()}
              className="inline-flex items-center gap-1.5 rounded-[6px] border-0 bg-transparent px-1 py-1 text-[12.5px] text-[var(--color-text-secondary)] transition-colors duration-150 hover:bg-[var(--color-surface-hover)] hover:text-[var(--color-text)] cursor-pointer"
            >
              <span className="h-[7px] w-[7px] shrink-0 rounded-full bg-[var(--color-ok)]" />
              <span>已连接</span>
              <LogOut size={12} aria-hidden="true" />
            </button>

            <button
              type="button"
              onClick={openUploadDrawer}
              className="inline-flex h-8 items-center justify-center gap-1.5 rounded-full border-0 bg-[var(--color-accent)] px-3.5 text-[13px] font-medium text-white transition-[background-color,transform] duration-150 hover:bg-[var(--color-accent-hover)] active:scale-[0.98] cursor-pointer"
            >
              <Upload size={13} aria-hidden="true" />
              <span>上传</span>
            </button>
          </div>
        </div>
      </aside>

      {/* Main Right Canvas */}
      <div className="relative flex min-w-0 flex-1 flex-col bg-[var(--color-canvas)]">
        {/* Desktop Single-Line Context Toolbar */}
        <header className="hidden md:flex h-[52px] shrink-0 items-center justify-between gap-3 border-b border-[var(--color-separator)] px-6">
          <div className="flex min-w-0 items-center gap-2.5">
            <button
              type="button"
              title={railCollapsed ? "展开侧栏" : "收起侧栏"}
              aria-label={railCollapsed ? "展开侧栏" : "收起侧栏"}
              onClick={toggleRail}
              className="inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-[var(--radius-sm)] border-0 bg-transparent text-[var(--color-text-secondary)] transition-colors duration-150 hover:bg-[var(--color-surface-hover)] hover:text-[var(--color-text)] cursor-pointer"
            >
              <PanelLeft size={16} />
            </button>
            <span className="truncate text-sm font-semibold text-[var(--color-text)]">
              {routeDef.label}
            </span>
            <span className="font-mono-code shrink-0 rounded-[6px] bg-[var(--color-rail)] px-2 py-0.5 text-xs text-[var(--color-text-muted)]">
              {state.hash}
            </span>
          </div>

          <div className="flex shrink-0 items-center gap-2">
            {railCollapsed ? (
              <button
                type="button"
                onClick={openUploadDrawer}
                className="inline-flex h-8 items-center justify-center gap-1.5 rounded-full border-0 bg-[var(--color-accent)] px-3 text-xs font-medium text-white transition-colors duration-150 hover:bg-[var(--color-accent-hover)] cursor-pointer"
              >
                <Upload size={12} aria-hidden="true" />
                <span>上传音频</span>
              </button>
            ) : null}
            <button
              type="button"
              onClick={() => setCmdOpen(true)}
              className="inline-flex h-8 items-center gap-2 rounded-[var(--radius-sm)] border border-[var(--color-border)] bg-[var(--color-canvas)] px-2.5 text-xs text-[var(--color-text-secondary)] transition-colors duration-150 hover:border-[var(--color-border-strong)] hover:text-[var(--color-text)] cursor-pointer"
            >
              <CommandIcon size={13} aria-hidden="true" />
              <span>快速跳转</span>
              <span className="font-mono-code rounded bg-[var(--color-surface-subtle)] px-1.5 py-0.5 text-[11px] text-[var(--color-text-muted)]">
                ⌘K
              </span>
            </button>
          </div>
        </header>

        {/* Mobile Top Bar (52px, zero horizontal overflow) */}
        <header className="flex md:hidden h-[52px] shrink-0 items-center justify-between gap-2 border-b border-[var(--color-separator)] bg-[var(--color-canvas)] px-3.5">
          <div className="flex min-w-0 items-center gap-2">
            <BrandLogo size={24} />
            <span className="truncate text-base font-semibold tracking-[-0.015em] text-[var(--color-text)]">
              {mobileTitle}
            </span>
          </div>

          <div className="flex shrink-0 items-center gap-1.5">
            <button
              type="button"
              aria-label={pendingDraftsCount > 0 ? `草稿审阅，${pendingDraftsCount} 条待审` : "草稿审阅"}
              data-active={state.route === "drafts" ? "true" : "false"}
              onClick={() => void navigate({ route: "drafts" })}
              className={cn(
                "relative inline-flex h-[38px] w-[38px] items-center justify-center rounded-[9px] border transition-colors duration-150 cursor-pointer",
                state.route === "drafts"
                  ? "border-[rgba(17,19,24,0.09)] bg-[var(--color-rail)] text-[var(--color-text)] shadow-[0_1px_2px_rgba(17,19,24,0.08)]"
                  : "border-transparent bg-transparent text-[var(--color-text-secondary)] hover:bg-[var(--color-surface-hover)] hover:text-[var(--color-text)]",
              )}
            >
              <Inbox size={18} />
              {pendingDraftsCount > 0 ? (
                <span className="tabular-nums absolute top-[5px] right-[5px] min-w-[15px] h-[15px] rounded-full bg-[var(--color-live)] px-1 text-center text-[10px] font-semibold leading-[15px] text-white">
                  {pendingDraftsCount > 99 ? "99+" : pendingDraftsCount}
                </span>
              ) : null}
            </button>

            <button
              type="button"
              aria-label="系统设置与运维"
              data-active={inSettingsWorkspace ? "true" : "false"}
              onClick={() => void navigate({ route: "settings" })}
              className={cn(
                "inline-flex h-[38px] w-[38px] items-center justify-center rounded-[9px] border transition-colors duration-150 cursor-pointer",
                inSettingsWorkspace
                  ? "border-[rgba(17,19,24,0.09)] bg-[var(--color-rail)] text-[var(--color-text)] shadow-[0_1px_2px_rgba(17,19,24,0.08)]"
                  : "border-transparent bg-transparent text-[var(--color-text-secondary)] hover:bg-[var(--color-surface-hover)] hover:text-[var(--color-text)]",
              )}
            >
              <Settings size={18} />
            </button>

            <button
              type="button"
              onClick={openUploadDrawer}
              className="inline-flex h-[34px] items-center gap-1.5 rounded-full border-0 bg-[var(--color-accent)] px-3 text-[13px] font-medium text-white cursor-pointer"
            >
              <Upload size={14} aria-hidden="true" />
              <span>上传</span>
            </button>
          </div>
        </header>

        {/* Mobile Memories Search Bar */}
        {state.route === "sessions" ? (
          <div className="shrink-0 px-3.5 pt-2.5 pb-2 md:hidden">
            <div className="flex h-[38px] w-full items-center gap-2 rounded-[11px] border border-[var(--color-separator)] bg-[var(--color-rail)] pl-3 pr-1.5">
              <Search size={15} className="shrink-0 text-[var(--color-text-muted)]" aria-hidden="true" />
              <input
                type="text"
                value={railSearch}
                onChange={(e) => setRailSearch(e.target.value)}
                placeholder="搜索记忆、说话人…"
                aria-label="搜索记忆"
                className="min-w-0 flex-1 border-0 bg-transparent text-[13.5px] text-[var(--color-text)] outline-none placeholder:text-[var(--color-text-muted)]"
              />
              <button
                type="button"
                aria-label="筛选条件"
                onClick={() => setRailFilterOpen(!railFilterOpen)}
                className="inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-[7px] border-0 bg-transparent text-[var(--color-text-secondary)] cursor-pointer"
              >
                <SlidersHorizontal size={15} />
              </button>
            </div>
          </div>
        ) : null}

        {/* Context-Aware ASR Unconfigured Banner (auto-hidden on #/settings) */}
        {showAsrBanner ? (
          <div
            role="status"
            data-testid="asr-unconfigured-banner"
            className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-[var(--color-warn-border)] bg-[var(--color-warn-bg)] px-4 py-2 text-[12.5px] text-[var(--color-warn)] md:px-6 md:text-[13px]"
          >
            <div className="flex min-w-0 items-center gap-2">
              <AlertTriangle size={15} className="shrink-0" aria-hidden="true" />
              <span>尚未配置语音转写引擎（ASR），新上传的音频将暂存队列等待转写。</span>
            </div>
            <button
              type="button"
              onClick={() => void navigate({ route: "settings" })}
              className="shrink-0 border-0 bg-transparent p-0 text-[12.5px] font-semibold text-[var(--color-warn)] underline underline-offset-3 cursor-pointer md:text-[13px]"
            >
              前往方案配置 →
            </button>
          </div>
        ) : null}

        {/* Daily Budget Tripped Banner */}
        {budgetTripped ? (
          <div
            role="alert"
            data-testid="budget-tripped-banner"
            className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-[var(--color-danger-border)] bg-[var(--color-danger-bg)] px-4 py-2 text-[12.5px] text-[var(--color-danger)] md:px-6 md:text-[13px]"
          >
            <div className="flex min-w-0 items-center gap-2">
              <AlertTriangle size={15} className="shrink-0" aria-hidden="true" />
              <span>
                {capabilities?.budget?.message ||
                  "已触发每日云端预算熔断，云端处理已暂停；可前往「费用与用量」调整预算或手动恢复。"}
              </span>
            </div>
            {state.route !== "usage" ? (
              <button
                type="button"
                onClick={() => void navigate({ route: "usage" })}
                className="shrink-0 border-0 bg-transparent p-0 text-[12.5px] font-semibold text-[var(--color-danger)] underline underline-offset-3 cursor-pointer md:text-[13px]"
              >
                前往费用与用量 →
              </button>
            ) : (
              <span className="shrink-0 text-xs font-medium">已在「费用与用量」预算控制区</span>
            )}
          </div>
        ) : null}

        {/* Settings & Ops 4-item Secondary Horizontal Navigation Bar */}
        {inSettingsWorkspace ? (
          <>
            <nav
              aria-label="系统设置与运维二级导航"
              className="heard-scroll flex h-11 shrink-0 items-center gap-0.5 overflow-x-auto border-b border-[var(--color-separator)] bg-[var(--color-surface-wash)] px-2.5 md:gap-1 md:px-6"
            >
              {SETTINGS_WORKSPACE_TABS.map((tab) => {
                const active = state.route === tab.id;
                return (
                  <button
                    key={tab.id}
                    type="button"
                    data-active={active ? "true" : "false"}
                    aria-current={active ? "page" : undefined}
                    onClick={() => void navigate({ route: tab.id })}
                    className={cn(
                      "heard-subtab inline-flex h-11 shrink-0 items-center gap-1 border-0 bg-transparent px-2 text-[12.5px] transition-colors duration-150 hover:text-[var(--color-text)] cursor-pointer md:gap-1.5 md:px-3 md:text-[13px]",
                      active
                        ? "font-semibold text-[var(--color-text)]"
                        : "font-medium text-[#646975]",
                    )}
                  >
                    {settingsTabIcon(tab.id)}
                    <span>{tab.label}</span>
                  </button>
                );
              })}
            </nav>

            {/* Mobile-only connection status & disconnect action inside Settings workspace */}
            <div className="flex md:hidden shrink-0 items-center justify-between gap-2 border-b border-[var(--color-separator)] bg-[var(--color-rail)] px-3.5 py-2 text-xs text-[var(--color-text-secondary)]">
              <span className="inline-flex min-w-0 items-center gap-1.5 truncate">
                <span className="h-[7px] w-[7px] shrink-0 rounded-full bg-[var(--color-ok)]" />
                <span className="truncate">已连接个人语音记忆库</span>
              </span>
              <button
                type="button"
                data-testid="mobile-disconnect-btn"
                onClick={() => void handleDisconnect()}
                className="inline-flex h-7 shrink-0 items-center gap-1 rounded-[var(--radius-sm)] border border-[var(--color-border)] bg-[var(--color-canvas)] px-2.5 text-xs font-medium text-[var(--color-text)] transition-colors duration-150 hover:bg-[var(--color-surface-hover)] cursor-pointer"
              >
                <LogOut size={12} aria-hidden="true" />
                <span>断开连接</span>
              </button>
            </div>
          </>
        ) : null}

        {/* Scrollable Reading Canvas */}
        <main className="heard-scroll flex-1 overflow-y-auto px-4 pt-5 pb-28 md:px-9 md:pt-7 md:pb-20">
          {children}
        </main>

        {/* Mobile Bottom Veil + iOS 27 Liquid Glass Floating Capsule Navigation Bar */}
        {!bottomNavHidden ? (
          <div className="heard-mob-bottom-veil md:hidden" aria-hidden="true" />
        ) : null}
        <div
          data-hidden={bottomNavHidden ? "true" : "false"}
          className="heard-glass-dock-wrap md:hidden"
        >
          <nav aria-label="移动端底部主导航" className="heard-glass-dock">
            {(
              [
                { id: "memories", label: "记忆", icon: <Headphones size={18} /> },
                { id: "digests", label: "简报", icon: <BookOpen size={18} /> },
                { id: "people", label: "人物", icon: <Users size={18} /> },
              ] as const
            ).map((item) => {
              const active =
                !inSettingsWorkspace && state.route !== "drafts" && railTab === item.id;
              return (
                <button
                  key={item.id}
                  type="button"
                  data-active={active ? "true" : "false"}
                  aria-current={active ? "page" : undefined}
                  onClick={() => handleSelectRailTab(item.id)}
                  className="heard-glass-tab"
                >
                  {item.icon}
                  <span>{item.label}</span>
                </button>
              );
            })}
          </nav>
        </div>
      </div>

      {/* Global Command Menu (⌘K) */}
      <CommandMenu
        open={cmdOpen}
        onOpenChange={setCmdOpen}
        pendingDraftsCount={pendingDraftsCount}
        onNavigate={handleNavigateRoute}
        onOpenUpload={openUploadDrawer}
      />

      {/* Global Upload Drawer Slot (Phase 1 #133 replaces features/upload/ internals) */}
      {uploadOpen ? (
        <Suspense fallback={null}>
          <UploadDrawer
            open={uploadOpen}
            onOpenChange={(open) => (open ? openUploadDrawer() : closeUploadDrawer())}
          />
        </Suspense>
      ) : null}

      {/* Global Unsaved Changes ConfirmDialog */}
      <ConfirmDialog
        open={Boolean(pendingPrompt)}
        title={pendingPrompt?.title ?? ""}
        description={pendingPrompt?.description}
        confirmLabel={pendingPrompt?.confirmLabel}
        cancelLabel={pendingPrompt?.cancelLabel}
        tone="danger"
        onConfirm={() => confirmLeave()}
        onCancel={() => cancelLeave()}
      />
    </div>
  );
}
