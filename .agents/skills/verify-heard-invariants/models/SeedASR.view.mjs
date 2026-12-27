export const title = "Seed-ASR /submit + /query Idempotency State Machine";

export const state = (v) => {
  if (v.submitsAfterAccept > 0) return "DUPLICATE /submit (double-billed)";
  if (v.phase === "submitting" && v.serverAccepted) return "About to re-submit accepted job";
  if (v.phase === "submitting") return v.attempt === 0 ? "Initial /submit" : "Retry /submit (new reqID)";
  if (v.phase === "probing") return v.serverAccepted ? "Probing /query (job accepted)" : "Probing /query (not accepted)";
  if (v.phase === "polling") return "Polling /query (accepted)";
  if (v.phase === "done_ok") return "Completed (transcript / silence)";
  return "Failed cleanly (error / timeout)";
};

export const group = (v) => {
  if (v.submitsAfterAccept > 0 || (v.phase === "submitting" && v.serverAccepted)) return "broken";
  if (v.phase === "done_ok") return "ok";
  if (v.phase === "done_err") return "err";
  if (v.phase === "probing") return "probe";
  return "active";
};

export const colors = {
  active: "blue",
  probe: "yellow",
  ok: "teal",
  err: "tan",
  broken: "pink",
};

export const step = (action) => {
  switch (action) {
    case "SubmitAccepted2000000x": return "submit returns 20000000 / 20000001 / 20000002";
    case "SubmitSilence20000003": return "submit returns 20000003 (silence)";
    case "SubmitExplicitBusy": return "submit returns 429 / 55000031";
    case "SubmitPermanentErr": return "submit returns 45xxxx error";
    case "SubmitAmbiguous": return "submit fails ambiguously (EOF / 5xx / 408 / 50xxxx / empty)";
    case "SubmitHTTP200UnexpectedOr50xxxx": return "submit fails ambiguously (EOF / 5xx / 408 / 50xxxx / empty)";
    case "ProbeQueryDone": return "probe query returns 20000000 / 20000003";
    case "ProbeQueryAccepted": return "probe query returns 20000001 / 20000002";
    case "ProbeQueryNotFound": return "probe query confirms 404 / not found";
    case "ProbeQueryTransient503": return "probe query gets 503 (keep probing)";
    case "ProbeQueryPermanent45xxxx": return "probe query gets permanent 45xxxx";
    case "PollDone": return "poll query returns 20000000 / 20000003";
    case "PollStillProcessingOr503": return "poll query processing / 503";
    case "PollPermanent45xxxx": return "poll query gets permanent 45xxxx";
    case "CtxTimeout": return "ctx deadline expires";
    case "Done": return null;
    default: return action;
  }
};
