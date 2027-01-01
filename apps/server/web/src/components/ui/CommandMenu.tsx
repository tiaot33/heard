import {
  Command,
  CommandEmpty,
  CommandInput,
  CommandItem,
  CommandItemText,
  CommandList,
} from "@ui-sdk/react/command";
import {
  Dialog as SdkDialog,
  DialogBackdrop,
  DialogContent,
  DialogTitle,
} from "@ui-sdk/react/dialog";
import {
  BarChart3,
  BookOpen,
  Coins,
  Headphones,
  Inbox,
  Search,
  Server,
  SlidersHorizontal,
  Tag,
  Upload,
  Users,
} from "lucide-react";
import { useEffect, useState, type ReactNode } from "react";
import { ROUTE_DEFINITIONS } from "@/lib/router";
import type { RouteId } from "@/lib/types";

export interface CommandMenuProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  pendingDraftsCount?: number;
  onNavigate: (route: RouteId) => void;
  onOpenUpload?: () => void;
}

function routeIcon(id: RouteId): ReactNode {
  switch (id) {
    case "sessions":
      return <Headphones size={15} />;
    case "digests":
      return <BookOpen size={15} />;
    case "stats":
      return <BarChart3 size={15} />;
    case "drafts":
      return <Inbox size={15} />;
    case "speakers":
      return <Users size={15} />;
    case "hotwords":
      return <Tag size={15} />;
    case "settings":
      return <SlidersHorizontal size={15} />;
    case "usage":
      return <Coins size={15} />;
    case "ops":
      return <Server size={15} />;
    case "upload":
      return <Upload size={15} />;
  }
}

export function CommandMenu({
  open,
  onOpenChange,
  pendingDraftsCount = 0,
  onNavigate,
  onOpenUpload,
}: CommandMenuProps) {
  const [query, setQuery] = useState("");

  useEffect(() => {
    if (open) {
      setQuery("");
    }
  }, [open]);

  return (
    <SdkDialog open={open} onOpenChange={(next) => onOpenChange(next)}>
      <DialogBackdrop className="heard-backdrop" />
      <DialogContent
        aria-label="快速跳转命令面板"
        className="heard-command-content"
      >
        <DialogTitle className="sr-only">快速跳转命令面板</DialogTitle>
        <Command
          query={query}
          onQueryChange={(next) => setQuery(next)}
          autoHighlight
          onAction={(value) => {
            if (value === "__upload__") {
              onOpenChange(false);
              onOpenUpload?.();
              return;
            }
            onOpenChange(false);
            onNavigate(value as RouteId);
          }}
        >
          <div className="flex items-center gap-2.5 border-b border-[var(--color-separator)] px-4 py-3">
            <Search size={15} className="shrink-0 text-[var(--color-text-muted)]" />
            <CommandInput
              aria-label="搜索页面或操作"
              placeholder="输入模块名或路由快速跳转…"
              className="w-full border-0 bg-transparent text-sm text-[var(--color-text)] outline-none placeholder:text-[var(--color-text-muted)]"
            />
            <span className="font-mono-code shrink-0 rounded bg-[var(--color-surface-subtle)] px-1.5 py-0.5 text-[11px] text-[var(--color-text-muted)]">
              Esc
            </span>
          </div>

          <CommandList className="heard-scroll max-h-[340px] overflow-y-auto p-2">
            {ROUTE_DEFINITIONS.map((item) => {
              const displayLabel =
                item.id === "drafts" && pendingDraftsCount > 0
                  ? `${item.label} (${pendingDraftsCount})`
                  : item.label;
              return (
                <CommandItem
                  key={item.id}
                  value={item.id}
                  label={displayLabel}
                  keywords={[...item.keywords, item.hash]}
                  className="flex w-full items-center justify-between gap-3 rounded-[var(--radius-sm)] px-2.5 py-2 text-[13px] text-[var(--color-text)] cursor-pointer select-none data-[highlighted]:bg-[var(--color-rail)]"
                >
                  <span className="flex min-w-0 items-center gap-2.5">
                    <span className="shrink-0 text-[var(--color-text-secondary)]">
                      {routeIcon(item.id)}
                    </span>
                    <CommandItemText className="truncate font-medium">
                      {displayLabel}
                    </CommandItemText>
                  </span>
                  <span className="font-mono-code shrink-0 text-xs text-[var(--color-text-muted)]">
                    {item.hash}
                  </span>
                </CommandItem>
              );
            })}

            {onOpenUpload ? (
              <CommandItem
                value="__upload__"
                label="批量上传音频"
                keywords={["upload", "ingest", "audio", "上传", "导入", "#/upload"]}
                className="mt-1 flex w-full items-center justify-between gap-3 rounded-[var(--radius-sm)] border-t border-[var(--color-separator)] px-2.5 py-2 text-[13px] text-[var(--color-text)] cursor-pointer select-none data-[highlighted]:bg-[var(--color-rail)]"
              >
                <span className="flex min-w-0 items-center gap-2.5">
                  <span className="shrink-0 text-[var(--color-text-secondary)]">
                    <Upload size={15} />
                  </span>
                  <CommandItemText className="truncate font-medium">
                    批量上传音频
                  </CommandItemText>
                </span>
                <span className="font-mono-code shrink-0 text-xs text-[var(--color-text-muted)]">
                  全局抽屉
                </span>
              </CommandItem>
            ) : null}
          </CommandList>

          <CommandEmpty className="px-4 py-6 text-center text-xs text-[var(--color-text-muted)]">
            未找到匹配的页面或命令
          </CommandEmpty>
        </Command>
      </DialogContent>
    </SdkDialog>
  );
}
