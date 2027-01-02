import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Toaster } from "@/components/ui";
import { clearStoredToken, saveStoredToken } from "@/lib/api";
import { notify } from "@/lib/toast";
import type { HotwordItem } from "@/lib/types";
import { HotwordsPage } from "../HotwordsPage";
import type { HotwordSuggestionItem } from "../hotwordsApi";

function renderHotwords() {
  return render(
    <>
      <HotwordsPage />
      <Toaster />
    </>,
  );
}

describe("HotwordsPage (Option A Centered Two-Tier Layout + Undo Toast)", () => {
  beforeEach(() => {
    saveStoredToken("test-token", false);
    notify.dismiss();
  });

  afterEach(() => {
    vi.restoreAllMocks();
    clearStoredToken();
    notify.dismiss();
  });

  it("supports search, sort toggle, bulk add, delete with Undo Toast restore, and suggestion accept/ignore", async () => {
    let hotwords: HotwordItem[] = [
      { term: "WeSpeaker", created_at: "2027-01-02T10:00:00Z" },
      { term: "Silero VAD", created_at: "2027-01-01T10:00:00Z" },
      { term: "CoreAudio", created_at: "2026-12-30T10:00:00Z" },
    ];
    let suggestions: HotwordSuggestionItem[] = [
      {
        term: "CrispASR",
        source_variants: ["克里斯ASR", "克里斯普"],
        session_count: 4,
        occurrences: 7,
      },
      {
        term: "Qwen3-ForcedAligner",
        from_terms: ["千问对齐"],
        session_count: 3,
        occurrences: 5,
      },
    ];

    const calls: Array<{ method: string; url: string; body?: unknown }> = [];

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? "GET";
        if (method !== "GET") {
          calls.push({
            method,
            url,
            body: init?.body ? JSON.parse(String(init.body)) : undefined,
          });
        }
        if (url === "/api/v1/hotwords" && method === "GET") {
          return new Response(JSON.stringify({ hotwords }), { status: 200 });
        }
        if (url === "/api/v1/hotwords" && method === "POST") {
          const { terms } = JSON.parse(String(init?.body)) as { terms: string[] };
          for (const t of terms) {
            if (!hotwords.some((h) => h.term === t)) {
              hotwords = [{ term: t, created_at: "2027-01-02T12:00:00Z" }, ...hotwords];
            }
          }
          return new Response(JSON.stringify({ added: terms.length, total: hotwords.length, hotwords }), {
            status: 200,
          });
        }
        if (url === "/api/v1/hotwords" && method === "DELETE") {
          const { terms } = JSON.parse(String(init?.body)) as { terms: string[] };
          const set = new Set(terms);
          hotwords = hotwords.filter((h) => !set.has(h.term));
          return new Response(JSON.stringify({ deleted: terms.length, total: hotwords.length, hotwords }), {
            status: 200,
          });
        }
        if (url === "/api/v1/hotwords/suggestions" && method === "GET") {
          return new Response(JSON.stringify({ suggestions }), { status: 200 });
        }
        if (url === "/api/v1/hotwords/suggestions/accept" && method === "POST") {
          const { term } = JSON.parse(String(init?.body)) as { term: string };
          suggestions = suggestions.filter((s) => s.term !== term);
          hotwords = [{ term, created_at: "2027-01-02T12:05:00Z" }, ...hotwords];
          return new Response(JSON.stringify({ term, hotwords }), { status: 200 });
        }
        if (url === "/api/v1/hotwords/suggestions/ignore" && method === "POST") {
          const { term } = JSON.parse(String(init?.body)) as { term: string };
          suggestions = suggestions.filter((s) => s.term !== term);
          return new Response(JSON.stringify({ ignored: true, term }), { status: 200 });
        }
        return new Response(JSON.stringify({}), { status: 200 });
      }),
    );

    const user = userEvent.setup();
    renderHotwords();

    // Suggestions rendered with error variants -> target mapping
    await waitFor(() => {
      expect(screen.getByText("CrispASR")).toBeInTheDocument();
    });
    expect(screen.getByText("克里斯ASR / 克里斯普")).toBeInTheDocument();
    expect(screen.getByText("跨 4 场会话 · 累计纠正 7 次")).toBeInTheDocument();

    // Sort by alpha vs recent
    const grid = screen.getByTestId("hotwords-chip-grid");
    const initialOrder = within(grid)
      .getAllByRole("button")
      .map((b) => b.getAttribute("aria-label"));
    expect(initialOrder[0]).toBe("删除热词 WeSpeaker");

    await user.click(screen.getByRole("tab", { name: "按字母顺序" }));
    const alphaOrder = within(grid)
      .getAllByRole("button")
      .map((b) => b.getAttribute("aria-label"));
    expect(alphaOrder[0]).toBe("删除热词 CoreAudio");

    // Live search filter
    const searchInput = screen.getByRole("textbox", { name: "搜索已配置热词" });
    await user.type(searchInput, "Silero");
    expect(within(grid).getByText("Silero VAD")).toBeInTheDocument();
    expect(within(grid).queryByText("CoreAudio")).not.toBeInTheDocument();
    await user.clear(searchInput);

    // Delete hotword -> triggers Undo Toast -> click 撤销 restores via POST /api/v1/hotwords
    await user.click(screen.getByRole("button", { name: "删除热词 Silero VAD" }));
    await waitFor(() => {
      expect(screen.getByText("已删除热词「Silero VAD」")).toBeInTheDocument();
    });
    expect(within(grid).queryByText("Silero VAD")).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "撤销" }));
    await waitFor(() => {
      expect(within(screen.getByTestId("hotwords-chip-grid")).getByText("Silero VAD")).toBeInTheDocument();
    });
    expect(
      calls.some(
        (c) =>
          c.method === "POST" &&
          c.url === "/api/v1/hotwords" &&
          Array.isArray((c.body as { terms?: string[] })?.terms) &&
          (c.body as { terms: string[] }).terms.includes("Silero VAD"),
      ),
    ).toBe(true);

    // Accept suggestion & ignore suggestion
    await user.click(screen.getAllByRole("button", { name: "采纳" })[0]);
    await waitFor(() => {
      expect(within(screen.getByTestId("hotwords-chip-grid")).getByText("CrispASR")).toBeInTheDocument();
    });

    await user.click(screen.getByRole("button", { name: "忽略" }));
    await waitFor(() => {
      expect(screen.queryByText("Qwen3-ForcedAligner")).not.toBeInTheDocument();
    });

    // Bulk add preserves multi-word spacing while splitting commas
    const addInput = screen.getByRole("textbox", { name: "新增热词" });
    await user.type(addInput, "Process Tap, Ogg Opus");
    await user.click(screen.getByRole("button", { name: "添加热词" }));
    await waitFor(() => {
      expect(within(screen.getByTestId("hotwords-chip-grid")).getByText("Process Tap")).toBeInTheDocument();
      expect(within(screen.getByTestId("hotwords-chip-grid")).getByText("Ogg Opus")).toBeInTheDocument();
    });
  });

  it("serializes rapid consecutive deletes and converts pasted newlines into separate terms", async () => {
    let hotwords: HotwordItem[] = [
      { term: "WeSpeaker", created_at: "2027-01-02T10:00:00Z" },
      { term: "Silero VAD", created_at: "2027-01-01T10:00:00Z" },
      { term: "CoreAudio", created_at: "2026-12-30T10:00:00Z" },
    ];
    let releaseFirstDelete!: () => void;
    let inFlightDeletes = 0;
    let maxConcurrentDeletes = 0;
    const postedTerms: string[][] = [];

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? "GET";
        if (url === "/api/v1/hotwords" && method === "GET") {
          return new Response(JSON.stringify({ hotwords }), { status: 200 });
        }
        if (url === "/api/v1/hotwords/suggestions") {
          return new Response(JSON.stringify({ suggestions: [] }), { status: 200 });
        }
        if (url === "/api/v1/hotwords" && method === "DELETE") {
          const { terms } = JSON.parse(String(init?.body)) as { terms: string[] };
          inFlightDeletes += 1;
          maxConcurrentDeletes = Math.max(maxConcurrentDeletes, inFlightDeletes);
          if (terms[0] === "WeSpeaker") {
            await new Promise<void>((resolve) => {
              releaseFirstDelete = resolve;
            });
          }
          hotwords = hotwords.filter((h) => !terms.includes(h.term));
          inFlightDeletes -= 1;
          return new Response(
            JSON.stringify({ deleted: terms.length, total: hotwords.length, hotwords }),
            { status: 200 },
          );
        }
        if (url === "/api/v1/hotwords" && method === "POST") {
          const { terms } = JSON.parse(String(init?.body)) as { terms: string[] };
          postedTerms.push(terms);
          for (const t of terms) {
            hotwords = [{ term: t, created_at: "2027-01-02T12:00:00Z" }, ...hotwords];
          }
          return new Response(
            JSON.stringify({ added: terms.length, total: hotwords.length, hotwords }),
            { status: 200 },
          );
        }
        return new Response(JSON.stringify({}), { status: 200 });
      }),
    );

    const user = userEvent.setup();
    renderHotwords();

    await waitFor(() => {
      expect(screen.getByText("WeSpeaker")).toBeInTheDocument();
    });

    // Click two different deletes back-to-back while the first DELETE is still in flight.
    fireEvent.click(screen.getByRole("button", { name: "删除热词 WeSpeaker" }));
    fireEvent.click(screen.getByRole("button", { name: "删除热词 Silero VAD" }));
    await Promise.resolve();
    releaseFirstDelete();

    await waitFor(() => {
      const grid = screen.getByTestId("hotwords-chip-grid");
      expect(within(grid).queryByText("WeSpeaker")).not.toBeInTheDocument();
      expect(within(grid).queryByText("Silero VAD")).not.toBeInTheDocument();
      expect(within(grid).getByText("CoreAudio")).toBeInTheDocument();
    });
    expect(maxConcurrentDeletes).toBe(1);

    // Paste multiline text into single-line add input -> splits cleanly into distinct terms!
    const addInput = screen.getByRole("textbox", { name: "新增热词" });
    fireEvent.paste(addInput, {
      clipboardData: {
        getData: () => "FirstTerm\nSecondTerm\nProcess Tap",
      },
    });
    await user.click(screen.getByRole("button", { name: "添加热词" }));

    await waitFor(() => {
      expect(postedTerms[0]).toEqual(["FirstTerm", "SecondTerm", "Process Tap"]);
    });
  });
});
