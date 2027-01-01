import { useEffect } from "react";

export function isEditableTarget(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false;
  const tag = target.tagName.toLowerCase();
  if (tag === "input" || tag === "textarea" || tag === "select") return true;
  if (target.isContentEditable) return true;
  return Boolean(target.closest("[contenteditable='true']"));
}

export interface GlobalShortcutHandlers {
  enabled?: boolean;
  onToggleCommandMenu: () => void;
  onFocusSearch?: () => void;
  onEscape?: () => void;
}

export function useGlobalShortcuts({
  enabled = true,
  onToggleCommandMenu,
  onFocusSearch,
  onEscape,
}: GlobalShortcutHandlers): void {
  useEffect(() => {
    if (!enabled) return;

    const handleKeyDown = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "k") {
        event.preventDefault();
        onToggleCommandMenu();
        return;
      }

      if (event.key === "Escape") {
        onEscape?.();
        return;
      }

      if (
        event.key === "/" &&
        !event.metaKey &&
        !event.ctrlKey &&
        !event.altKey &&
        !isEditableTarget(event.target)
      ) {
        if (onFocusSearch) {
          event.preventDefault();
          onFocusSearch();
        } else {
          const searchInput = document.querySelector<HTMLInputElement>("[data-heard-search-input]");
          if (searchInput) {
            event.preventDefault();
            searchInput.focus();
            searchInput.select();
          }
        }
      }
    };

    window.addEventListener("keydown", handleKeyDown);
    return () => window.removeEventListener("keydown", handleKeyDown);
  }, [enabled, onToggleCommandMenu, onFocusSearch, onEscape]);
}
