---- MODULE SeedASRIdempotency ----
EXTENDS Naturals

\* Faithful TLA+ model of apps/server/internal/provider/seed_asr.go @ 119dc515be6dbe9bb5cbf81e10aa7517ba0c9533 (post-PR #100)
\* Covered functions:
\*   - SeedASR.Transcribe (line 230)
\*   - SeedASR.seedStatusToAPIError (line 604)
\*   - isRetryableSeedErr (line 655)
\*   - isAmbiguousSubmitFailure (line 689 — default-safe: only 429 / 55000031 are non-ambiguous)
\*   - isSeedTaskNotFound (line 700)
\*   - SeedASR.probeSubmittedTask (line 716)
\*   - SeedASR.submitWithRetry (line 742 — HTTP 2xx 20000000/20000001/20000002 accepted)
\*   - SeedASR.pollResult (line 824)

CONSTANTS
    MaxRetries,             \* defaultSeedMaxRetries (modeled as 1)
    MaxTicks                \* Finite ctx deadline bound (modeled as 3)

VARIABLES
    phase,                  \* "submitting" | "probing" | "polling" | "done_ok" | "done_err"
    attempt,                \* 0..MaxRetries
    serverAccepted,         \* BOOLEAN: server accepted and billed a job
    submitsAfterAccept,     \* Count of /submit calls issued AFTER serverAccepted became TRUE
    ticks                   \* Elapsed wait ticks bounded by MaxTicks (ctx deadline)

vars == <<phase, attempt, serverAccepted, submitsAfterAccept, ticks>>

Init ==
    /\ phase = "submitting"
    /\ attempt = 0
    /\ serverAccepted = FALSE
    /\ submitsAfterAccept = 0
    /\ ticks = 0

\* Helper: issuing a /submit increments submitsAfterAccept if server ALREADY accepted earlier
IssueSubmit(nowAccepted) ==
    /\ submitsAfterAccept' = IF serverAccepted THEN submitsAfterAccept + 1 ELSE submitsAfterAccept
    /\ serverAccepted' = (serverAccepted \/ nowAccepted)

\* ------------------------------------------------------------------
\* /submit responses (submitWithRetry lines 749-821)
\* ------------------------------------------------------------------

\* HTTP 2xx + X-Api-Status-Code in {"20000000", "20000001", "20000002"} (PR #100)
\* -> accepted immediately, enter pollResult on the SAME reqID
SubmitAccepted2000000x ==
    /\ phase = "submitting"
    /\ ticks < MaxTicks
    /\ IssueSubmit(TRUE)
    /\ phase' = "polling"
    /\ UNCHANGED <<attempt, ticks>>

\* HTTP 2xx + X-Api-Status-Code: 20000003 (silence) -> done_ok immediately
SubmitSilence20000003 ==
    /\ phase = "submitting"
    /\ ticks < MaxTicks
    /\ IssueSubmit(TRUE)
    /\ phase' = "done_ok"
    /\ UNCHANGED <<attempt, ticks>>

\* Explicit non-accepting rejection: HTTP 429 or apiCode 55000031 (server busy)
\* isAmbiguousSubmitFailure == FALSE -> retry with new reqID if attempt < MaxRetries
SubmitExplicitBusy ==
    /\ phase = "submitting"
    /\ ticks < MaxTicks
    /\ IssueSubmit(FALSE)
    /\ IF attempt < MaxRetries THEN
           /\ attempt' = attempt + 1
           /\ ticks' = ticks + 1
           /\ phase' = "submitting"
       ELSE
           /\ phase' = "done_err"
           /\ UNCHANGED <<attempt, ticks>>

\* Permanent 4xx / 45xxxx error -> isRetryableSeedErr == FALSE -> fail immediately
SubmitPermanentErr ==
    /\ phase = "submitting"
    /\ ticks < MaxTicks
    /\ IssueSubmit(FALSE)
    /\ phase' = "done_err"
    /\ UNCHANGED <<attempt, ticks>>

\* Ambiguous failure: EOF/network err, HTTP 408, HTTP >= 500, or apiCode 55xxxx (!= 55000031)
\* Server MAY or MAY NOT have accepted the job.
\* isAmbiguousSubmitFailure == TRUE -> enter /query probe loop with SAME reqID
SubmitAmbiguous ==
    /\ phase = "submitting"
    /\ ticks < MaxTicks
    /\ \E accepted \in {TRUE, FALSE} :
        /\ IssueSubmit(accepted)
        /\ phase' = "probing"
        /\ UNCHANGED <<attempt, ticks>>

\* PR #100 default-safe path (seed_asr.go:689-698):
\* HTTP 200 with unexpected / 50xxxx / stripped "" X-Api-Status-Code maps to retryable 502,
\* AND isAmbiguousSubmitFailure(nil, 200, code) returns TRUE (only 429 / 55000031 return FALSE).
\* Result: client probes /query with the SAME reqID instead of allocating a new reqID.
SubmitHTTP200UnexpectedOr50xxxx ==
    /\ phase = "submitting"
    /\ ticks < MaxTicks
    /\ \E accepted \in {TRUE, FALSE} :
        /\ IssueSubmit(accepted)
        /\ phase' = "probing"
        /\ UNCHANGED <<attempt, ticks>>

\* ------------------------------------------------------------------
\* /query probe loop after ambiguous /submit (submitWithRetry lines 777-810)
\* ------------------------------------------------------------------
ProbeQueryDone ==
    /\ phase = "probing"
    /\ ticks < MaxTicks
    /\ serverAccepted
    /\ ticks' = ticks + 1
    /\ phase' = "done_ok"
    /\ UNCHANGED <<attempt, serverAccepted, submitsAfterAccept>>

ProbeQueryAccepted ==
    /\ phase = "probing"
    /\ ticks < MaxTicks
    /\ serverAccepted
    /\ ticks' = ticks + 1
    /\ phase' = "polling"
    /\ UNCHANGED <<attempt, serverAccepted, submitsAfterAccept>>

\* Server confirms 404 / 45000001 "task not found" (only possible when ~serverAccepted)
ProbeQueryNotFound ==
    /\ phase = "probing"
    /\ ticks < MaxTicks
    /\ ~serverAccepted
    /\ ticks' = ticks + 1
    /\ IF attempt < MaxRetries THEN
           /\ attempt' = attempt + 1
           /\ phase' = "submitting"
       ELSE
           /\ phase' = "done_err"
           /\ UNCHANGED attempt
    /\ UNCHANGED <<serverAccepted, submitsAfterAccept>>

\* Transient 503 / 55xxxx / EOF on /query -> seedProbeUnknown -> stay in probing
ProbeQueryTransient503 ==
    /\ phase = "probing"
    /\ ticks < MaxTicks
    /\ ticks' = ticks + 1
    /\ UNCHANGED <<phase, attempt, serverAccepted, submitsAfterAccept>>

\* Permanent 45xxxx (non-not-found, e.g., 45000010 unauthorized) -> seedProbePermanentErr
ProbeQueryPermanent45xxxx ==
    /\ phase = "probing"
    /\ ticks < MaxTicks
    /\ ticks' = ticks + 1
    /\ phase' = "done_err"
    /\ UNCHANGED <<attempt, serverAccepted, submitsAfterAccept>>

\* ------------------------------------------------------------------
\* pollResult loop (seed_asr.go:824-862)
\* ------------------------------------------------------------------
PollDone ==
    /\ phase = "polling"
    /\ ticks < MaxTicks
    /\ ticks' = ticks + 1
    /\ phase' = "done_ok"
    /\ UNCHANGED <<attempt, serverAccepted, submitsAfterAccept>>

PollStillProcessingOr503 ==
    /\ phase = "polling"
    /\ ticks < MaxTicks
    /\ ticks' = ticks + 1
    /\ UNCHANGED <<phase, attempt, serverAccepted, submitsAfterAccept>>

PollPermanent45xxxx ==
    /\ phase = "polling"
    /\ ticks < MaxTicks
    /\ ticks' = ticks + 1
    /\ phase' = "done_err"
    /\ UNCHANGED <<attempt, serverAccepted, submitsAfterAccept>>

\* Context deadline / seed_timeout expiration in any active phase
CtxTimeout ==
    /\ phase \in {"submitting", "probing", "polling"}
    /\ ticks = MaxTicks
    /\ phase' = "done_err"
    /\ UNCHANGED <<attempt, serverAccepted, submitsAfterAccept, ticks>>

Done ==
    /\ phase \in {"done_ok", "done_err"}
    /\ UNCHANGED vars

Next ==
    \/ SubmitAccepted2000000x
    \/ SubmitSilence20000003
    \/ SubmitExplicitBusy
    \/ SubmitPermanentErr
    \/ SubmitAmbiguous
    \/ SubmitHTTP200UnexpectedOr50xxxx
    \/ ProbeQueryDone
    \/ ProbeQueryAccepted
    \/ ProbeQueryNotFound
    \/ ProbeQueryTransient503
    \/ ProbeQueryPermanent45xxxx
    \/ PollDone
    \/ PollStillProcessingOr503
    \/ PollPermanent45xxxx
    \/ CtxTimeout
    \/ Done

\* Invariant 1: Never issue a second /submit after server accepted a job (no duplicate billing)
InvNoDuplicateBilling ==
    submitsAfterAccept = 0

\* Invariant 2: Once accepted, client must never re-enter "submitting" with a fresh reqID
InvNoResubmitAfterAccept ==
    serverAccepted => (phase # "submitting")

\* Invariant 3: Bounded execution respecting ctx deadline
InvBoundedByCtx ==
    ticks <= MaxTicks

====
