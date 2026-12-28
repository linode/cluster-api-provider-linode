--------------------------- MODULE Convergence ---------------------------
EXTENDS Naturals, FiniteSets
VARIABLE s

\* One firewall ID, two eligible Linode Interfaces, at most one attachment
\* failure. Each attached interface contributes one copy of that ID to the
\* flattened list. List and Compare remain distinct even on a no-op retry.
Interfaces == {1, 2}
FirewallInit ==
    \E fault \in BOOLEAN :
        s = [pc |-> "List", want |-> TRUE, attached |-> {}, pending |-> {}, canFail |-> fault]
List ==
    /\ s.pc = "List"
    /\ s' = [s EXCEPT !.pending = Interfaces \ s.attached, !.pc = "Compare"]
Compare ==
    /\ s.pc = "Compare"
    /\ LET same == Cardinality(s.attached) = (IF s.want THEN 1 ELSE 0)
       IN s' = [s EXCEPT !.pc = IF ~same /\ s.want /\ s.pending # {} THEN "Attach" ELSE "List"]
Attach ==
    /\ s.pc = "Attach"
    /\ \E i \in s.pending :
        \/ s' = [s EXCEPT !.attached = @ \cup {i}, !.pending = @ \ {i},
                          !.pc = IF s.pending = {i} THEN "List" ELSE "Attach"]
        \/ s.canFail /\ s' = [s EXCEPT !.canFail = FALSE, !.pc = "List"]
Clear ==
    /\ s.pc = "List" /\ s.want /\ s.attached = Interfaces
    /\ s' = [s EXCEPT !.want = FALSE]
FirewallStep == List \/ Compare \/ Attach \/ Clear
Firewall == FirewallInit /\ [][FirewallStep]_s /\ WF_s(FirewallStep)
AllAttached == s.want ~> (s.attached = Interfaces)
AllDetached == (~s.want) ~> (s.attached = {})
CleanAttach == (s.want /\ s.canFail = FALSE /\ s.attached = {}) ~> (s.attached = Interfaces)

\* getTags updates in-memory ownership before UpdateInstance. The deferred
\* scope patch runs on both success and error. Only one write may fail.
Desired == {}
TagInit == s = [pc |-> "Read", managed |-> {"x"}, cloud |-> {"x", "external"},
                plan |-> {}, fault |-> "none"]
ReadTags ==
    /\ s.pc = "Read"
    /\ LET tags == (s.cloud \cup Desired) \ (s.managed \ Desired)
       IN s' = [s EXCEPT !.plan = tags, !.pc = IF tags = s.cloud THEN "Patch" ELSE "Update"]
UpdateTags ==
    /\ s.pc = "Update"
    /\ \/ s' = [s EXCEPT !.cloud = s.plan, !.pc = "Patch"]
       \/ s.fault = "none" /\ s' = [s EXCEPT !.fault = "cloud", !.pc = "Patch"]
PatchTags ==
    /\ s.pc = "Patch"
    /\ \/ s' = [s EXCEPT !.managed = Desired, !.pc = "Read"]
       \/ s.fault = "none" /\ s' = [s EXCEPT !.fault = "patch", !.pc = "Read"]
TagStep == ReadTags \/ UpdateTags \/ PatchTags
Tags == TagInit /\ [][TagStep]_s /\ WF_s(TagStep)
RemovedTagGone == <>[]("x" \notin s.cloud)
ExternalTagPreserved == "external" \in s.cloud

\* Accurate observations, fixed desired group. Each cloud mutation is a
\* step. Stuttering includes unsuccessful attempts; weak fairness requires
\* a continuously enabled successful mutation eventually to happen.
GroupInit == s \in [actual : 0..2, desired : 0..2]
Mutate ==
    /\ s.actual # s.desired
    /\ s' = [s EXCEPT !.actual = IF @ # 0 THEN 0 ELSE s.desired]
GroupStep == Mutate \/ (s.actual = s.desired /\ UNCHANGED s)
Placement == GroupInit /\ [][GroupStep]_s /\ WF_s(Mutate)
Rank(x) == IF x.actual = x.desired THEN 0 ELSE IF x.actual = 0 \/ x.desired = 0 THEN 1 ELSE 2
RankDecreases == [][Rank(s') < Rank(s)]_s
PlacementConverges == <>[](s.actual = s.desired)
=============================================================================
