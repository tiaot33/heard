import { createVirtualizer, type VirtualItem } from "@ui-sdk/core";
import { useEffect, useMemo, useRef, useSyncExternalStore, type ReactNode } from "react";
import { cn } from "@/lib/cn";

export interface VirtualListProps<T> {
  items: readonly T[];
  estimateSize: number | ((index: number) => number);
  getItemKey?: (item: T, index: number) => string;
  renderItem: (item: T, index: number, virtualItem: VirtualItem) => ReactNode;
  overscan?: number;
  onEndReached?: () => void;
  endThreshold?: number;
  className?: string;
  innerClassName?: string;
  "aria-label"?: string;
}

/**
 * Virtualized vertical list backed by `@ui-sdk/core` `createVirtualizer`.
 * Note: uses React CSSOM style properties (`height` / `transform`) for row offsets,
 * which are CSP-safe under `style-src 'self'`.
 */
export function VirtualList<T>({
  items,
  estimateSize,
  getItemKey,
  renderItem,
  overscan = 5,
  onEndReached,
  endThreshold = 8,
  className,
  innerClassName,
  "aria-label": ariaLabel,
}: VirtualListProps<T>) {
  const scrollerRef = useRef<HTMLDivElement | null>(null);
  const itemsRef = useRef(items);
  itemsRef.current = items;
  const estimateRef = useRef(estimateSize);
  estimateRef.current = estimateSize;
  const keyRef = useRef(getItemKey);
  keyRef.current = getItemKey;
  const onEndRef = useRef(onEndReached);
  onEndRef.current = onEndReached;

  const virtualizer = useMemo(
    () =>
      createVirtualizer({
        count: () => itemsRef.current.length,
        estimate: (index) =>
          typeof estimateRef.current === "function"
            ? estimateRef.current(index)
            : estimateRef.current,
        key: (index) => {
          const item = itemsRef.current[index];
          return item !== undefined && keyRef.current ? keyRef.current(item, index) : String(index);
        },
        overscan,
        endThreshold,
        onEnd: () => onEndRef.current?.(),
      }),
    [overscan, endThreshold],
  );

  useEffect(() => {
    const el = scrollerRef.current;
    if (!el) return;
    return virtualizer.connect(el);
  }, [virtualizer]);

  useEffect(() => {
    virtualizer.refresh();
  }, [virtualizer, items]);

  const virtualItems = useSyncExternalStore(
    (cb) => virtualizer.subscribe(cb),
    () => virtualizer.items(),
    () => virtualizer.items(),
  );

  const totalHeight = virtualizer.size();

  return (
    <div
      ref={scrollerRef}
      aria-label={ariaLabel}
      className={cn("heard-virtual-scroller heard-scroll", className)}
    >
      <div
        className={cn("heard-virtual-inner", innerClassName)}
        style={{ height: `${totalHeight}px` }}
      >
        {virtualItems.map((vItem) => {
          const item = items[vItem.index];
          if (item === undefined) return null;
          return (
            <div
              key={vItem.key}
              className="heard-virtual-row"
              style={{ transform: `translateY(${vItem.start}px)` }}
              ref={(el) => {
                if (!el) return;
                return virtualizer.measure(vItem.index, el);
              }}
            >
              {renderItem(item, vItem.index, vItem)}
            </div>
          );
        })}
      </div>
    </div>
  );
}
