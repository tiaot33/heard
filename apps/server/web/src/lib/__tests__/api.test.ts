import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  ApiClientError,
  REMEMBER_STORAGE_KEY,
  TOKEN_STORAGE_KEY,
  apiRequest,
  clearStoredToken,
  disconnectSession,
  getRememberPreference,
  getStoredToken,
  localizeApiError,
  onUnauthorized,
  saveStoredToken,
  verifyTokenAndConnect,
} from "../api";

describe("api client, token persistence & error localization", () => {
  beforeEach(() => {
    localStorage.clear();
    sessionStorage.clear();
    clearStoredToken();
    onUnauthorized(null);
    vi.restoreAllMocks();
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("separates localStorage vs sessionStorage persistence cleanly", () => {
    saveStoredToken("tok-local", true);
    expect(localStorage.getItem(TOKEN_STORAGE_KEY)).toBe("tok-local");
    expect(localStorage.getItem(REMEMBER_STORAGE_KEY)).toBe("1");
    expect(sessionStorage.getItem(TOKEN_STORAGE_KEY)).toBeNull();
    expect(getRememberPreference()).toBe(true);
    expect(getStoredToken()).toBe("tok-local");

    saveStoredToken("tok-session", false);
    expect(sessionStorage.getItem(TOKEN_STORAGE_KEY)).toBe("tok-session");
    expect(localStorage.getItem(TOKEN_STORAGE_KEY)).toBeNull();
    expect(localStorage.getItem(REMEMBER_STORAGE_KEY)).toBe("0");
    expect(getRememberPreference()).toBe(false);
    expect(getStoredToken()).toBe("tok-session");

    clearStoredToken();
    expect(localStorage.getItem(TOKEN_STORAGE_KEY)).toBeNull();
    expect(sessionStorage.getItem(TOKEN_STORAGE_KEY)).toBeNull();
    expect(getStoredToken()).toBe("");
  });

  it("never leaks raw English unauthorized and returns Chinese errors", () => {
    const err401 = localizeApiError(401, "unauthorized");
    expect(err401).not.toMatch(/\bunauthorized\b/i);
    expect(err401).toContain("HEARD_AUTH_TOKEN");

    expect(localizeApiError(410, "audio pruned")).toContain("逐字稿");
    expect(localizeApiError(0, "Failed to fetch")).toContain("无法连接");
  });

  it("verifies token via capabilities + audio-session and revokes cookie on disconnect", async () => {
    const calls: Array<{ url: string; method: string; auth: string | null }> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const headers = new Headers(init?.headers);
        calls.push({
          url,
          method: init?.method ?? "GET",
          auth: headers.get("Authorization"),
        });
        if (url === "/api/v1/capabilities") {
          return new Response(
            JSON.stringify({ version: "0.1.7", asr_configured: false, llm_configured: false }),
            { status: 200 },
          );
        }
        return new Response(JSON.stringify({ ok: true, session_id: "as-1", expires_in_seconds: 3600 }), {
          status: 200,
        });
      }),
    );

    const caps = await verifyTokenAndConnect("secret-demo", true);
    expect(caps.version).toBe("0.1.7");
    expect(localStorage.getItem(TOKEN_STORAGE_KEY)).toBe("secret-demo");
    expect(calls).toEqual([
      { url: "/api/v1/capabilities", method: "GET", auth: "Bearer secret-demo" },
      { url: "/api/v1/web/audio-session", method: "POST", auth: "Bearer secret-demo" },
    ]);

    await disconnectSession();
    expect(localStorage.getItem(TOKEN_STORAGE_KEY)).toBeNull();
    expect(sessionStorage.getItem(TOKEN_STORAGE_KEY)).toBeNull();
    expect(calls.at(-1)).toEqual({
      url: "/api/v1/web/audio-session",
      method: "DELETE",
      auth: "Bearer secret-demo",
    });
  });

  it("fires unauthorized callback on 401 and throws localized ApiClientError", async () => {
    saveStoredToken("expired-token", false);
    const spy = vi.fn();
    onUnauthorized(spy);
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(JSON.stringify({ error: "unauthorized" }), { status: 401 })),
    );

    await expect(apiRequest("/api/v1/sessions")).rejects.toBeInstanceOf(ApiClientError);
    expect(spy).toHaveBeenCalledTimes(1);
    expect(spy.mock.calls[0][0].message).toContain("访问令牌无效或已过期");
  });

  it("ignores stale 401 from an old token after a newer login succeeded", async () => {
    saveStoredToken("old-token", true);
    const spy = vi.fn();
    onUnauthorized(spy);

    let resolveOldReq!: (resp: Response) => void;
    vi.stubGlobal(
      "fetch",
      vi.fn(
        () =>
          new Promise<Response>((resolve) => {
            resolveOldReq = resolve;
          }),
      ),
    );

    const oldPromise = apiRequest("/api/v1/sessions");

    // User authenticates with a fresh token before the old request finishes.
    saveStoredToken("new-valid-token", true);

    // Late 401 from the old token arrives.
    resolveOldReq(new Response(JSON.stringify({ error: "unauthorized" }), { status: 401 }));
    await expect(oldPromise).rejects.toBeInstanceOf(ApiClientError);

    expect(spy).not.toHaveBeenCalled();
    expect(getStoredToken()).toBe("new-valid-token");
    expect(localStorage.getItem(TOKEN_STORAGE_KEY)).toBe("new-valid-token");
  });
});
