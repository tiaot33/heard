import { useId } from "react";
import { cn } from "@/lib/cn";

export interface BrandLogoProps {
  size?: number;
  className?: string;
}

/**
 * Official heard application emblem (cassette deck + REC crimson dot),
 * matching apps/server/internal/web/static/favicon.svg.
 */
export function BrandLogo({ size = 24, className }: BrandLogoProps) {
  const uid = useId().replace(/:/g, "");
  const bgId = `heard-bg-${uid}`;
  const sheenId = `heard-sheen-${uid}`;

  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      viewBox="0 0 100 100"
      width={size}
      height={size}
      aria-hidden="true"
      className={cn("block shrink-0 select-none", className)}
    >
      <defs>
        <linearGradient id={bgId} x1="0" y1="0" x2="0" y2="1">
          <stop offset="0%" stopColor="#252a34" />
          <stop offset="55%" stopColor="#161920" />
          <stop offset="100%" stopColor="#101217" />
        </linearGradient>
        <linearGradient id={sheenId} x1="0" y1="0" x2="0" y2="1">
          <stop offset="0%" stopColor="#ffffff" stopOpacity="0.11" />
          <stop offset="45%" stopColor="#ffffff" stopOpacity="0" />
        </linearGradient>
      </defs>
      <rect x="4" y="4" width="92" height="92" rx="21" fill={`url(#${bgId})`} />
      <rect x="4" y="4" width="92" height="92" rx="21" fill={`url(#${sheenId})`} />
      <rect
        x="4.6"
        y="4.6"
        width="90.8"
        height="90.8"
        rx="20.4"
        fill="none"
        stroke="#ffffff"
        strokeOpacity="0.14"
        strokeWidth="1.2"
      />
      <rect
        x="19.6"
        y="32.5"
        width="60.8"
        height="36.8"
        rx="13.3"
        fill="none"
        stroke="#f5f7fa"
        strokeWidth="6.1"
      />
      <line
        x1="37.6"
        y1="58.7"
        x2="62.4"
        y2="58.7"
        stroke="#f5f7fa"
        strokeOpacity="0.38"
        strokeWidth="3.3"
        strokeLinecap="round"
      />
      <circle cx="37.6" cy="50.9" r="7.9" fill="#f5f7fa" />
      <circle cx="37.6" cy="50.9" r="2.1" fill="#161920" />
      <circle cx="62.4" cy="50.9" r="7.9" fill="#f5f7fa" />
      <circle cx="62.4" cy="50.9" r="2.1" fill="#161920" />
      <circle cx="70.2" cy="24.7" r="4.2" fill="#e5484d" />
    </svg>
  );
}
