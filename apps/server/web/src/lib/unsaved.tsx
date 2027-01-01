import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { useRouter } from "./router";

export interface UnsavedPromptOptions {
  title?: string;
  description?: string;
  confirmLabel?: string;
  cancelLabel?: string;
}

export interface PendingUnsavedPrompt {
  title: string;
  description: string;
  confirmLabel: string;
  cancelLabel: string;
  resolve: (leave: boolean) => void;
}

interface UnsavedContextValue {
  setEntry: (id: string, dirty: boolean, options?: UnsavedPromptOptions) => void;
  removeEntry: (id: string) => void;
  hasUnsavedChanges: boolean;
  pendingPrompt: PendingUnsavedPrompt | null;
  confirmLeave: () => void;
  cancelLeave: () => void;
}

const UnsavedChangesContext = createContext<UnsavedContextValue | null>(null);

const DEFAULT_PROMPT: Required<UnsavedPromptOptions> = {
  title: "有未保存的更改",
  description: "离开当前页面将丢弃尚未保存的表单修改，确定要继续吗？",
  confirmLabel: "放弃更改并离开",
  cancelLabel: "留在此页",
};

export function UnsavedChangesProvider({ children }: { children: ReactNode }) {
  const { registerGuard } = useRouter();
  const entriesRef = useRef<Map<string, { dirty: boolean; options: Required<UnsavedPromptOptions> }>>(
    new Map(),
  );
  const [hasUnsavedChanges, setHasUnsavedChanges] = useState(false);
  const [pendingPrompt, setPendingPrompt] = useState<PendingUnsavedPrompt | null>(null);

  const recomputeDirty = useCallback(() => {
    let anyDirty = false;
    for (const entry of entriesRef.current.values()) {
      if (entry.dirty) {
        anyDirty = true;
        break;
      }
    }
    setHasUnsavedChanges(anyDirty);
  }, []);

  const setEntry = useCallback(
    (id: string, dirty: boolean, options?: UnsavedPromptOptions) => {
      entriesRef.current.set(id, {
        dirty,
        options: {
          title: options?.title ?? DEFAULT_PROMPT.title,
          description: options?.description ?? DEFAULT_PROMPT.description,
          confirmLabel: options?.confirmLabel ?? DEFAULT_PROMPT.confirmLabel,
          cancelLabel: options?.cancelLabel ?? DEFAULT_PROMPT.cancelLabel,
        },
      });
      recomputeDirty();
    },
    [recomputeDirty],
  );

  const removeEntry = useCallback(
    (id: string) => {
      entriesRef.current.delete(id);
      recomputeDirty();
    },
    [recomputeDirty],
  );

  const confirmLeave = useCallback(() => {
    setPendingPrompt((cur) => {
      if (cur) cur.resolve(true);
      return null;
    });
  }, []);

  const cancelLeave = useCallback(() => {
    setPendingPrompt((cur) => {
      if (cur) cur.resolve(false);
      return null;
    });
  }, []);

  // Intercept in-app hash navigation with ConfirmDialog when any form is dirty.
  useEffect(() => {
    return registerGuard(() => {
      let dirtyOptions: Required<UnsavedPromptOptions> | null = null;
      for (const entry of entriesRef.current.values()) {
        if (entry.dirty) {
          dirtyOptions = entry.options;
          break;
        }
      }
      if (!dirtyOptions) return true;

      return new Promise<boolean>((resolve) => {
        setPendingPrompt((prev) => {
          if (prev) prev.resolve(false);
          return {
            ...dirtyOptions,
            resolve,
          };
        });
      });
    });
  }, [registerGuard]);

  // Intercept browser refresh / tab close when any form is dirty.
  useEffect(() => {
    if (!hasUnsavedChanges) return;
    const handleBeforeUnload = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      event.returnValue = "";
    };
    window.addEventListener("beforeunload", handleBeforeUnload);
    return () => window.removeEventListener("beforeunload", handleBeforeUnload);
  }, [hasUnsavedChanges]);

  const value = useMemo<UnsavedContextValue>(
    () => ({
      setEntry,
      removeEntry,
      hasUnsavedChanges,
      pendingPrompt,
      confirmLeave,
      cancelLeave,
    }),
    [setEntry, removeEntry, hasUnsavedChanges, pendingPrompt, confirmLeave, cancelLeave],
  );

  return (
    <UnsavedChangesContext.Provider value={value}>
      {children}
    </UnsavedChangesContext.Provider>
  );
}

export function useUnsavedChangesContext(): UnsavedContextValue {
  const ctx = useContext(UnsavedChangesContext);
  if (!ctx) {
    throw new Error("useUnsavedChangesContext must be used within UnsavedChangesProvider");
  }
  return ctx;
}

/**
 * Guard in-app route changes (via ConfirmDialog) and browser tab close (`beforeunload`)
 * while a form has unsaved edits.
 */
export function useUnsavedChangesGuard(
  isDirty: boolean,
  options?: UnsavedPromptOptions,
): void {
  const id = useId();
  const { setEntry, removeEntry } = useUnsavedChangesContext();
  const title = options?.title;
  const description = options?.description;
  const confirmLabel = options?.confirmLabel;
  const cancelLabel = options?.cancelLabel;

  useEffect(() => {
    setEntry(id, isDirty, { title, description, confirmLabel, cancelLabel });
  }, [id, isDirty, title, description, confirmLabel, cancelLabel, setEntry]);

  useEffect(() => {
    return () => removeEntry(id);
  }, [id, removeEntry]);
}
