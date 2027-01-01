import { describe, expect, it } from "vitest";
import {
  ROUTE_DEFINITIONS,
  SETTINGS_WORKSPACE_TABS,
  buildHash,
  isSettingsWorkspaceRoute,
  parseHash,
  routeToRailTab,
} from "../router";

describe("hash router parser & builder", () => {
  it("falls back to #/sessions for empty or unknown hashes", () => {
    expect(parseHash("")).toEqual({
      route: "sessions",
      sessionId: undefined,
      opsSubtab: undefined,
      query: {},
      hash: "#/sessions",
    });
    expect(parseHash("#/nonexistent/path")).toEqual({
      route: "sessions",
      sessionId: undefined,
      opsSubtab: undefined,
      query: {},
      hash: "#/sessions",
    });
  });

  it("parses session detail route and query parameters", () => {
    const parsed = parseHash("#/sessions/sess-2027%2F01?from_ms=42000&tag=arch");
    expect(parsed.route).toBe("sessions");
    expect(parsed.sessionId).toBe("sess-2027/01");
    expect(parsed.query).toEqual({ from_ms: "42000", tag: "arch" });
    expect(parsed.hash).toBe("#/sessions/sess-2027%2F01?from_ms=42000&tag=arch");
  });

  it("defaults #/ops subtab to queue and preserves explicit subtabs", () => {
    expect(parseHash("#/ops")).toMatchObject({
      route: "ops",
      opsSubtab: "queue",
      hash: "#/ops/queue",
    });
    expect(parseHash("#/ops/compute")).toMatchObject({
      route: "ops",
      opsSubtab: "compute",
      hash: "#/ops/compute",
    });
  });

  it("builds deterministic sorted query strings and omits empty values", () => {
    expect(
      buildHash({
        route: "digests",
        query: { period: "weekly", empty: "", missing: undefined, date: "2027-01-01" },
      }),
    ).toBe("#/digests?date=2027-01-01&period=weekly");
  });

  it("maps settings workspace routes and rail tabs accurately", () => {
    expect(SETTINGS_WORKSPACE_TABS.map((t) => t.id)).toEqual([
      "settings",
      "usage",
      "ops",
      "hotwords",
    ]);
    for (const r of ["settings", "usage", "ops", "hotwords"] as const) {
      expect(isSettingsWorkspaceRoute(r)).toBe(true);
    }
    for (const r of ["sessions", "digests", "stats", "drafts", "speakers", "upload"] as const) {
      expect(isSettingsWorkspaceRoute(r)).toBe(false);
    }

    expect(routeToRailTab("sessions")).toBe("memories");
    expect(routeToRailTab("digests")).toBe("digests");
    expect(routeToRailTab("stats")).toBe("digests");
    expect(routeToRailTab("speakers")).toBe("people");
    expect(routeToRailTab("settings")).toBeNull();
    expect(ROUTE_DEFINITIONS).toHaveLength(9);
  });
});
