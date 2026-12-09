# Architecture — Cluster Backup and Restore Operator

The **Cluster Backup and Restore Operator** runs on an ACM hub cluster and automates the backup and restore of hub resources using [Velero](https://velero.io/) (installed via the [OADP Operator](https://github.com/openshift/oadp-operator)).

---

## CRDs

### `Backup` (`cluster.open-cluster-management.io/v1beta1`)

Short name: `cbkp`

| Field | Purpose |
|---|---|
| `spec.veleroConfigBackupProxy.metadata` | Namespace where OADP/Velero is installed |
| `spec.interval` | Minutes to wait after backup completion before starting the next |
| `spec.maxBackups` | Maximum number of Velero Backup CRs to retain (oldest deleted first, errors first) |

Status tracks `phase`, `currentBackup`, `lastBackup`, `completionTimestamp`, `backupDuration`, and the full `veleroBackup` object.

### `Restore` (`cluster.open-cluster-management.io/v1beta1`)

Short name: `crst`

| Field | Purpose |
|---|---|
| `spec.backupName` | Name of the `velero.io/Backup` to restore |
| `spec.veleroConfigRestoreProxy.metadata` | Namespace where OADP/Velero is installed |
| `spec.veleroConfigRestoreProxy.detachManagedClusters` | If true, detach managed clusters from the backed-up hub before restoring |
| `spec.veleroConfigRestoreProxy.BackedUpHubSecretName` | Secret to access the backed-up hub during cluster detachment |

Status tracks `phase`, `lastMessage`, and the full `veleroRestore` object.

---

## Velero Schedules

The operator creates **5 Velero Schedule CRs** in the `open-cluster-management-backup` namespace, organised by data category:

| Schedule Name | Data Category | Contents |
|---|---|---|
| `acm-credentials-schedule` | Passive | ACM credentials and secrets |
| `acm-resources-schedule` | Passive | Core ACM hub resources |
| `acm-resources-generic-schedule` | Passive | Generic/app resources not covered above |
| `acm-managed-clusters-schedule` | **Activation** | Managed cluster activation data |
| `acm-validation-policy-schedule` | Passive | Validation policies |

### Data Categories

**Passive data** (credentials, resources, apps) can be restored to a passive standby hub. Restoring passive data alone does **not** reconnect managed clusters to the new hub; the original hub remains active.

**Activation data** (`acm-managed-clusters-schedule`) contains the managed-cluster resources needed to re-register clusters. Restoring this schedule on the new hub reconnects all managed clusters, making the new hub active. This is the final step in a DR failover.

---

## Backup Selection

### Included by Default

Resources whose API group matches any of:

- `*.open-cluster-management.io`
- `*.hive.openshift.io`
- `argoproj.io`
- `app.k8s.io`

Namespaces included:

- `open-cluster-management-agent`
- `open-cluster-management-hub`
- `hive`
- `openshift-operator-lifecycle-manager`
- `open-cluster-management-observability`
- All app Channel namespaces (excluding `open-cluster-management/charts-v1`)
- All ManagedCluster namespaces (excluding `local-cluster`)

### Excluded by Default

Resources whose API group matches:

- `internal.*`
- `operator.*`
- `work.*`
- `search.*`
- `velero.io`

### Including Custom Resources

To include a custom resource in backups, add the label:

```yaml
cluster.open-cluster-management.io/backup: ""
```

---

## Controller Flow

### BackupReconciler

1. Reconcile loop triggered by `Backup` CR changes; requeues every 1 minute.
2. Calls `getActiveBackupName` — returns existing in-progress backup name, or generates a new timestamped name.
3. If the Velero Backup CR does not exist:
   - Calls `canStartBackup` to check the interval since last completion.
   - Calls `cleanupBackups` to delete oldest backups exceeding `maxBackups` (error-status backups deleted first).
   - Calls `setBackupInfo` to populate included namespaces (ACM, observability, channels, managed clusters).
   - Creates the Velero `Backup` CR.
4. If the Velero Backup CR exists: reads phase/progress and updates `Backup.Status`.
5. Updates `Backup.Status` via `Status().Update`.

### RestoreReconciler

1. Reconcile loop triggered by `Restore` CR changes; requeues every 1 minute until finished.
2. After storage validation, runs **operator validation** (`controllers/operator_validation.go`): load `acm-dr-required-operators` from the cluster when `veleroCredentialsBackupName: skip`, or otherwise from a probe Velero restore of the credentials backup (configmaps only) even if a ConfigMap is already present on the cluster. Validation does not run at all when every backup selector is `skip`. Checks OLM CSV `Succeeded` and CRD `Established` for each recorded operator unless `spec.ignoreOpValidation` is set. A `Passed`/`Skipped` outcome normally ends validation for a restore, but `syncRestoreWithNewBackups` restores keep ingesting new credentials backups indefinitely, so they re-run validation against each newly resolved backup (cheaply short-circuited when the backup hasn't changed) — this lets an operator that goes missing later flip an `Enabled` restore to `EnabledWithErrors`.
3. Calls `getVeleroRestoreName` to derive the Velero Restore name (`<restore-name>-<backup-name>`).
4. If the Velero Restore CR does not exist: sets `spec.backupName` and creates it.
5. If the Velero Restore CR exists: reads phase and updates `Restore.Status`. Probe restores for operator validation are excluded from aggregated phase.
6. When restore reaches a terminal phase (`Completed`, `Failed`, `PartiallyFailed`, `FailedValidation`), stops requeuing.

### BackupScheduleReconciler (operator inventory)

During `prepareForBackup`, the schedule reconciler updates ConfigMap `acm-dr-required-operators` with OLM subscriptions (excluding most platform `openshift-*` namespaces). A subscription is also skipped if it has no resolved package/CSV name, no matching CSV object, or a CSV whose phase is not `Succeeded` — so an operator still installing at backup time is not recorded as required. The ConfigMap is labeled `cluster.open-cluster-management.io/backup: acm-dr-operators` so it is included in the credentials Velero schedule only.

#### Known limitations (operator validation)

The probe mechanism (a short-lived Velero `Restore` used to fetch the inventory ConfigMap from a credentials backup) and the inventory-collection step have a few narrow timing windows that are accepted as documented limitations rather than fixed, since closing them fully would require redesigning the probe lifecycle (e.g. a fencing/generation token) rather than a local patch. None of these corrupt data restored to the hub, but several can persist well beyond the reconcile that triggers them — not just "one bad cycle that self-corrects":

- **Probe supersession race**: deleting a superseded probe (`createNewOperatorListProbe`) does not cancel Velero's in-flight restore of it. If that probe finishes after the new probe's ConfigMap clear, it can rewrite the inventory ConfigMap, and the new probe may validate against the superseded backup's operator list instead of its own. The resulting `Passed`/`Skipped` status can then persist for the rest of the restore, or until a newer credentials backup is selected in sync mode — it is not limited to the reconcile where the race occurred.
- **Lost probe-name tracking**: if the status update recording a new probe's name fails after the probe is created, a later reconcile that moves to a newer backup has no record of that probe to delete, so it's never cleaned up and can still hit the race above.
- **Per-key backup validation gap**: when `Credentials` and `CredentialsActive` resolve to different concrete backup names (possible with an explicit, non-`latest` credentials backup name plus managed-cluster activation), only the `Credentials` backup is actually probed. The mismatch check against `CredentialsActive` can then clear and re-run validation every reconcile without ever converging, blocking the data restore indefinitely rather than just delaying it one cycle.
- **Mid-flight `namespaceMapping` edits**: if `spec.namespaceMapping` changes between probe creation and completion, the probe already wrote its inventory to the old mapped namespace, but validation reads from the newly mapped one and records `Skipped`. For a non-sync restore this `Skipped` result is permanent, not just for the next reconcile.
- **Backup/restore namespace asymmetry**: the probe filters the inventory ConfigMap by namespace before applying `namespaceMapping`, so a credentials backup created in one namespace and restored with a namespace remap can miss an inventory that does exist in the backup, again recording a `Skipped` that a non-sync restore never revisits.
- **Double failure in inventory collection**: if collecting the live operator list fails *and* the best-effort delete of the stale ConfigMap also fails, that stale ConfigMap keeps its credentials-backup label. If both keep failing across multiple `BackupSchedule` reconciles, more than one backup can capture the same stale inventory, and a later restore can then pass validation while actually missing a required operator.
- **Probe-create failure can destroy the cluster-local inventory**: `createNewOperatorListProbe` deletes the existing `acm-dr-required-operators` ConfigMap before creating the probe's Velero restore, so that the probe isn't short-circuited by a ConfigMap already present on disk. If creating the probe restore itself fails (e.g. a transient API error), the genuine cluster-local inventory is gone with nothing to replace it, and any subsequent `veleroCredentialsBackupName: skip` restore — or an interrupted retry of this same probe — reads an empty/absent ConfigMap and reports `Skipped` instead of the real inventory that existed moments earlier. Reordering the delete to after a successful probe-create would avoid this but reintroduces the supersession race above (a fast-completing probe could clobber freshly-probed valid data before the stale copy is removed); avoiding both requires a separate probe destination or a generation-fenced write, which is a larger design change out of scope here.
- **A stuck probe has no visible status or timeout**: if the operator-list probe restore stays `New`/`InProgress` indefinitely (Velero does not resume a Restore left `InProgress`), `reconcileOperatorListProbe` keeps requeuing every `pvcWaitInterval` with no bound, and `Status.OperatorValidation`/`LastMessage` never report that anything is stuck - they stay on `RestoringList` as if progress were still being made. The wait only ends on a Velero restart (which marks the Restore `Failed`, letting the backoff/retry path take over) or a manual deletion of the probe. Adding a bounded staleness timeout with its own status and a restart-free recovery path is a real behavior change, not a local patch, so it's left as a known limitation rather than guessed at here.
- **A deliberately named resources backup can collide with a probe name**: `operatorListProbeName` names the probe `<restore-name-prefix>-operator-list-<12-hex-chars>`, where the hex suffix is computable from the credentials backup name (first 12 hex characters of its SHA-256). A resources backup whose name happens to match that computed suffix would make the planned resources Velero Restore's name collide with the probe's, which `initVeleroRestores` does not detect or report as an error - the resources restore is silently not created while the probe runs in its place. This needs a resources backup deliberately named to match the computed hash, so it is not a practical accidental collision, and detecting/rejecting it would need every planned-restore creation path to verify owner identity on `AlreadyExists`, not just the probe path.
- **Activation does not force a fresh operator-health check by itself**: for a sync restore already `Passed`/`Skipped` against credentials backup A, switching `spec.veleroManagedClustersBackupName` from `skip` to `latest`/a concrete name (the documented failover step) does not by itself invalidate that result or re-check CSVs/CRDs, because neither the same-backup short-circuit in `reconcileOperatorListProbe` nor `operatorValidationBackupMismatch` key off of `veleroManagedClustersBackupName` - only whether the resolved credentials backup name has changed. If a required operator was removed from the passive hub after A was last validated, activation can proceed on that stale result until a newer credentials backup rotates in. Before failing over a long-idle passive restore, operators should independently confirm operator health rather than relying solely on a `Passed`/`Skipped` status recorded before failover was requested.

If these windows matter for your deployment (e.g. heavy use of `namespaceMapping`, or frequent credentials-backup rotation), avoid relying on `ignoreOpValidation: false` as a hard guarantee and spot-check `restore.Status.OperatorValidation` manually for critical restores. More generally, because any of the above can make `OperatorValidation` report a false `Passed`/`Skipped` against a stale or missing inventory, operators running critical restores should independently verify the CSV and CRD health they actually depend on, rather than treating `OperatorValidation` status alone as sufficient proof that required operators are present.

---

## Namespace Layout

| Namespace | Contents |
|---|---|
| `open-cluster-management-backup` | Velero Schedules, Backup CRs, Restore CRs created by this operator |
| `open-cluster-management` | ACM hub components (backed up, not operator home) |
| `open-cluster-management-agent` | Agent resources (backed up) |
| `open-cluster-management-hub` | Hub resources (backed up) |
| `hive` | Hive resources (backed up) |
| OADP namespace (configurable) | Velero deployment, `BackupStorageLocation` |

---

## Active/Passive Disaster Recovery

For active/passive hub DR, set `syncRestoreWithNewBackups: true` on the `Restore` CR. The restore controller will continuously sync the passive hub with the latest backup, keeping it warm. When failover is needed:

1. Restore passive data schedules on the new hub (hub is passive, clusters stay connected to old hub).
2. Restore activation data (`acm-managed-clusters-schedule`) to reconnect managed clusters to the new hub.

**Collision detection:** If the same resource exists on both hubs simultaneously (split-brain), the operator emits a warning event. Operators should resolve collisions before completing the failover.

---

## Dependencies

| Dependency | Version | Purpose |
|---|---|---|
| `sigs.k8s.io/controller-runtime` | v0.8.3 | Operator framework |
| `github.com/vmware-tanzu/velero` | v1.6.1 | Backup/restore engine |
| `github.com/open-cluster-management/api` | v0.0.0-20210527 | ManagedCluster types |
| `github.com/open-cluster-management/multicloud-operators-channel` | v1.2.2 | Channel types for app namespace discovery |
| `k8s.io/api`, `k8s.io/apimachinery` | v0.20.2 | Kubernetes core types |
