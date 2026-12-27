#!/usr/bin/env node
/**
 * Zero-dependency Chrome DevTools Protocol (CDP) driver for verify-heard.
 * Requires Node 22+ (built-in WebSocket and fetch).
 *
 * Actions execute strictly in CLI flag order so chained sequences like
 * `--reload --wait-for ... --eval ... --wait-for ... --screenshot ...`
 * run deterministically.
 *
 * Usage:
 *   node .agents/skills/verify-heard/scripts/cdp-drive.mjs \
 *     --port 19222 \
 *     [--wait-ms 10000] \
 *     [--url http://127.0.0.1:18087/] \
 *     [--reload] \
 *     [--upload '#file-input=/path/to/audio.ogg'] \
 *     [--eval 'JS expression or statements'] \
 *     [--wait-for 'JS boolean expression'] \
 *     [--screenshot /tmp/heard-verify-evidence/out.png] \
 *     [--out-json]
 */

import fs from "node:fs";
import path from "node:path";

function parseArgs(argv) {
  const opts = {
    port: 19222,
    waitMs: 10000,
    outJson: false,
    steps: [],
  };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a === "--port") opts.port = Number(argv[++i]);
    else if (a === "--wait-ms") opts.waitMs = Number(argv[++i]);
    else if (a === "--out-json") opts.outJson = true;
    else if (a === "--url") opts.steps.push({ type: "url", value: argv[++i] });
    else if (a === "--reload") opts.steps.push({ type: "reload" });
    else if (a === "--eval") opts.steps.push({ type: "eval", value: argv[++i] });
    else if (a === "--wait-for") opts.steps.push({ type: "waitFor", value: argv[++i] });
    else if (a === "--upload") opts.steps.push({ type: "upload", value: argv[++i] });
    else if (a === "--screenshot") opts.steps.push({ type: "screenshot", value: argv[++i] });
    else {
      console.error(`Unknown argument: ${a}`);
      process.exit(2);
    }
  }
  return opts;
}

class CDPClient {
  constructor(wsUrl) {
    this.wsUrl = wsUrl;
    this.nextId = 1;
    this.pending = new Map();
    this.consoleErrors = [];
    this.pageExceptions = [];
  }

  async connect() {
    this.ws = new WebSocket(this.wsUrl);
    await new Promise((resolve, reject) => {
      this.ws.addEventListener("open", resolve, { once: true });
      this.ws.addEventListener("error", (e) => reject(new Error(String(e.message || "ws error"))), { once: true });
    });
    this.ws.addEventListener("message", (ev) => {
      const msg = JSON.parse(String(ev.data));
      if (msg.id && this.pending.has(msg.id)) {
        const { resolve, reject } = this.pending.get(msg.id);
        this.pending.delete(msg.id);
        if (msg.error) reject(new Error(`${msg.error.message} (${msg.error.code})`));
        else resolve(msg.result);
      } else if (msg.method === "Runtime.exceptionThrown") {
        const d = msg.params?.exceptionDetails;
        this.pageExceptions.push(d?.exception?.description || d?.text || "uncaught exception");
      } else if (msg.method === "Runtime.consoleAPICalled" && msg.params?.type === "error") {
        const text = (msg.params.args || []).map((x) => x.value ?? x.description ?? "").join(" ");
        this.consoleErrors.push(text);
      }
    });
  }

  send(method, params = {}) {
    const id = this.nextId++;
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      this.ws.send(JSON.stringify({ id, method, params }));
    });
  }

  async evalJS(expression) {
    const res = await this.send("Runtime.evaluate", {
      expression,
      awaitPromise: true,
      returnByValue: true,
    });
    if (res.exceptionDetails) {
      throw new Error(res.exceptionDetails.exception?.description || res.exceptionDetails.text || "JS eval error");
    }
    return res.result?.value;
  }

  async waitFor(expression, timeoutMs) {
    const deadline = Date.now() + timeoutMs;
    while (Date.now() < deadline) {
      const ok = await this.evalJS(`Boolean(${expression})`);
      if (ok) return true;
      await new Promise((r) => setTimeout(r, 150));
    }
    throw new Error(`Timed out after ${timeoutMs}ms waiting for: ${expression}`);
  }

  close() {
    try {
      this.ws.close();
    } catch {}
  }
}

async function main() {
  const opts = parseArgs(process.argv.slice(2));
  const targetsRes = await fetch(`http://127.0.0.1:${opts.port}/json/list`);
  if (!targetsRes.ok) {
    throw new Error(`Failed to query CDP target list on :${opts.port}: HTTP ${targetsRes.status}`);
  }
  const targets = await targetsRes.json();
  const page = targets.find((t) => t.type === "page" && t.webSocketDebuggerUrl);
  if (!page) {
    throw new Error(`No debuggable page target found on :${opts.port}`);
  }

  const cdp = new CDPClient(page.webSocketDebuggerUrl);
  await cdp.connect();
  try {
    await cdp.send("Page.enable");
    await cdp.send("Runtime.enable");
    await cdp.send("DOM.enable");

    const evalResults = [];
    const screenshots = [];

    for (const step of opts.steps) {
      if (step.type === "url") {
        await cdp.send("Page.navigate", { url: step.value });
        await cdp.waitFor('document.readyState === "complete"', opts.waitMs);
      } else if (step.type === "reload") {
        await cdp.send("Page.reload", { ignoreCache: true });
        await new Promise((r) => setTimeout(r, 400));
        await cdp.waitFor('document.readyState === "complete"', opts.waitMs);
      } else if (step.type === "upload") {
        const idx = step.value.indexOf("=");
        if (idx <= 0) throw new Error(`Invalid --upload format (expected selector=path): ${step.value}`);
        const selector = step.value.slice(0, idx);
        const filePath = path.resolve(step.value.slice(idx + 1));
        const { root } = await cdp.send("DOM.getDocument", { depth: -1 });
        const { nodeId } = await cdp.send("DOM.querySelector", { nodeId: root.nodeId, selector });
        if (!nodeId) throw new Error(`Upload selector not found: ${selector}`);
        await cdp.send("DOM.setFileInputFiles", { nodeId, files: [filePath] });
        await cdp.evalJS(`(() => {
          const el = document.querySelector(${JSON.stringify(selector)});
          if (el) el.dispatchEvent(new Event("change", { bubbles: true }));
        })()`);
      } else if (step.type === "eval") {
        evalResults.push(await cdp.evalJS(step.value));
      } else if (step.type === "waitFor") {
        await cdp.waitFor(step.value, opts.waitMs);
      } else if (step.type === "screenshot") {
        // Sticky .topbar overlays mid-page if scrolled down; always reset scroll first.
        await cdp.evalJS("window.scrollTo(0, 0);");
        await new Promise((r) => setTimeout(r, 150));
        const metrics = await cdp.send("Page.getLayoutMetrics");
        const content = metrics.cssContentSize || metrics.contentSize;
        const clip = {
          x: 0,
          y: 0,
          width: Math.max(1440, Math.ceil(content?.width || 1440)),
          height: Math.max(900, Math.ceil(content?.height || 900)),
          scale: 1,
        };
        const { data } = await cdp.send("Page.captureScreenshot", {
          format: "png",
          captureBeyondViewport: true,
          clip,
        });
        fs.mkdirSync(path.dirname(path.resolve(step.value)), { recursive: true });
        fs.writeFileSync(step.value, Buffer.from(data, "base64"));
        screenshots.push(step.value);
      }
    }

    const output = {
      evalResults,
      consoleErrors: cdp.consoleErrors,
      pageExceptions: cdp.pageExceptions,
      screenshots,
    };
    console.log(JSON.stringify(output, null, opts.outJson ? 0 : 2));
    if (cdp.consoleErrors.length > 0 || cdp.pageExceptions.length > 0) {
      process.exitCode = 1;
    }
  } finally {
    cdp.close();
  }
}

main().catch((err) => {
  console.error(err.stack || String(err));
  process.exit(1);
});
