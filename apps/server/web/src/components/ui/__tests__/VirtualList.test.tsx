import { render } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { VirtualList } from "../VirtualList";

describe("VirtualList row measurement cleanup", () => {
  const originalResizeObserver = globalThis.ResizeObserver;

  afterEach(() => {
    globalThis.ResizeObserver = originalResizeObserver;
  });

  it("runs SDK measure cleanup on row unmount without leaking ResizeObserver targets", () => {
    const observed = new Set<Element>();
    let totalObserved = 0;
    let totalUnobserved = 0;

    class TrackingResizeObserver {
      observe(el: Element) {
        observed.add(el);
        totalObserved += 1;
      }
      unobserve(el: Element) {
        observed.delete(el);
        totalUnobserved += 1;
      }
      disconnect() {
        observed.clear();
      }
    }

    globalThis.ResizeObserver = TrackingResizeObserver as unknown as typeof ResizeObserver;

    const items = Array.from({ length: 12 }, (_, i) => ({ id: `row-${i}`, label: `Row ${i}` }));
    const { rerender, unmount } = render(
      <VirtualList
        items={items}
        estimateSize={40}
        getItemKey={(item) => item.id}
        renderItem={(item) => <div>{item.label}</div>}
      />,
    );

    expect(totalObserved).toBeGreaterThan(0);

    // Shrink item list -> removed rows must unobserve via React 19 ref cleanup.
    rerender(
      <VirtualList
        items={items.slice(0, 2)}
        estimateSize={40}
        getItemKey={(item) => item.id}
        renderItem={(item) => <div>{item.label}</div>}
      />,
    );
    expect(totalUnobserved).toBeGreaterThan(0);

    // Full unmount -> zero retained ResizeObserver registrations.
    unmount();
    expect(observed.size).toBe(0);
  });
});
