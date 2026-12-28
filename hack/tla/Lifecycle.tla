---------------------------- MODULE Lifecycle ----------------------------
EXTENDS Naturals
VARIABLE s

\* One create followed by deletion, without an intervening recovery apply.
\* id is the durable ID available at delete entry, not the local API reply.
Shared == {"VPC", "Firewall", "Group"}
Managed == Shared \cup {"NodeBalancer"}
Kinds == Managed \cup {"external", "dns"}

Init ==
    \E k \in Kinds : \E host \in (IF k = "external" THEN BOOLEAN ELSE {FALSE}) :
        s = [kind |-> k, host |-> host, pc |-> "Start", finalizer |-> FALSE,
             cloud |-> FALSE, id |-> FALSE, deleting |-> FALSE, members |-> {},
             issued |-> FALSE, result |-> "none", released |-> FALSE]

Protect ==
    /\ s.pc = "Start"
    /\ \E ok \in BOOLEAN :
        s' = [s EXCEPT !.finalizer = ok, !.pc = IF ok THEN "Apply" ELSE "Start"]

\* linodecluster_controller.go:191,453: only DNS selects a different creator.
Apply ==
    /\ s.pc = "Apply"
    /\ IF s.kind \in Shared \/ (~s.host /\ s.kind # "dns")
       THEN s' = [s EXCEPT !.cloud = TRUE, !.pc = "Patch"]
       ELSE s' = [s EXCEPT !.pc = "Idle"]

Persist == s.pc = "Patch" /\ s' = [s EXCEPT !.id = TRUE, !.pc = "Idle"]
Crash   == s.pc = "Patch" /\ s' = [s EXCEPT !.pc = "Idle"]

\* Two subnet/member slots distinguish an empty first subnet from an empty VPC.
RequestDeletion ==
    /\ s.pc = "Idle"
    /\ \E m \in (IF s.id /\ s.kind \in {"VPC", "Group"} THEN SUBSET {1, 2} ELSE {{}}) :
        s' = [s EXCEPT !.deleting = TRUE, !.members = m, !.pc = "Delete"]

Delete ==
    /\ s.pc = "Delete"
    /\ IF ~s.id \/ s.kind \notin Managed
       THEN s' = [s EXCEPT !.result = "success", !.pc = "Return"]
       ELSE IF (s.kind = "VPC" /\ (\E i \in {1, 2} : i \in s.members)) \/
               (s.kind = "Group" /\ s.members # {})
            THEN \E r \in {"retry", "error"} :
                s' = [s EXCEPT !.result = r, !.pc = "Return"]
            ELSE \E r \in {"success", "retry", "error"} :
                s' = [s EXCEPT !.issued = TRUE, !.result = r,
                         !.cloud = @ /\ r # "success", !.pc = "Return"]

\* common/controller.go:332-355. Credential failure can also be retried
\* after the provider has already deleted the resource (404 is success).
HandleResult ==
    /\ s.pc = "Return"
    /\ s' = [s EXCEPT !.pc = IF s.result = "success" THEN "Credentials" ELSE "Delete"]

ReleaseCredentials ==
    /\ s.pc = "Credentials"
    /\ \E ok \in BOOLEAN :
        s' = [s EXCEPT !.released = ok, !.pc = IF ok THEN "Remove" ELSE "Delete"]

Remove == s.pc = "Remove" /\ s' = [s EXCEPT !.finalizer = FALSE, !.pc = "Gone"]
Next == Protect \/ Apply \/ Persist \/ Crash \/ RequestDeletion \/ Delete \/ HandleResult
        \/ ReleaseCredentials \/ Remove \/ (s.pc = "Gone" /\ UNCHANGED s)
Lifecycle == Init /\ [][Next]_s

ProtectedApply == s.pc \in {"Apply", "Patch"} => s.finalizer
OrderedRelease == s.pc # "Start" /\ ~s.finalizer => s.deleting /\ s.result = "success" /\ s.released
SafeMembership == s.issued => s.members = {}
DurableCleanup == s.kind \in Managed /\ s.id /\ s.pc = "Gone" => ~s.cloud
NoOrphan(k) == s.kind = k /\ s.pc = "Gone" => ~s.cloud
VPCCleanup == NoOrphan("VPC")
FirewallCleanup == NoOrphan("Firewall")
GroupCleanup == NoOrphan("Group")
NodeBalancerCleanup == NoOrphan("NodeBalancer")
ExternalNoCreate == s.kind = "external" => ~s.cloud
ExternalCleanup == s.kind = "external" /\ s.id /\ s.pc = "Gone" => ~s.cloud

\* common/controller.go:216-236. One pass with an existing nonzero timestamp.
Statuses == {"True", "False", "Unknown"}
ConditionInit ==
    \E old \in Statuses : s = [pc |-> "Begin", previous |-> old, status |-> old, stamp |-> "old"]
WriteCondition(status, pc) ==
    s' = [s EXCEPT !.pc = pc, !.status = status, !.stamp = IF status = s.status THEN @ ELSE "now"]
ConditionStep ==
    \/ /\ s.pc = "Begin"
       /\ \E mid \in {"Unknown", "False"} : WriteCondition(mid, "Handler")
    \/ /\ s.pc = "Handler"
       /\ \E final \in Statuses : WriteCondition(final, "Defer")
    \/ /\ s.pc = "Defer"
       /\ s' = [s EXCEPT !.pc = "Patched", !.stamp = IF s.previous = s.status THEN "old" ELSE @]
    \/ s.pc = "Patched" /\ UNCHANGED s
Conditions == ConditionInit /\ [][ConditionStep]_s
TransitionTime == s.pc = "Patched" => ((s.previous = s.status) <=> (s.stamp = "old"))
=============================================================================
