import {
  FileAudio,
  Headphones,
  Laptop,
  Monitor,
  Phone,
  Smartphone,
} from "lucide-react";
import { splitHighlightSegments } from "./utils";

export function HighlightText({ text, query }: { text: string; query: string }) {
  const segments = splitHighlightSegments(text, query);
  return (
    <>
      {segments.map((seg, idx) =>
        seg.matched ? (
          <mark key={idx} className="sess-mark">
            {seg.text}
          </mark>
        ) : (
          <span key={idx}>{seg.text}</span>
        ),
      )}
    </>
  );
}

export function SourceTypeIcon({
  sourceType,
  size = 12,
}: {
  sourceType?: string;
  size?: number;
}) {
  switch (sourceType) {
    case "desktop_macos":
      return <Laptop size={size} className="shrink-0" aria-hidden="true" />;
    case "desktop_windows":
      return <Monitor size={size} className="shrink-0" aria-hidden="true" />;
    case "offline_bean":
      return <Headphones size={size} className="shrink-0" aria-hidden="true" />;
    case "phone_memo":
      return <Smartphone size={size} className="shrink-0" aria-hidden="true" />;
    case "phone_call":
      return <Phone size={size} className="shrink-0" aria-hidden="true" />;
    default:
      return <FileAudio size={size} className="shrink-0" aria-hidden="true" />;
  }
}
