<div align="center">

<img alt="heard logo" src="./apps/desktop/assets/app-icon.svg" width="88">

<h1>heard</h1>

<p>Self-hosted personal voice memory that records meetings silently and lets your AI assistant search everything you've said.</p>

<p>
  <a href="#quick-start">Quick Start</a> ·
  <a href="#why-heard">Why heard</a> ·
  <a href="#how-it-works">How It Works</a> ·
  <a href="#limitations--non-goals">Limitations</a> ·
  <a href="#documentation">Docs</a> ·
  <b>English</b> | <a href="./README.zh-CN.md">简体中文</a>
</p>

<p>
  <a href="https://github.com/tiaot33/heard/releases"><img src="https://img.shields.io/github/v/release/tiaot33/heard?style=flat-square" alt="Latest Release"></a>
  <a href="https://github.com/tiaot33/heard/actions/workflows/desktop-ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/tiaot33/heard/desktop-ci.yml?branch=main&style=flat-square&label=Desktop%20CI" alt="Desktop CI"></a>
  <a href="https://github.com/tiaot33/heard/actions/workflows/local-infer-ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/tiaot33/heard/local-infer-ci.yml?branch=main&style=flat-square&label=Local%20Infer%20CI" alt="Local Infer CI"></a>
  <a href="https://github.com/tiaot33/heard/actions/workflows/server-release.yml"><img src="https://img.shields.io/github/actions/workflow/status/tiaot33/heard/server-release.yml?branch=main&style=flat-square&label=Server%20GHCR" alt="Server GHCR"></a>
</p>

</div>

> [!TIP]
> **AI-assisted setup**: hand [`docs/ai-install.md`](docs/ai-install.md) to Claude Code, Cursor, Codex, or Antigravity to probe your machine, pick a transcription setup, install the server, and run a smoke test. *(Detailed guides under `docs/` and `apps/*/docs/` are currently in Simplified Chinese.)*

---

## Why heard

| Alternative | Common friction | What `heard` does instead |
| --- | --- | --- |
| **Meeting bots** (Otter, Fireflies) | A bot joins every call; transcripts live in a vendor cloud | Records locally at the OS audio layer with no bots or virtual drivers—left track is your mic, right track is remote audio |
| **Desktop-only apps** (Granola, Anarlog) | Misses phone calls and in-person talks | One inbox merges desktop recordings, `inbox/` drops, Web uploads, and Anker (`lark-cli`) / Plaud V2 sync, automatically folding duplicates while keeping all raw files |
| **Hardware/enterprise clouds** (Plaud, Feishu Minutes) | Vendor lock-in and limited external AI access | Single static Go binary (`CGO_ENABLED=0`) + single-file SQLite (full-text + semantic search), offline Web Console, and **10 MCP tools** (`POST /mcp`) |
| **Fixed cloud or 24/7 GPU** | Ongoing per-minute cloud bills or an always-on GPU box | Switch transcription tiers live in Settings without restarting: cloud APIs, optional Apple Silicon MLX, plus optional multimodal audio refinement |

Raw transcripts are never overwritten: optional LLM typo fixes are stored separately, and AI assistants must propose title, summary, or speaker edits as reviewable drafts (`propose_edit`) that you approve in the Web Console.

- **Tier 1 (Cloud ASR)**: Volcengine Seed-ASR 2.0, OpenAI-compatible ASR, or Deepgram.
- **Tier 2 (Local Apple Silicon)**: Optional `apps/local-infer` running MLX models on your Mac—keeps audio inside your private network and unloads the worker after 180 s idle.
- **Tier 3 (Audio Refinement, optional add-on)**: Sends short Ogg Opus clips to a multimodal model (`auto` or `manual`) to fix proper nouns and muffled phrases while keeping original timestamps.

---

## How It Works

Four decoupled components communicate over HTTP and JSON. **Arrows show who initiates each request**:

```mermaid
flowchart LR
    PC["apps/desktop & apps/recorder\nDual-track capture (Rust)"]
    Ext["External audio\nPocket recorders · inbox/"]
    Srv["apps/server (Go)\nSQLite memory · MCP · Web UI"]
    Cloud["Cloud APIs\nASR · Embedding · LLM"]
    Infer["apps/local-infer (optional)\nApple Silicon MLX"]
    AI["AI clients\nMCP + SKILL.md"]
    Web["Browser\nWeb Console"]

    PC -->|"HTTPS upload"| Srv
    Ext -->|"inbox/ · Web · pull sync"| Srv
    Srv -->|"HTTPS"| Cloud
    Srv -.->|"LAN / Tailscale"| Infer
    AI -->|"POST /mcp"| Srv
    Web -->|"GET /"| Srv
```

---

## Quick Start

Clone the repo first:

```bash
git clone https://github.com/tiaot33/heard.git
cd heard
```

### 1. Start the Server (`apps/server`)

**Docker (fastest, recommended for a VPS)** — `ghcr.io/tiaot33/heard-server:latest` bundles `heard`, `ffmpeg`, and local ONNX voiceprint/VAD models:

```bash
cd apps/server
mkdir -p data
cp config.example.yaml data/config.yaml
chmod 600 data/config.yaml
# Set server.auth_token, and set server.listen_addr="0.0.0.0:4327", server.data_dir="/data"
docker compose pull && docker compose up -d
```

**Local from source** — requires Go `1.27.3+`, Node.js `22+`, and `ffmpeg` (`make build` builds the embedded Web UI and static binary):

```bash
cd apps/server
make build
./bin/heard --listen 127.0.0.1:4327 --data-dir ./data
```

On `127.0.0.1` with no token set, `heard` auto-generates a `0600` Bearer token at `./data/auth_token`. Verify startup:

```bash
curl -fsS http://127.0.0.1:4327/healthz
# {"status":"ok"}
```

Open `http://127.0.0.1:4327/`, paste your token, and configure a transcription backend (cloud ASR key or local MLX) plus optional LLM / Embedding in **Settings**. For Linux volume permissions and public HTTPS reverse-proxy setup, see [`apps/server/docs/usage.md`](apps/server/docs/usage.md).

### 2. Install the Desktop Recorder (`apps/desktop`)

Download a release from [GitHub Releases](https://github.com/tiaot33/heard/releases), or package locally on macOS 14.4+ (Rust `1.97+`):

```bash
./apps/desktop/scripts/package-macos.sh --output-dir /tmp/heard-dist
open /tmp/heard-dist/Heard.app
```

In the settings window, enter your server root URL (e.g. `http://127.0.0.1:4327`, without `/api/v1/ingest/upload`) and `auth_token`, then grant mic and system audio permissions. See [`apps/desktop/docs/usage.md`](apps/desktop/docs/usage.md) for macOS permissions/Gatekeeper notes, or [`apps/recorder/docs/usage.md`](apps/recorder/docs/usage.md) for the headless CLI.

### 3. Connect Your AI Assistant

Add `heard` as a Streamable HTTP MCP server (replace with `https://<your-domain>/mcp` for remote servers) and load [`packages/skill/SKILL.md`](packages/skill/SKILL.md) in your client's skills or instructions directory:

```json
{
  "mcpServers": {
    "heard": {
      "type": "http",
      "url": "http://127.0.0.1:4327/mcp",
      "headers": { "Authorization": "Bearer <your-auth-token>" }
    }
  }
}
```

<details>
<summary>All 10 MCP tools exposed at <code>POST /mcp</code></summary>

| Tool | Read-only | Purpose |
| --- | :---: | --- |
| `search_memories` | Yes | Hybrid full-text and semantic search across transcripts and summaries |
| `list_sessions` | Yes | Daily timelines (`date` + `timezone`) and filtered session lists |
| `get_session_overview` | Yes | Summary, key conclusions, speaker stats, folded duplicates, and pending drafts |
| `get_transcript_page` | Yes | Paginated transcript slices (200–500 chars) with wall-clock timestamps |
| `list_speakers` | Yes | Known speaker directory, self flag, session counts, and voiceprint counts |
| `get_pipeline_status` | Yes | Queue depth, active jobs, redacted failures, and local-infer health |
| `get_voice_stats` | Yes | Natural day/week/month speaking stats (excludes noise & duplicates by default) |
| `propose_edit` | No | Submit human-reviewed drafts for title, summary, kind, tags, or speaker names |
| `manage_hotwords` | No | Read or atomically add/delete personal ASR hotwords |
| `relisten_audio_excerpt` | Yes | Clip up to 60 s of archived audio for multimodal verification of unclear speech |

</details>

### 4. Optional: Local Apple Silicon ASR (`apps/local-infer`)

Requires an Apple Silicon Mac (≥ 16 GB RAM recommended), [`uv`](https://docs.astral.sh/uv/), and `ffmpeg` (~11.3 GB disk for default models):

```bash
uv tool install --force "git+https://github.com/tiaot33/heard.git#subdirectory=apps/local-infer"
heard-local-infer
```

On the same machine, `apps/server` auto-discovers `http://127.0.0.1:8090` with zero config. For cross-machine Tailscale setup or 4-bit models, see [`apps/local-infer/docs/usage.md`](apps/local-infer/docs/usage.md).

---

## Components & Status

| Component | Role | Stack | Status |
| --- | --- | --- | --- |
| [`apps/desktop`](apps/desktop/README.md) | Native menu bar / tray app & settings UI | Rust (zero WebView) | **macOS 14.4+ verified**; Windows x64 CI-built, **untested on real hardware**; no Linux desktop |
| [`apps/recorder`](apps/recorder/README.md) | Headless dual-track CLI/daemon & core library | Rust (CoreAudio / WASAPI, Ogg Opus) | **macOS 14.4+ verified** (incl. AirPods recovery); Windows **untested on real hardware** |
| [`apps/server`](apps/server/README.md) | Inbox, pipeline, voiceprint, SQLite, MCP & Web UI | Go `1.27.3` (`CGO_ENABLED=0`) + React/Vite | **Core stack & Anker `lark-cli` verified**; Plaud V2 real-device sync pending |
| [`apps/local-infer`](apps/local-infer/README.md) | Optional passive local ASR + diarization | Python (`uv` + FastAPI + `mlx-audio`) | **Apple Silicon (M1 Max) verified** (Apple Silicon macOS only) |
| [`packages/skill`](packages/skill/SKILL.md) | AI agent rules for querying & proposing drafts | Markdown (`SKILL.md`) | **Aligned with all 10 MCP tools** |

---

## Limitations & Non-Goals

- **Non-goals**: No custom recording hardware, no team/enterprise multi-tenancy (single-user personal archive), and no meeting bots joining calls.
- **Capture blind spots**: Desktop capture cannot record phone calls on earbuds or mobile WeChat voice (import via pocket recorders or manual upload); tabs in the same browser share one OS audio process and cannot be split per tab.
- **Platform & hardware status**: Linux runs `apps/server` only; `apps/local-infer` is Apple Silicon macOS only; Windows desktop/recorder builds and real hardware-bound Plaud V2 sync have not yet been verified end-to-end.
- **Calibration & encryption**: Cross-session voiceprint thresholds work best after calibrating on your own audio (see [`apps/server/docs/usage.md`](apps/server/docs/usage.md)); at-rest archive encryption is deferred in favor of host disk encryption.

---

## Documentation

| Document | Covers |
| --- | --- |
| [`docs/ai-install.md`](docs/ai-install.md) | AI-assisted 4-step install & verification runbook |
| [`docs/usage.md`](docs/usage.md) | Deployment topologies, hardware sync, voiceprint calibration & troubleshooting |
| [`docs/configuration.md`](docs/configuration.md) | Config precedence, paired URL/token matrix, ports/IPC & env var reference |
| [`docs/development.md`](docs/development.md) | Toolchains, build boundaries, test/license matrix & local 3-component E2E |
| [`docs/architecture.md`](docs/architecture.md) | 4-layer architecture, data flow, license boundaries & benchmarks |

<details>
<summary>Per-component docs, contracts & design ADRs</summary>

| Component | Entry | Usage | Config | Development | Architecture |
| --- | --- | --- | --- | --- | --- |
| **Desktop** (`apps/desktop`) | [README](apps/desktop/README.md) | [Usage](apps/desktop/docs/usage.md) | [Config](apps/desktop/docs/configuration.md) | [Dev](apps/desktop/docs/development.md) | [Architecture](apps/desktop/docs/architecture.md) |
| **Recorder** (`apps/recorder`) | [README](apps/recorder/README.md) | [Usage](apps/recorder/docs/usage.md) | [Config](apps/recorder/docs/configuration.md) | [Dev](apps/recorder/docs/development.md) | [Architecture](apps/recorder/docs/architecture.md) |
| **Server** (`apps/server`) | [README](apps/server/README.md) | [Usage](apps/server/docs/usage.md) | [Config](apps/server/docs/configuration.md) | [Dev](apps/server/docs/development.md) | [Architecture](apps/server/docs/architecture.md) |
| **Local Infer** (`apps/local-infer`) | [README](apps/local-infer/README.md) | [Usage](apps/local-infer/docs/usage.md) | [Config](apps/local-infer/docs/configuration.md) | [Dev](apps/local-infer/docs/development.md) | [Architecture](apps/local-infer/docs/architecture.md) |

- Same-host ONNX helper: [`apps/server/tools/onnx-helper/README.md`](apps/server/tools/onnx-helper/README.md)
- Contracts & Skill: [`contracts/ingest-meta.schema.json`](contracts/ingest-meta.schema.json) · [`contracts/mcp-tools.md`](contracts/mcp-tools.md) · [`packages/skill/SKILL.md`](packages/skill/SKILL.md)
- ADRs & Research: [`docs/local-infer-architecture.md`](docs/local-infer-architecture.md) · [`docs/desktop-gui-adr.md`](docs/desktop-gui-adr.md) · [`docs/background-handoff.md`](docs/background-handoff.md) · [`docs/research/desktop-meeting-audio-capture/report.md`](docs/research/desktop-meeting-audio-capture/report.md) ([verify](docs/research/desktop-meeting-audio-capture/verify.md)) · [`AGENTS.md`](AGENTS.md)

</details>
