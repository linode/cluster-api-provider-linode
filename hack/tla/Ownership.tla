---------------------------- MODULE Ownership ----------------------------
VARIABLE s

\* A finalizer was installed before bootstrap. There is at most one exact
\* label match; the controller sees its ID but not the owner in this model.
InstanceInit ==
    \E existing \in {"none", "other"} :
        s = [pc |-> "Bootstrap", owner |-> existing, providerID |-> FALSE, removed |-> FALSE]
InstanceStep ==
    \/ /\ s.pc = "Bootstrap" /\ s.owner = "none"
       /\ s' = [s EXCEPT !.owner = "self", !.pc = "Created"]
    \/ /\ s.pc = "Created"
       /\ \E persisted \in BOOLEAN : s' = [s EXCEPT !.providerID = persisted, !.pc = "Idle"]
    \/ /\ s.pc \in {"Bootstrap", "Idle"}
       /\ s' = [s EXCEPT !.pc = IF s.providerID THEN "DeleteByID" ELSE "LookupByLabel"]
    \/ /\ s.pc = "LookupByLabel"
       /\ s' = [s EXCEPT !.pc = IF s.owner = "none" THEN "Done" ELSE "DeleteByID"]
    \/ /\ s.pc = "DeleteByID"
       /\ s' = [s EXCEPT !.removed = TRUE, !.pc = "Done"]
    \/ s.pc = "Done" /\ UNCHANGED s
Instance == InstanceInit /\ [][InstanceStep]_s
OnlyOwnedInstance == s.removed => s.owner = "self"
RecoverLostInstance == s.pc = "Done" /\ s.owner = "self" => s.removed

\* One A record at this FQDN. getDNSEntriesToEnsure always appends a TXT
\* option, even without a machine IP. The address is processed before TXT.
DNSInit ==
    \E provider \in {"Linode", "Akamai"}, txt \in {"absent", "other", "self"},
       wanted \in BOOLEAN :
        s = [pc |-> "Prune", provider |-> provider, txt |-> txt,
             targets |-> {"ip"}, desired |-> IF wanted THEN {"ip"} ELSE {}]
Prune ==
    /\ s.pc = "Prune"
    /\ IF s.provider = "Linode"
       THEN s' = [s EXCEPT !.targets = {ip \in @ : ip \in s.desired}, !.pc = "Delete"]
       ELSE s' = [s EXCEPT !.targets = @ \cap s.desired, !.pc = "Delete"]
DeleteAddress ==
    /\ s.pc = "Delete"
    /\ s' = [s EXCEPT !.targets = IF s.txt # "absent" THEN @ \ s.desired ELSE @, !.pc = "Done"]
DNSStep == Prune \/ DeleteAddress \/ (s.pc = "Done" /\ UNCHANGED s)
DNS == DNSInit /\ [][DNSStep]_s
PruneOwned(p) == s.provider = p /\ s.pc = "Delete" /\ s.txt # "self" => s.targets # {}
DeleteOwned(p) == s.provider = p /\ s.desired # {} /\ s.txt # "self" => s.targets # {}
LinodePrune == PruneOwned("Linode")
AkamaiPrune == PruneOwned("Akamai")
LinodeTXT == DeleteOwned("Linode")
AkamaiTXT == DeleteOwned("Akamai")
MissingTXTBlocksExplicitDelete == s.desired # {} /\ s.txt = "absent" => s.targets # {}

\* Scope action is decided from the durable ID, not from changes to the
\* credential reference. Both Secrets authenticate to the same account.
CredentialInit == s = [pc |-> "Apply", ref |-> "A", held |-> {}, id |-> FALSE]
CredentialStep ==
    \/ /\ s.pc = "Apply"
       /\ s' = [s EXCEPT !.held = IF s.id THEN @ ELSE @ \cup {s.ref},
                         !.id = TRUE, !.pc = "Synced"]
    \/ /\ s.pc = "Synced" /\ s.ref = "A"
       /\ s' = [s EXCEPT !.ref = "B", !.pc = "Apply"]
    \/ /\ s.pc = "Synced"
       /\ s' = [s EXCEPT !.held = @ \ {s.ref}, !.pc = "Gone"]
    \/ s.pc = "Gone" /\ UNCHANGED s
Credentials == CredentialInit /\ [][CredentialStep]_s
CurrentProtected == s.pc = "Synced" => s.ref \in s.held
AllReleased == s.pc = "Gone" => s.held = {}

\* Group.Apply creates/discovers only if pgID is absent. Check readiness
\* after another apply, not in the gap between external deletion and a read.
GroupInit == s = [pc |-> "Apply", id |-> FALSE, exists |-> FALSE, ready |-> FALSE]
GroupStep ==
    \/ /\ s.pc = "Apply"
       /\ s' = [s EXCEPT !.exists = IF s.id THEN @ ELSE TRUE,
                         !.id = TRUE, !.ready = TRUE, !.pc = "Synced"]
    \/ /\ s.pc = "Synced"
       /\ \E removed \in BOOLEAN : s' = [s EXCEPT !.exists = @ /\ ~removed, !.pc = "Apply"]
Group == GroupInit /\ [][GroupStep]_s
GroupReadyExists == s.pc = "Synced" /\ s.ready => s.exists
=============================================================================
