export const title = "Runtime Hot-Swap and Voiceprint Consistency";

const expectedModel = (node) => (node === "A" ? "mA" : node === "B" ? "mB" : "none");

const isStaleProbeBroken = (v) => v.monOnline && v.monModel !== expectedModel(v.monURL);

export const state = (v) => {
  if (isStaleProbeBroken(v)) {
    return `Stale probe overwrote ${v.monURL} with ${v.monModel}`;
  }
  if ((v.svcPhase === "snapshotted" || v.svcPhase === "query_ran") && v.svcQueryModel === "none") {
    return "Backfill ran with empty model_id";
  }
  if (v.jobPhase === "validation_mismatch") {
    return "In-flight job model mismatch";
  }
  if (v.putPhase === "building") return `PUT ${v.putTarget}: building providers`;
  if (v.putPhase === "persisting") return `PUT ${v.putTarget}: writing SQLite`;
  if (v.putPhase === "committing_svc" || v.putPhase === "committing_worker") {
    return `PUT ${v.putTarget}: committing swap`;
  }
  if (v.svcPhase === "snapshotted") {
    return `Active ${v.dbCfg} (backfill snapshotted ${v.svcQueryModel})`;
  }
  if (v.jobPhase !== "idle") {
    return `Active ${v.dbCfg} (voiceprint job in flight on ${v.jobRT})`;
  }
  return v.monOnline ? `Active ${v.dbCfg} (monitor online)` : `Active ${v.dbCfg} (monitor probing)`;
};

export const group = (v) => {
  if (
    isStaleProbeBroken(v) ||
    ((v.svcPhase === "snapshotted" || v.svcPhase === "query_ran") && v.svcQueryModel === "none") ||
    v.jobPhase === "validation_mismatch"
  ) {
    return "broken";
  }
  if (v.putPhase !== "idle") return "swap";
  if (v.monOnline) return "online";
  return "probing";
};

export const colors = {
  online: "teal",
  probing: "yellow",
  swap: "blue",
  broken: "pink",
};

export const step = (action, from, to) => {
  switch (action) {
    case "PutStart": return `admin submits PUT -> ${to.putTarget}`;
    case "PutBuildFail": return "provider build fails (rolled back)";
    case "PutBuildOK": return "provider build succeeds";
    case "PutPersistFail": return "SQLite write fails (rolled back)";
    case "PutPersistAndReconfigureMonitor": return "SQLite saved and monitor reconfigured";
    case "PutCommitService": return "service voiceprint updated";
    case "PutCommitWorker": return "worker runtime swapped";
    case "ProbeStart": return `monitor starts healthz probe (${to.probeTarget})`;
    case "ProbeComplete":
      if (isStaleProbeBroken(to)) return `stale probe overwrites ${to.monURL} with ${to.monModel}`;
      return from.monOnline === to.monOnline ? "healthz probe completes" : "healthz probe brings node online";
    case "WorkerClaimVoiceprintJob": return "worker claims voiceprint job";
    case "WorkerResolveJobModel": return `worker resolves job model (${to.jobModelID})`;
    case "WorkerExtractAndValidate":
      return to.jobPhase === "validation_mismatch"
        ? "extractor response mismatches resolved model"
        : "extractor response matches resolved model";
    case "WorkerJobReset": return "voiceprint job finishes";
    case "SvcBackfillSnapshot": return "backfill captures atomic voiceprint snapshot";
    case "SvcBackfillRunSQL":
      return to.svcQueryModel === "none"
        ? "backfill queries with empty model_id"
        : "backfill executes SQL with snapshotted model_id";
    case "SvcBackfillReset": return null;
    case "Done": return null;
    default: return action;
  }
};
