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
/* Split into separate state/setter contexts so callers using inline JSX      */
/* (`useRegisterRailSlot("memories", <MyRail />)`) only subscribe to the      */
/* stable setter and never trigger an infinite re-render loop.                */
/* -------------------------------------------------------------------------- */

type RailSlotsMap = Partial<Record<RailTab, ReactNode>>;
type RailSlotSetter = (tab: RailTab, node: ReactNode | null) => void;

const RailSlotStateContext = createContext<RailSlotsMap>({});
const RailSlotSetterContext = createContext<RailSlotSetter | null>(null);

export function RailSlotProvider({ children }: { children: ReactNode }) {
  const [slots, setSlots] = useState<RailSlotsMap>({});

  const setSlot = useCallback<RailSlotSetter>((tab, node) => {
    setSlots((prev) => {
      if (node === null) {
        if (!(tab in prev)) return prev;
        const copy = { ...prev };
        delete copy[tab];
        return copy;
      }
      if (prev[tab] === node) return prev;
      return { ...prev, [tab]: node };
    });
  }, []);

  return (
    <RailSlotSetterContext.Provider value={setSlot}>
      <RailSlotStateContext.Provider value={slots}>
        {children}
      </RailSlotStateContext.Provider>
    </RailSlotSetterContext.Provider>
  );
}

export function useRailSlots(): RailSlotsMap {
  return useContext(RailSlotStateContext);
}

export function useRegisterRailSlot(tab: RailTab, content: ReactNode | null): void {
  const setSlot = useContext(RailSlotSetterContext);
  useEffect(() => {
    if (!setSlot) return;
    setSlot(tab, content);
  }, [setSlot, tab, content]);

  useEffect(() => {
    if (!setSlot) return;
    return () => setSlot(tab, null);
  }, [setSlot, tab]);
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
