---
name: verify-heard-invariants
description: "Formally verify and property-check critical concurrency, billing-idempotency, audio/transcript data-structure, and secret-redaction invariants in `tiaot33/heard` (`apps/server`). Use whenever modifying runtime pipeline hot-swap, `LocalInferMonitor`, `Service` voiceprint snapshots, `SeedASR` submit/query retries, `voiceprint.SelectCleanSpans`, word-timestamp shifting, sparse transcript correction (`[Hard Speech]` guardrails), or pipeline settings secret redaction."
---

# Verify `heard` Invariants

Formal model checks (TLA+/TLC via `/statechart`) and real-code Go property checks (`go test -overlay`) for the promises in `apps/server` where a subtle bug causes silent data corruption, duplicate cloud billing, voiceprint cross-model pollution, or secret leakage, and normal unit tests rarely trigger the bad interleaving or input.

---

## Verified Properties (Plain Language)

You do not need to read TLA+ to understand what each check guarantees and what user harm it prevents:

| Check | Tool | Plain-Language Promise | User Harm if Broken |
|---|---|---|---|
| **Runtime Hot-Swap & Voiceprint** (`models/RuntimeHotSwap.tla`) | TLA+/TLC (`/statechart`) | 1. **`InvInFlightJobIsolation`**: An in-flight voiceprint job finishes against the same extractor and `model_id` generation it started with, even during concurrent Web settings hot-swaps.<br>2. **`InvStaleProbeSafety`**: A slow `/healthz` probe from an old `local-infer` URL never overwrites the online status or `model_id` of a newly configured node.<br>3. **`InvTwoPhaseConsistency`**: A failed provider build or failed SQLite write during `PUT /api/v1/settings/pipeline` never leaves memory, worker, service, or monitor diverged from SQLite.<br>4. **`InvServiceBackfillSnapshot`**: A voiceprint backfill check that passes `enabled` never runs SQL with an empty `model_id = ""` across a concurrent hot-swap. | Embeddings tagged with the wrong model ID, broken speaker matching, silently diverged live vs stored settings, or backfill erroneously re-enqueuing every historical and user-revoked session. |
| **Seed-ASR Idempotency** (`models/SeedASRIdempotency.tla`) | TLA+/TLC (`/statechart`) | 1. **`InvNoDuplicateBilling`**: A single `SeedASR.Transcribe` call never issues a second `/submit` after Volcano Engine has already accepted a billable job.<br>2. **`InvNoResubmitAfterAccept`**: Once accepted (including HTTP 200 `20000001`/`20000002` or ambiguous failures like EOF/5xx/HTTP 200 `50xxxx`/empty header), the client never allocates a fresh `X-Api-Request-Id` and re-enters `/submit` without `/query` confirming task-not-found.<br>3. **`InvBoundedByCtx` & `NoDeadlock`**: Ambiguous submit/query retries always respect `ctx`/timeout bounds and terminate cleanly. | Paying twice for the same audio file on transient network/gateway glitches, or a worker goroutine hanging indefinitely on stuck polls. |
| **`#83` Clean-Span Slicer & Word Shifting** (`properties/prop83_slicer_test.go`, `properties/prop83_85_pipeline_test.go`) | Go property tests (`go test -overlay`) | `SelectCleanSpans` always emits non-negative, strictly monotonic, non-overlapping spans (`>= 2000ms`, `TotalMs <= TargetSliceMaxMs`, free of cross-speaker overlap) even on overlapping same-speaker segments, negative `StartMs`, and malformed/adversarial `words_json`. `NormalizeMixedSegments` and `shiftWordsJSON` always produce valid JSON with `0 <= StartMs <= EndMs` and finite `[0, 1]` confidence. | Corrupted or duplicated audio stitched into voiceprint slices, negative timestamps breaking `ffmpeg`, or malformed `words_json` crashing downstream consumers. |
| **`#85` Sparse Correction Immutability & `[Hard Speech]` Guardrail** (`properties/prop83_85_pipeline_test.go`) | Go property tests (`go test -overlay`) | `ApplySparseCorrections` and `ApplyAudioSparseCorrections` never mutate input segment metadata (`StartMs`, `EndMs`, `WordsJSON`, `SpeakerLabel`, raw `Text`) and reject control characters, speaker/seq prefix injection, and out-of-window edits. In pure-text mode (`audioAttached = false`), ANY edit matching or overlapping `[Hard Speech]` (full placeholder, case/space variant, inner substring, or spanning text) is always rejected and never added to `SessionGlossary`. | Hallucinated speech silently replacing `[Hard Speech]` without audio, corrupted raw transcripts/timestamps, or hallucinated glossary entries poisoning later windows. |
| **`#87` Pipeline Secret Non-Leakage & Ogg Opus Probe** (`properties/prop87_secrets_test.go`) | Go property tests (`go test -overlay`) | `GET /api/v1/settings/pipeline` and `POST /api/v1/settings/pipeline/test` never leak any plaintext API key (even when adversarial upstreams echo `Authorization`/`X-Api-Key` in HTTP 400/401/403/500/502 error bodies), cross-origin tests without an explicit key never contact the foreign origin, and audio-grounded correction probes always send valid Ogg Opus (`format: "ogg"`, `OggS` header). | API key exfiltration through Web responses/logs, SSRF-style saved-secret leakage to another host, or accidental regression back to LGPL MP3 probes. |

---

## Tool Choice Rationale

- **TLA+ / TLC via `/statechart`** for `RuntimeHotSwap` and `SeedASRIdempotency`: both bugs found in the prior audit (`Service.TriggerVoiceprintBackfill` TOCTOU and `SeedASR` HTTP 200 non-zero duplicate submit) were event-ordering / state-machine interleaving defects. Exhaustive bounded model checking checks every reachable interleaving and renders the shortest counterexample in plain words.
- **Real-code Go property tests via `go test -overlay`** for `#83`, `#85`, and `#87`: data-structure invariants (`SelectCleanSpans`, `shiftWordsJSON`, `ApplySparseCorrections`) and HTTP redaction logic must run directly against the real Go implementation with randomized adversarial inputs rather than a hand-written model. Using `go test -overlay` with a temporary overlay outside the repository keeps `apps/server` clean with zero untracked files.

---

## Coverage Record

- **`sync_commit`**: `119dc515be6dbe9bb5cbf81e10aa7517ba0c9533`

### Covered Files & Functions

1. **Model 1 — `models/RuntimeHotSwap.tla` (`models/RuntimeHotSwap.cfg`, `models/RuntimeHotSwap.view.mjs`)**:
   - `apps/server/internal/httpapi/pipeline_settings.go`: `PipelineSettingsManager.Update`, `Snapshot`
   - `apps/server/cmd/heard/main.go`: `settingsMgr.SetApplyHook`, `resolveVoiceprint`, `buildWorkerVoiceprintConfig`, `buildServiceVoiceprintConfig`
   - `apps/server/internal/pipeline/worker.go`: `Worker.SwapRuntime`, `Worker.ProcessNext`, `Worker.effectiveClaimTypes`
   - `apps/server/internal/pipeline/voiceprint.go`: `Worker.runVoiceprintJob`, `Worker.runNormalSessionVoiceprint`, `validateExtractResponse`
   - `apps/server/internal/provider/local_infer.go`: `LocalInferMonitor.Reconfigure`, `LocalInferMonitor.ProbeOnce`, `LocalInferMonitor.Run`
   - `apps/server/internal/service/voiceprint.go`: `Service.UpdateVoiceprint`, `Service.voiceprintSnapshot`, `Service.voiceprintEnabled`, `Service.voiceprintModelID`, `Service.TriggerVoiceprintBackfill`, `Service.GetVoiceprintStatus`, `Service.MergeSpeakers`, `Service.ListUnmatchedVoiceprintClusters`
   - **Bounds & assumptions**: 2 endpoints `{"A", "B"}` with distinct models `{"mA", "mB"}`, `MaxSwaps = 2` (covers `A -> B -> A` round-trip), 2 concurrent `PUT` callers contending on `m.mu`, periodic `ProbeOnce` allowed while online, 1 in-flight worker voiceprint job, 1 concurrent `Service.TriggerVoiceprintBackfill` caller. Assumes `LocalInferMonitor.ProbeOnce` singleflight keeps at most one active probe per generation, strict lock order `s.vpMu -> monitor.mu`, and each node reports a self-consistent `model_id`.

2. **Model 2 — `models/SeedASRIdempotency.tla` (`models/SeedASRIdempotency.cfg`, `models/SeedASR.view.mjs`)**:
   - `apps/server/internal/provider/seed_asr.go`: `SeedASR.Transcribe`, `SeedASR.seedStatusToAPIError`, `isRetryableSeedErr`, `isAmbiguousSubmitFailure`, `isSeedTaskNotFound`, `SeedASR.probeSubmittedTask`, `SeedASR.submitWithRetry`, `SeedASR.pollResult`
   - **Bounds & assumptions**: `MaxRetries = 1`, `MaxTicks = 3` (models finite `ctx`/`seed_timeout` deadline). Assumes Volcano Engine does not return `404` / `45000001 "task not found"` on `/query` for a `reqID` it already accepted and billed.

3. **Real-Code Go Property Suite — `properties/` (`scripts/run-properties.sh`)**:
   - `apps/server/internal/voiceprint/slicer.go`: `SelectCleanSpans`, `SelectCleanSpansForAligned`, `parseSegmentWords`, `trimCleanSpan`, `dedupeCleanSpans`, `buildCleanSelection`
   - `apps/server/internal/pipeline/merge.go`: `NormalizeMixedSegments`, `encodeASRWordsJSON`, `shiftWordsJSON`
   - `apps/server/internal/pipeline/correct.go`: `ApplySparseCorrections`, `ApplyAudioSparseCorrections`, `applySparseCorrectionsWithGlossary`, `isHardSpeechPlaceholder`, `containsHardSpeechPlaceholder`, `findHardSpeechByteRanges`, `overlapsAnyByteRange`, `introducesSpeakerOrSeqPrefix`, `exceedsRewriteLimit`
   - `apps/server/internal/httpapi/pipeline_settings.go`: `PipelineSettingsManager.Snapshot`, `MaskSecret`, `TestConnectivity`, `testLocalInfer`, `testSeedASR`, `testLLM`, `testCorrection`, `redactProbeSecret`
   - `apps/server/internal/provider/openai_llm.go`: `SilentProbeOggOpusBytes`, `OpenAICompatLLM.Probe`
   - `apps/server/internal/provider/seed_asr.go`: `sanitizeSecret`
   - **Bounds**: 1,000 randomized trials for non-overlapping slicer, word shift/clamp, and correction immutability; 500 trials for adversarial overlapping/negative slicer inputs; 300 trials for pure-text `[Hard Speech]` full + inner-substring + overlap rejection; 100 trials × 4 targets (400 error-echo probes) for secret non-leakage + Ogg Opus probe verification.

### What Is NOT Covered

- SQLite power-loss crash recovery between `SaveRuntimePipelineSettings` commit and process crash (cold start reloads SQLite).
- Cross-process restarts / multiple `heard` processes sharing one SQLite file (unsupported by single-user architecture).
- Real Volcano Engine network behavior, real `ffmpeg` transcoding output quality, or `apps/recorder` / `apps/desktop` native OS audio capture.
- Memory safety or Rust concurrency inside `apps/local-infer`.

---

## Step 1: Check Whether a Change Touches Covered Code

Before editing or reviewing a PR, diff from `sync_commit` against all covered files:

```sh
git diff --stat 119dc515be6dbe9bb5cbf81e10aa7517ba0c9533..HEAD -- \
  apps/server/cmd/heard/main.go \
  apps/server/internal/httpapi/pipeline_settings.go \
  apps/server/internal/pipeline/worker.go \
  apps/server/internal/pipeline/voiceprint.go \
  apps/server/internal/pipeline/merge.go \
  apps/server/internal/pipeline/correct.go \
  apps/server/internal/provider/local_infer.go \
  apps/server/internal/provider/seed_asr.go \
  apps/server/internal/provider/openai_llm.go \
  apps/server/internal/service/voiceprint.go \
  apps/server/internal/voiceprint/slicer.go
```

Also check for functions moved, renamed, or newly added that mutate the same shared state (`s.vp`, `m.gen`, `m.online`, `reqID`, `SelectCleanSpans`, `ApplySparseCorrections`, `MaskSecret`, `redactProbeSecret`).

---

## Step 2: Run the Checks

### A. TLA+ Models (via `/statechart`)

Use the pstack `/statechart` skill to run TLC on both specs with their matching config and view files, directing generated outputs to a fresh scratch directory under `/tmp` outside this repo (never commit `.out`, `.mmd`, or TLC state folders into the repo). Always read every result through `/statechart` so any violation appears as a shortest path in plain words and clean models within budget draw a Mermaid statechart:

- **Model 1 (Runtime Hot-Swap & Voiceprint)**:
  - Spec: `.agents/skills/verify-heard-invariants/models/RuntimeHotSwap.tla`
  - Config: `.agents/skills/verify-heard-invariants/models/RuntimeHotSwap.cfg`
  - View: `.agents/skills/verify-heard-invariants/models/RuntimeHotSwap.view.mjs`
  - Output dir: fresh `/tmp/heard-statechart-hotswap-<run>`
- **Model 2 (Seed-ASR Idempotency)**:
  - Spec: `.agents/skills/verify-heard-invariants/models/SeedASRIdempotency.tla`
  - Config: `.agents/skills/verify-heard-invariants/models/SeedASRIdempotency.cfg`
  - View: `.agents/skills/verify-heard-invariants/models/SeedASR.view.mjs`
  - Output dir: fresh `/tmp/heard-statechart-seedasr-<run>`

Read each `/statechart` `report.md` (and `chart.mmd` when state count is within chart budget). Every invariant (`InvInFlightJobIsolation`, `InvStaleProbeSafety`, `InvTwoPhaseConsistency`, `InvServiceBackfillSnapshot`, `InvNoDuplicateBilling`, `InvNoResubmitAfterAccept`, `InvBoundedByCtx`, and `NoDeadlock`) must pass with zero violations.

### B. Real-Code Go Property Suite (one command)

```sh
bash .agents/skills/verify-heard-invariants/scripts/run-properties.sh
```

The script creates a temporary `overlay.json` in `mktemp -d`, runs `go test -overlay` from `apps/server`, cleans up the temp directory on exit, and leaves `apps/server` untouched.

---

## Step 3: Distinguish a Real Bug from Model Drift

1. **If a Go property test fails**: it ran directly on real code. Inspect the failing trial counterexample. Unless the PR intentionally changed the documented contract (with explicit evidence in tests/docs/commit message), treat it as a **real bug** and report it. Never weaken the property to make it pass.
2. **If a TLA+ invariant fails**:
   - First check whether the model still accurately reflects the current Go code (every atomic step in TLA+ must match an indivisible step in Go).
   - **Replay the shortest counterexample from `/statechart`'s `report.md` against the real Go code** (one step per action in a targeted Go test).
   - If the real code reproduces the failure, it is a **real bug** — report it with the plain-language counterexample and live repro.
   - If the real code prevents the step (for example, a new lock or guard was added), the failure is **model drift** — update the model strictly from the code, not from what makes TLC pass.

---

## Step 4: Able-to-Fail Gate & Updating `sync_commit`

Before updating `sync_commit` after syncing a model or property harness to new code:

1. **Prove Able-to-Fail on a temporary scratch mutation** (in `/tmp` or a temporary Go overlay — never commit the break):
   - For TLA+: remove or weaken one guarded check (e.g. remove `monGen = probeGen` in `ProbeComplete`, split `SvcBackfillSnapshot` into separate enabled/model reads, or route `SubmitHTTP200UnexpectedOr50xxxx` back to `"submitting"` without probing `/query`), run `/statechart`, and confirm TLC produces the expected shortest counterexample.
   - For Go properties: introduce a temporary overlaid mutation (e.g. remove `!audioAttached && touchesHardSpeech` in `correct.go`, remove `dedupeCleanSpans` in `slicer.go`, or return plaintext in `MaskSecret`), run `scripts/run-properties.sh` (or the temp overlay), and confirm the matching `TestProp*` fails immediately.
2. **Drop the scratch mutation** and confirm the clean check passes again.
3. Only after confirming every covered file/function matches `HEAD` and all checks pass cleanly, advance `sync_commit` in this file to the verified commit SHA.

For periodic drift audits after merges that skipped this skill, use `/maintain-formal-verification-skill`.
