import type { ReactNode } from "react";
import { Badge, type BadgeTone } from "@/components/ui";

export interface FeatureShellRow {
  title: string;
  subtitle: string;
  badge: string;
  badgeTone?: BadgeTone;
}

export interface FeaturePlaceholderProps {
  icon: ReactNode;
  hash: string;
  sectionLabel: string;
  title: string;
  description: string;
  rows: ReadonlyArray<FeatureShellRow>;
  actions?: ReactNode;
}

export function FeaturePlaceholder({
  icon,
  hash,
  sectionLabel,
  title,
  description,
  rows,
  actions,
}: FeaturePlaceholderProps) {
  return (
    <div className="mx-auto max-w-[780px]">
      <div className="mb-1.5 flex flex-wrap items-center gap-2 text-xs text-[var(--color-text-muted)]">
        <span className="inline-flex items-center text-[var(--color-text-secondary)]">{icon}</span>
        <span className="font-mono-code">{hash}</span>
        <span>·</span>
        <span>{sectionLabel}</span>
      </div>

      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          <h1 className="m-0 mb-2 text-[22px] font-semibold tracking-[-0.02em] text-[var(--color-text)]">
            {title}
          </h1>
          <p className="m-0 mb-6 text-sm leading-relaxed text-[var(--color-text-secondary)]">
            {description}
          </p>
        </div>
        {actions ? <div className="flex shrink-0 items-center gap-2">{actions}</div> : null}
      </div>

      <div className="border-t border-[var(--color-separator)]">
        {rows.map((row) => (
          <div
            key={row.title}
            className="flex items-center justify-between gap-4 border-b border-[var(--color-separator)] px-1 py-3.5"
          >
            <div className="min-w-0">
              <div className="text-sm font-medium text-[var(--color-text)]">{row.title}</div>
              <div className="mt-0.5 text-[12.5px] text-[var(--color-text-muted)]">
                {row.subtitle}
              </div>
            </div>
            <Badge tone={row.badgeTone ?? "neutral"}>{row.badge}</Badge>
          </div>
        ))}
      </div>
    </div>
  );
}
