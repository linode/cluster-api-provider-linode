----------------------------- MODULE Machine -----------------------------
VARIABLE s

\* Bootstrap and dependencies are available. Only the image lookup and the
\* required UpdateInstanceConfig are fallible here. Both use retryIfTransient.
Outcomes == {"ok", "retryable", "rejected"}
RetryResult(outcome) == [delay |-> outcome = "retryable", err |-> FALSE]
Advance(outcome) == LET r == RetryResult(outcome) IN ~r.delay /\ ~r.err
PreflightInit == s = [pc |-> "Metadata", metadata |-> FALSE, configured |-> FALSE,
                      created |-> FALSE, bootRequested |-> FALSE]
PreflightStep ==
    \/ /\ s.pc = "Metadata"
       /\ \E r \in Outcomes :
            s' = [s EXCEPT !.metadata = (r = "ok"), !.pc = IF Advance(r) THEN "Create" ELSE @]
    \/ /\ s.pc = "Create"
       /\ s' = [s EXCEPT !.created = TRUE, !.pc = "Configure"]
    \/ /\ s.pc = "Configure"
       /\ \E r \in Outcomes :
            s' = [s EXCEPT !.configured = (r = "ok"), !.pc = IF Advance(r) THEN "Boot" ELSE @]
    \/ /\ s.pc = "Boot"
       /\ s' = [s EXCEPT !.bootRequested = TRUE, !.pc = "Done"]
    \/ s.pc = "Done" /\ UNCHANGED s
Preflight == PreflightInit /\ [][PreflightStep]_s
MetadataBeforeCreate == s.pc = "Create" => s.metadata
ConfiguredBeforeBoot == s.bootRequested => s.configured
CreatedBeforeBoot == s.bootRequested => s.created

\* Each step persists a GetInstance response without unrelated update errors.
\* Incompatible denotes a response outside Running and requeueInstanceStatuses.
HealthInit == s = [observed |-> "initial", ready |-> FALSE, condition |-> "Unknown"]
Running == s' = [s EXCEPT !.observed = "running", !.ready = TRUE, !.condition = "True"]
Offline ==
    /\ s.observed \in {"running", "offline-recent"}
    /\ s' = [s EXCEPT !.observed = "offline-recent"]
Timeout ==
    /\ s.observed = "offline-recent"
    /\ s' = [s EXCEPT !.observed = "offline-stale", !.condition = "False"]
Incompatible ==
    /\ s.observed = "running"
    /\ s' = [s EXCEPT !.observed = "incompatible", !.condition = "False"]
HealthStep == Running \/ Offline \/ Timeout \/ Incompatible
Health == HealthInit /\ [][HealthStep]_s
ReadyImpliesRunning == s.ready => s.observed = "running"
ConditionImpliesRunning == s.condition = "True" => s.observed = "running"
ReadySignalsAgree == s.ready = (s.condition = "True")
TimeoutClearsReady == s.observed = "offline-stale" => ~s.ready

\* linodemachinetemplate_controller.go:78-172. The list uses a scoped
\* outErr. The unnamed return is evaluated before the deferred Close.
TemplateInit == s = [pc |-> "List", listed |-> FALSE, localErr |-> FALSE,
                     returnedErr |-> FALSE, ready |-> FALSE, patchFailed |-> FALSE]
TemplateStep ==
    \/ /\ s.pc = "List"
       /\ \E ok \in BOOLEAN :
            s' = [s EXCEPT !.listed = ok, !.returnedErr = ~ok,
                           !.pc = IF ok THEN "Propagate" ELSE "Defer"]
    \/ /\ s.pc = "Propagate"
       /\ \E failed \in BOOLEAN :
            s' = [s EXCEPT !.localErr = failed, !.returnedErr = failed, !.pc = "Defer"]
    \/ /\ s.pc = "Defer"
       /\ \E failed \in BOOLEAN :
            s' = [s EXCEPT !.ready = ~s.localErr /\ ~failed, !.patchFailed = failed,
                           !.localErr = @ \/ failed, !.pc = "Done"]
    \/ s.pc = "Done" /\ UNCHANGED s
Template == TemplateInit /\ [][TemplateStep]_s
ReadyAfterList == s.ready => s.listed
PatchErrorReturned == s.patchFailed => s.returnedErr
ListErrorReturned == s.pc = "Done" /\ ~s.listed => s.returnedErr
=============================================================================
