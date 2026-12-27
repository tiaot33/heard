---- MODULE RuntimeHotSwap ----
EXTENDS Naturals

\* Faithful TLA+ model of heard @ 119dc515be6dbe9bb5cbf81e10aa7517ba0c9533 (post-PR #100)
\* Covered files & functions:
\*   - apps/server/internal/httpapi/pipeline_settings.go: PipelineSettingsManager.Update (m.mu serialized)
\*   - apps/server/cmd/heard/main.go: SetApplyHook, resolveVoiceprint,
\*       buildWorkerVoiceprintConfig, buildServiceVoiceprintConfig (single StatusFunc)
\*   - apps/server/internal/pipeline/worker.go: Worker.SwapRuntime, Worker.ProcessNext
\*   - apps/server/internal/pipeline/voiceprint.go: runVoiceprintJob, validateExtractResponse
\*   - apps/server/internal/provider/local_infer.go: LocalInferMonitor.Reconfigure, ProbeOnce, Run
\*   - apps/server/internal/service/voiceprint.go: Service.UpdateVoiceprint,
\*       voiceprintSnapshot (s.vpMu.RLock -> single StatusFunc -> monitor.Status),
\*       TriggerVoiceprintBackfill, GetVoiceprintStatus, MergeSpeakers, ListUnmatchedVoiceprintClusters

CONSTANTS
    MaxSwaps    \* Bound on committed hot-swaps to keep state space finite

Nodes == {"A", "B"}
Putters == {1, 2} \* Two concurrent PUT callers contending for m.mu

ModelOf(n) ==
    IF n = "A" THEN "mA"
    ELSE IF n = "B" THEN "mB"
    ELSE "none"

VARIABLES
    \* Persistent & manager state (pipeline_settings.go)
    dbCfg,          \* Persisted runtime_settings in SQLite ("A" or "B")
    memCfg,         \* PipelineSettingsManager.effective ("A" or "B")
    putOwner,       \* 0 (unlocked) or p \in Putters holding m.mu
    putPhase,       \* "idle" | "building" | "persisting" | "committing_svc" | "committing_worker"
    putTarget,      \* Target node for active PUT ("A" or "B")
    swapsDone,      \* Number of completed hot-swaps (bounded by MaxSwaps)

    \* LocalInferMonitor state (provider/local_infer.go)
    monGen,         \* Monotonic generation counter m.gen
    monURL,         \* Monitored target URL ("A" or "B")
    monOnline,      \* BOOLEAN
    monModel,       \* Cached VoiceprintModelID ("none", "mA", "mB")
    probeActive,    \* BOOLEAN: whether a probe goroutine is in flight (singleflight per generation)
    probeGen,       \* Generation captured when probe started
    probeTarget,    \* Target URL captured when probe started

    \* Worker runtime & per-generation cachedModelID (worker.go + main.go)
    workerCfg,      \* Active workerRuntime endpoint ("A" or "B")
    cachedModel,    \* Function [Nodes -> {"none", "mA", "mB"}] for each generation's atomic.Value cache

    \* In-flight voiceprint job (worker.go ProcessNext -> voiceprint.go runVoiceprintJob)
    jobPhase,       \* "idle" | "claimed" | "model_resolved" | "validated" | "validation_mismatch"
    jobRT,          \* Captured immutable workerRuntime endpoint ("none", "A", "B")
    jobModelID,     \* vpModelID resolved at runVoiceprintJob ("none", "mA", "mB")

    \* Concurrent Service.TriggerVoiceprintBackfill (service/voiceprint.go:85-128, 899-915)
    svcCfg,         \* Service.vp endpoint ("A" or "B")
    svcPhase,       \* "idle" | "snapshotted" | "query_ran"
    svcQueryModel   \* ModelID captured atomically by voiceprintSnapshot() and passed to SQL ("none", "mA", "mB")

vars == <<
    dbCfg, memCfg, putOwner, putPhase, putTarget, swapsDone,
    monGen, monURL, monOnline, monModel, probeActive, probeGen, probeTarget,
    workerCfg, cachedModel,
    jobPhase, jobRT, jobModelID,
    svcCfg, svcPhase, svcQueryModel
>>

Init ==
    /\ dbCfg = "A"
    /\ memCfg = "A"
    /\ putOwner = 0
    /\ putPhase = "idle"
    /\ putTarget = "A"
    /\ swapsDone = 0
    /\ monGen = 1
    /\ monURL = "A"
    /\ monOnline = TRUE
    /\ monModel = "mA"
    /\ probeActive = FALSE
    /\ probeGen = 0
    /\ probeTarget = "A"
    /\ workerCfg = "A"
    /\ cachedModel = [n \in Nodes |-> IF n = "A" THEN "mA" ELSE "none"]
    /\ jobPhase = "idle"
    /\ jobRT = "none"
    /\ jobModelID = "none"
    /\ svcCfg = "A"
    /\ svcPhase = "idle"
    /\ svcQueryModel = "none"

\* ------------------------------------------------------------------
\* 1. Two-phase PipelineSettingsManager.Update (serialized by m.mu)
\* ------------------------------------------------------------------
PutStart ==
    /\ putOwner = 0
    /\ putPhase = "idle"
    /\ swapsDone < MaxSwaps
    /\ \E p \in Putters, target \in Nodes :
        /\ target # memCfg
        /\ putOwner' = p
        /\ putPhase' = "building"
        /\ putTarget' = target
    /\ UNCHANGED <<
        dbCfg, memCfg, swapsDone,
        monGen, monURL, monOnline, monModel, probeActive, probeGen, probeTarget,
        workerCfg, cachedModel,
        jobPhase, jobRT, jobModelID,
        svcCfg, svcPhase, svcQueryModel
       >>

PutBuildFail ==
    /\ putPhase = "building"
    /\ putOwner' = 0
    /\ putPhase' = "idle"
    /\ UNCHANGED <<
        dbCfg, memCfg, putTarget, swapsDone,
        monGen, monURL, monOnline, monModel, probeActive, probeGen, probeTarget,
        workerCfg, cachedModel,
        jobPhase, jobRT, jobModelID,
        svcCfg, svcPhase, svcQueryModel
       >>

PutBuildOK ==
    /\ putPhase = "building"
    /\ putPhase' = "persisting"
    /\ UNCHANGED <<
        dbCfg, memCfg, putOwner, putTarget, swapsDone,
        monGen, monURL, monOnline, monModel, probeActive, probeGen, probeTarget,
        workerCfg, cachedModel,
        jobPhase, jobRT, jobModelID,
        svcCfg, svcPhase, svcQueryModel
       >>

PutPersistFail ==
    /\ putPhase = "persisting"
    /\ putOwner' = 0
    /\ putPhase' = "idle"
    /\ UNCHANGED <<
        dbCfg, memCfg, putTarget, swapsDone,
        monGen, monURL, monOnline, monModel, probeActive, probeGen, probeTarget,
        workerCfg, cachedModel,
        jobPhase, jobRT, jobModelID,
        svcCfg, svcPhase, svcQueryModel
       >>

\* pipeline_settings.go Update -> main.go SetApplyHook commit(): localInferMonitor.Reconfigure
PutPersistAndReconfigureMonitor ==
    /\ putPhase = "persisting"
    /\ dbCfg' = putTarget
    /\ memCfg' = putTarget
    /\ monGen' = monGen + 1
    /\ monURL' = putTarget
    /\ monOnline' = FALSE
    /\ monModel' = "none"
    /\ putPhase' = "committing_svc"
    /\ UNCHANGED <<
        putOwner, putTarget, swapsDone,
        probeActive, probeGen, probeTarget,
        workerCfg, cachedModel,
        jobPhase, jobRT, jobModelID,
        svcCfg, svcPhase, svcQueryModel
       >>

\* main.go SetApplyHook commit(): appSvc.UpdateVoiceprint (acquires s.vpMu.Lock)
PutCommitService ==
    /\ putPhase = "committing_svc"
    /\ svcCfg' = putTarget
    /\ putPhase' = "committing_worker"
    /\ UNCHANGED <<
        dbCfg, memCfg, putOwner, putTarget, swapsDone,
        monGen, monURL, monOnline, monModel, probeActive, probeGen, probeTarget,
        workerCfg, cachedModel,
        jobPhase, jobRT, jobModelID,
        svcPhase, svcQueryModel
       >>

\* main.go SetApplyHook commit(): pipelineWorker.SwapRuntime and release m.mu
PutCommitWorker ==
    /\ putPhase = "committing_worker"
    /\ workerCfg' = putTarget
    /\ putOwner' = 0
    /\ putPhase' = "idle"
    /\ swapsDone' = swapsDone + 1
    /\ UNCHANGED <<
        dbCfg, memCfg, putTarget,
        monGen, monURL, monOnline, monModel, probeActive, probeGen, probeTarget,
        cachedModel,
        jobPhase, jobRT, jobModelID,
        svcCfg, svcPhase, svcQueryModel
       >>

\* ------------------------------------------------------------------
\* 2. LocalInferMonitor.ProbeOnce (provider/local_infer.go:383-460)
\*    Periodic poll can start even while monOnline = TRUE.
\* ------------------------------------------------------------------
ProbeStart ==
    /\ ~probeActive
    /\ probeActive' = TRUE
    /\ probeGen' = monGen
    /\ probeTarget' = monURL
    /\ UNCHANGED <<
        dbCfg, memCfg, putOwner, putPhase, putTarget, swapsDone,
        monGen, monURL, monOnline, monModel,
        workerCfg, cachedModel,
        jobPhase, jobRT, jobModelID,
        svcCfg, svcPhase, svcQueryModel
       >>

ProbeComplete ==
    /\ probeActive
    /\ probeActive' = FALSE
    /\ IF monGen = probeGen THEN
           /\ monOnline' = TRUE
           /\ monModel' = ModelOf(probeTarget)
       ELSE
           \* Stale probe discarded by generation guard (local_infer.go:421)
           UNCHANGED <<monOnline, monModel>>
    /\ UNCHANGED <<
        dbCfg, memCfg, putOwner, putPhase, putTarget, swapsDone,
        monGen, monURL, probeGen, probeTarget,
        workerCfg, cachedModel,
        jobPhase, jobRT, jobModelID,
        svcCfg, svcPhase, svcQueryModel
       >>

\* ------------------------------------------------------------------
\* 3. Worker in-flight voiceprint job (worker.go + voiceprint.go + main.go)
\* ------------------------------------------------------------------
WorkerClaimVoiceprintJob ==
    /\ jobPhase = "idle"
    /\ monURL = workerCfg
    /\ monOnline
    /\ monModel # "none"
    /\ jobPhase' = "claimed"
    /\ jobRT' = workerCfg
    /\ cachedModel' = [cachedModel EXCEPT ![workerCfg] = monModel]
    /\ UNCHANGED <<
        dbCfg, memCfg, putOwner, putPhase, putTarget, swapsDone,
        monGen, monURL, monOnline, monModel, probeActive, probeGen, probeTarget,
        workerCfg,
        jobModelID,
        svcCfg, svcPhase, svcQueryModel
       >>

WorkerResolveJobModel ==
    /\ jobPhase = "claimed"
    /\ LET resolved ==
            IF monURL = jobRT /\ monModel # "none"
            THEN monModel
            ELSE cachedModel[jobRT]
       IN
        /\ jobModelID' = resolved
        /\ cachedModel' = IF monURL = jobRT /\ monModel # "none"
                          THEN [cachedModel EXCEPT ![jobRT] = monModel]
                          ELSE cachedModel
    /\ jobPhase' = "model_resolved"
    /\ UNCHANGED <<
        dbCfg, memCfg, putOwner, putPhase, putTarget, swapsDone,
        monGen, monURL, monOnline, monModel, probeActive, probeGen, probeTarget,
        workerCfg,
        jobRT,
        svcCfg, svcPhase, svcQueryModel
       >>

WorkerExtractAndValidate ==
    /\ jobPhase = "model_resolved"
    /\ LET respModel == ModelOf(jobRT)
       IN
        IF jobModelID # "none" /\ jobModelID = respModel
        THEN jobPhase' = "validated"
        ELSE jobPhase' = "validation_mismatch"
    /\ UNCHANGED <<
        dbCfg, memCfg, putOwner, putPhase, putTarget, swapsDone,
        monGen, monURL, monOnline, monModel, probeActive, probeGen, probeTarget,
        workerCfg, cachedModel,
        jobRT, jobModelID,
        svcCfg, svcPhase, svcQueryModel
       >>

WorkerJobReset ==
    /\ jobPhase = "validated"
    /\ jobPhase' = "idle"
    /\ jobRT' = "none"
    /\ jobModelID' = "none"
    /\ UNCHANGED <<
        dbCfg, memCfg, putOwner, putPhase, putTarget, swapsDone,
        monGen, monURL, monOnline, monModel, probeActive, probeGen, probeTarget,
        workerCfg, cachedModel,
        svcCfg, svcPhase, svcQueryModel
       >>

\* ------------------------------------------------------------------
\* 4. Service.TriggerVoiceprintBackfill (service/voiceprint.go:85-106, 899-907)
\*    PR #100: voiceprintSnapshot() holds s.vpMu.RLock() and invokes
\*    StatusFunc() ONCE (which reads monitor.Status() once under monitor.mu).
\*    When enabled=false or modelID="", backfill returns ErrConflict immediately;
\*    when enabled=true, snap.modelID is non-empty and immutable across any
\*    concurrent hot-swap before SQL WriteTx executes.
\* ------------------------------------------------------------------
SvcBackfillSnapshot ==
    /\ svcPhase = "idle"
    /\ LET snapModel == IF monURL = svcCfg THEN monModel ELSE "none"
           snapEnabled == (monURL = svcCfg) /\ monOnline /\ (snapModel # "none")
       IN
        /\ snapEnabled
        /\ svcQueryModel' = snapModel
        /\ svcPhase' = "snapshotted"
    /\ UNCHANGED <<
        dbCfg, memCfg, putOwner, putPhase, putTarget, swapsDone,
        monGen, monURL, monOnline, monModel, probeActive, probeGen, probeTarget,
        workerCfg, cachedModel,
        jobPhase, jobRT, jobModelID,
        svcCfg
       >>

\* SQL WriteTx executes after voiceprintSnapshot() returns, possibly after a
\* concurrent hot-swap has reconfigured monitor/service/worker.
SvcBackfillRunSQL ==
    /\ svcPhase = "snapshotted"
    /\ svcPhase' = "query_ran"
    /\ UNCHANGED <<
        dbCfg, memCfg, putOwner, putPhase, putTarget, swapsDone,
        monGen, monURL, monOnline, monModel, probeActive, probeGen, probeTarget,
        workerCfg, cachedModel,
        jobPhase, jobRT, jobModelID,
        svcCfg, svcQueryModel
       >>

SvcBackfillReset ==
    /\ svcPhase = "query_ran"
    /\ svcPhase' = "idle"
    /\ svcQueryModel' = "none"
    /\ UNCHANGED <<
        dbCfg, memCfg, putOwner, putPhase, putTarget, swapsDone,
        monGen, monURL, monOnline, monModel, probeActive, probeGen, probeTarget,
        workerCfg, cachedModel,
        jobPhase, jobRT, jobModelID,
        svcCfg
       >>

Done ==
    /\ putPhase = "idle"
    /\ swapsDone = MaxSwaps
    /\ ~probeActive
    /\ jobPhase = "idle"
    /\ svcPhase = "idle"
    /\ UNCHANGED vars

Next ==
    \/ PutStart
    \/ PutBuildFail
    \/ PutBuildOK
    \/ PutPersistFail
    \/ PutPersistAndReconfigureMonitor
    \/ PutCommitService
    \/ PutCommitWorker
    \/ ProbeStart
    \/ ProbeComplete
    \/ WorkerClaimVoiceprintJob
    \/ WorkerResolveJobModel
    \/ WorkerExtractAndValidate
    \/ WorkerJobReset
    \/ SvcBackfillSnapshot
    \/ SvcBackfillRunSQL
    \/ SvcBackfillReset
    \/ Done

InvInFlightJobIsolation ==
    /\ jobPhase # "validation_mismatch"
    /\ (jobPhase \in {"model_resolved", "validated"} => jobModelID = ModelOf(jobRT))

InvStaleProbeSafety ==
    monOnline => (monModel = ModelOf(monURL))

InvTwoPhaseConsistency ==
    (putPhase \in {"idle", "building", "persisting"}) =>
        /\ dbCfg = memCfg
        /\ workerCfg = dbCfg
        /\ svcCfg = dbCfg
        /\ monURL = dbCfg

InvServiceBackfillSnapshot ==
    (svcPhase \in {"snapshotted", "query_ran"}) => (svcQueryModel # "none")

====
