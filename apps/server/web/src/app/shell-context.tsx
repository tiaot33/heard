import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from "react";
import type { Capabilities, RailTab } from "@/lib/types";

export interface ShellContextValue {
  capabilities: Capabilities | null;
  refreshCapabilities: () => Promise<void>;
  pendingDraftsCount: number;
  refreshPendingDraftsCount: () => Promise<void>;
  railTab: RailTab;
  setRailTab: (tab: RailTab) => void;
  railCollapsed: boolean;
  setRailCollapsed: (collapsed: boolean) => void;
  toggleRail: () => void;
  railSearch: string;
  setRailSearch: (value: string) => void;
  railFilterOpen: boolean;
  setRailFilterOpen: (open: boolean) => void;
  uploadOpen: boolean;
  openUploadDrawer: () => void;
  closeUploadDrawer: () => void;
  disconnect: () => Promise<void>;
}

const ShellContext = createContext<ShellContextValue | null>(null);

export function ShellProvider({
  value,
  children,
}: {
  value: ShellContextValue;
  children: ReactNode;
}) {
  return <ShellContext.Provider value={value}>{children}</ShellContext.Provider>;
}

export function useShell(): ShellContextValue {
  const ctx = useContext(ShellContext);
  if (!ctx) {
    throw new Error("useShell must be used within ShellProvider");
  }
  return ctx;
}

/* -------------------------------------------------------------------------- */
/* RailSlot Context — allows Phase 1 feature modules to inject rail content   */
/* without editing AppShell.tsx.                                              */
/* -------------------------------------------------------------------------- */

interface RailSlotContextValue {
  slots: Partial<Record<RailTab, ReactNode>>;
  setSlot: (tab: RailTab, node: ReactNode | null) => void;
}

const RailSlotContext = createContext<RailSlotContextValue | null>(null);

export function RailSlotProvider({ children }: { children: ReactNode }) {
  const [slots, setSlots] = useState<Partial<Record<RailTab, ReactNode>>>({});

  const setSlot = useCallback((tab: RailTab, node: ReactNode | null) => {
    setSlots((prev) => {
      if (node === null) {
        if (!(tab in prev)) return prev;
        const copy = { ...prev };
        delete copy[tab];
        return copy;
      }
      return { ...prev, [tab]: node };
    });
  }, []);

  const value = useMemo(() => ({ slots, setSlot }), [slots, setSlot]);
  return <RailSlotContext.Provider value={value}>{children}</RailSlotContext.Provider>;
}

export function useRailSlots(): Partial<Record<RailTab, ReactNode>> {
  const ctx = useContext(RailSlotContext);
  return ctx?.slots ?? {};
}

export function useRegisterRailSlot(tab: RailTab, content: ReactNode | null): void {
  const ctx = useContext(RailSlotContext);
  const setSlot = ctx?.setSlot;
  useEffect(() => {
    if (!setSlot) return;
    setSlot(tab, content);
    return () => setSlot(tab, null);
  }, [setSlot, tab, content]);
}

/* -------------------------------------------------------------------------- */
/* MobileChrome Context — lets Phase 1 #131 hide the floating glass bottom    */
/* bar cleanly when showing a session detail mini-player on mobile.           */
/* -------------------------------------------------------------------------- */

export interface MobileChromeContextValue {
  bottomNavHidden: boolean;
  setBottomNavHidden: (hidden: boolean) => void;
}

const MobileChromeContext = createContext<MobileChromeContextValue | null>(null);

export function MobileChromeProvider({ children }: { children: ReactNode }) {
  const [bottomNavHidden, setBottomNavHidden] = useState(false);

  const value = useMemo<MobileChromeContextValue>(
    () => ({ bottomNavHidden, setBottomNavHidden }),
    [bottomNavHidden],
  );

  return (
    <MobileChromeContext.Provider value={value}>
      {children}
    </MobileChromeContext.Provider>
  );
}

export function useMobileChrome(): MobileChromeContextValue {
  const ctx = useContext(MobileChromeContext);
  if (!ctx) {
    throw new Error("useMobileChrome must be used within MobileChromeProvider");
  }
  return ctx;
}

/**
 * Declarative helper for mobile detail views (e.g. session mini-player):
 * hides the floating iOS 27 glass bottom dock while mounted and restores on unmount.
 */
export function useHideMobileBottomNav(active = true): void {
  const { setBottomNavHidden } = useMobileChrome();
  useEffect(() => {
    if (!active) return;
    setBottomNavHidden(true);
    return () => setBottomNavHidden(false);
  }, [active, setBottomNavHidden]);
}
