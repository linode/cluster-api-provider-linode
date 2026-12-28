----------------------------- MODULE Storage -----------------------------
EXTENDS Naturals
VARIABLE s

\* 0 denotes nil. One initial generation and one rotation; successful creates
\* yield distinct IDs. A failed create leaves no ID for deletion to revoke.
KeyInit == s = [pc |-> "AddFinalizer", finalizer |-> FALSE, want |-> 1, last |-> 0,
                id |-> 0, active |-> {}, secret |-> 0]
AddFinalizer ==
    /\ s.pc = "AddFinalizer"
    /\ s' = [s EXCEPT !.finalizer = TRUE, !.pc = "Apply"]
Apply ==
    /\ s.pc = "Apply"
    /\ s' = [s EXCEPT !.pc = IF s.last # s.want THEN "Create" ELSE "Synced"]
Create ==
    /\ s.pc = "Create"
    /\ \/ s' = [s EXCEPT !.active = @ \cup {s.want},
                         !.pc = IF s.last = 0 THEN "WriteSecret" ELSE "RevokeOld"]
       \/ s' = [s EXCEPT !.pc = "Failed"]
RevokeOld ==
    /\ s.pc = "RevokeOld"
    /\ \E ok \in BOOLEAN :
        s' = [s EXCEPT !.active = IF ok THEN @ \ {s.id} ELSE @, !.pc = "WriteSecret"]
WriteSecret == s.pc = "WriteSecret" /\ s' = [s EXCEPT !.secret = s.want, !.pc = "Patch"]
Patch == s.pc = "Patch" /\ s' = [s EXCEPT !.id = s.want, !.last = s.want, !.pc = "Synced"]
Rotate == s.pc = "Synced" /\ s.want = 1 /\ s' = [s EXCEPT !.want = 2, !.pc = "Apply"]
DeleteKey ==
    /\ s.pc \in {"Failed", "Synced"} /\ s.finalizer
    /\ s' = [s EXCEPT !.pc = "RevokeCurrent"]
RevokeCurrent ==
    /\ s.pc = "RevokeCurrent"
    /\ IF s.id = 0 THEN s' = [s EXCEPT !.pc = "Panic"]
       ELSE s' = [s EXCEPT !.active = @ \ {s.id}, !.finalizer = FALSE, !.pc = "Gone"]
KeyStep == AddFinalizer \/ Apply \/ Create \/ RevokeOld \/ WriteSecret \/ Patch \/ Rotate
           \/ DeleteKey \/ RevokeCurrent
           \/ (s.pc \in {"Failed", "Synced"} /\ s' = [s EXCEPT !.pc = "Apply"])
           \/ (s.pc \in {"Panic", "Gone"} /\ UNCHANGED s)
Key == KeyInit /\ [][KeyStep]_s
RevokeHasID == s.pc = "RevokeCurrent" => s.id # 0
OldKeyRetired == s.last = 2 => 1 \notin s.active
SyncedKeyUsable == s.pc = "Synced" => s.id = s.secret /\ s.id \in s.active

\* Begin with a live bucket and its only usable key, both protected. The
\* key object's own finalizer and the hold added by the bucket are distinct.
\* Both deletion requests are pending before either controller runs.
PairInit ==
    \E force \in BOOLEAN :
        s = [phase |-> "Live", force |-> force, ref |-> TRUE, hold |-> TRUE,
             keyFinalizer |-> TRUE, bucketFinalizer |-> TRUE, active |-> TRUE,
             purged |-> FALSE, attempt |-> FALSE]
Request ==
    /\ s.phase = "Live"
    /\ \/ ~s.force /\ s.ref /\ s' = [s EXCEPT !.ref = FALSE]
       \/ s' = [s EXCEPT !.phase = "Deleting"]
KeyController ==
    /\ s.phase = "Deleting" /\ s.keyFinalizer
    /\ IF s.active THEN s' = [s EXCEPT !.active = FALSE]
       ELSE s' = [s EXCEPT !.keyFinalizer = FALSE]
BucketController ==
    /\ s.phase = "Deleting" /\ s.bucketFinalizer
    /\ IF s.force /\ ~s.purged
       THEN IF s.active /\ s.ref THEN s' = [s EXCEPT !.purged = TRUE]
            ELSE s' = [s EXCEPT !.attempt = ~@]
       ELSE IF ~s.ref THEN s' = [s EXCEPT !.attempt = ~@]
            ELSE IF s.hold THEN s' = [s EXCEPT !.hold = FALSE]
                 ELSE s' = [s EXCEPT !.bucketFinalizer = FALSE]
Released == ~s.bucketFinalizer /\ ~s.hold /\ ~s.keyFinalizer
PairStep == Request \/ BucketController \/ KeyController \/ (Released /\ UNCHANGED s)
Pair == PairInit /\ [][PairStep]_s /\ WF_s(Request) /\ WF_s(KeyController) /\ WF_s(BucketController)
ProtectedUntilPurge == s.force /\ s.hold /\ ~s.purged => s.active
ForcedDeletionFinishes == (s.phase = "Deleting" /\ s.force) ~> Released
ClearedRefFinishes == (~s.ref) ~> Released
RetainedDeletionFinishes == (s.phase = "Deleting" /\ ~s.force /\ s.ref) ~> Released
PurgedDeletionFinishes == s.purged ~> Released
=============================================================================
