/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the License governing permissions and limitations
under the License.
*/

package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"time"

	v1beta1 "github.com/stolostron/cluster-backup-operator/api/v1beta1"
	veleroapi "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	operatorInventorySchemaVersion      = "1"
	operatorRestorePhaseLabel           = "cluster.open-cluster-management.io/restore-phase"
	operatorRestorePhaseValidationValue = "operator-validation"
	operatorListProbeNameSuffix         = "operator-list"

	msgOperatorsNotValidatedNoList       = "operators not validated — no operator list in backup"
	msgOperatorsNotValidatedCredsSkipped = "operators not validated — credentials backup skipped and " +
		"no operator list on the cluster"
	msgOperatorValidationBypassed = "operator validation skipped because spec.ignoreOpValidation is true"
	msgRestoringOperatorList      = "restoring operator list from credentials backup before hub restore"

	actionReadRequiredOperatorsConfigMap = "read the required-operators ConfigMap"

	// unresolvedBackupNamePlaceholder marks a Passed/Skipped validation that ran against
	// whatever ConfigMap is already on the cluster rather than a concrete, probed
	// credentials backup (see reconcileOperatorValidation's credentials-"skip" branch).
	// It must never be compared against an actual backup name.
	unresolvedBackupNamePlaceholder = "n/a"
)

var (
	subscriptionGVR = schema.GroupVersionResource{
		Group:    "operators.coreos.com",
		Version:  "v1alpha1",
		Resource: "subscriptions",
	}
	csvGVR = schema.GroupVersionResource{
		Group:    "operators.coreos.com",
		Version:  "v1alpha1",
		Resource: "clusterserviceversions",
	}
	crdGVR = schema.GroupVersionResource{
		Group:    "apiextensions.k8s.io",
		Version:  "v1",
		Resource: "customresourcedefinitions",
	}

	// openshift* operator installs to inventory; other openshift-* are CVO/platform.
	allowedOpenShiftOperatorNamespaces = map[string]struct{}{
		"openshift-operators":                 {},
		"openshift-gitops":                    {},
		"openshift-cert-manager-operator":     {},
		"open-cluster-management":             {},
		"open-cluster-management-backup":      {},
		"open-cluster-management-agent-addon": {},
		"ocm":                                 {},
		"multicluster-engine":                 {},
	}
)

// hubOperatorRecord is one user/add-on OLM operator captured for DR validation.
type hubOperatorRecord struct {
	Package   string   `json:"package"   yaml:"package"`
	Namespace string   `json:"namespace" yaml:"namespace"`
	Channel   string   `json:"channel"   yaml:"channel"`
	CSV       string   `json:"csv"       yaml:"csv"`
	CRDs      []string `json:"crds"      yaml:"crds"`
}

func namespaceEligibleForOperatorInventory(ns string) bool {
	if ns == "kube-system" || ns == "openshift" {
		return false
	}
	if strings.HasPrefix(ns, "openshift-") {
		_, ok := allowedOpenShiftOperatorNamespaces[ns]
		return ok
	}
	return true
}

func updateRequiredOperatorsConfigMap(
	ctx context.Context,
	c client.Client,
	dyn dynamic.Interface,
	backupNS string,
) error {
	logger := log.FromContext(ctx)

	operators, err := collectInstalledHubOperators(ctx, dyn)
	if err != nil {
		logger.Error(err, "unable to list OLM subscriptions for operator inventory; "+
			"removing any prior ConfigMap so this backup is not validated against a stale inventory")
		// Fail open on backup — do not block the schedule — but a prior ConfigMap left in
		// place would be captured by this backup as if it reflected the operators
		// currently installed, when it may list operators since removed (false Failed on
		// restore) or omit ones since added (false Passed). Deleting it makes this
		// backup validate as "no inventory" (Skipped) instead of against stale data.
		staleCM := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name:      v1beta1.HubRequiredOperatorsConfigMapName,
			Namespace: backupNS,
		}}
		if delErr := c.Delete(ctx, staleCM); delErr != nil && !k8serr.IsNotFound(delErr) {
			return delErr
		}
		return nil
	}

	operatorsYAML, err := yaml.Marshal(operators)
	if err != nil {
		return err
	}

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      v1beta1.HubRequiredOperatorsConfigMapName,
			Namespace: backupNS,
			Labels: map[string]string{
				backupCredsClusterLabel: v1beta1.HubRequiredOperatorsBackupLabelValue,
			},
		},
		Data: map[string]string{
			"schemaVersion": operatorInventorySchemaVersion,
			"operators":     string(operatorsYAML),
		},
	}

	existing := &corev1.ConfigMap{}
	err = c.Get(ctx, types.NamespacedName{Name: cm.Name, Namespace: cm.Namespace}, existing)
	if k8serr.IsNotFound(err) {
		return c.Create(ctx, cm)
	}
	if err != nil {
		return err
	}
	existing.Data = cm.Data
	existing.Labels = cm.Labels
	return c.Update(ctx, existing)
}

func collectInstalledHubOperators(
	ctx context.Context,
	dyn dynamic.Interface,
) ([]hubOperatorRecord, error) {
	if dyn == nil {
		return nil, fmt.Errorf("dynamic client is required")
	}

	// A single cluster-wide List avoids one request per namespace (including every
	// namespace with no Subscriptions at all, e.g. every managed-cluster namespace).
	subList, err := dyn.Resource(subscriptionGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		if metaIsNoMatch(err) {
			// Subscription CRD not installed (no OLM on this hub) - an empty
			// inventory is accurate, not partial.
			return []hubOperatorRecord{}, nil
		}
		// A Forbidden (or any other) error here means operators could not be
		// observed: returning a partial list as success would let the caller
		// overwrite a complete prior inventory with incomplete data. Propagate so
		// updateRequiredOperatorsConfigMap fails open and removes the prior
		// ConfigMap, instead of letting this backup capture an incomplete inventory.
		return nil, err
	}

	seen := make(map[string]struct{})
	records := make([]hubOperatorRecord, 0)

	for i := range subList.Items {
		ns := subList.Items[i].GetNamespace()
		if !namespaceEligibleForOperatorInventory(ns) {
			continue
		}
		rec, ok, err := subscriptionToRecord(ctx, dyn, &subList.Items[i])
		if err != nil {
			// CSV install state could not be observed: a partial inventory would
			// publish as complete, so fail open and remove the prior ConfigMap.
			return nil, err
		}
		if !ok {
			continue
		}
		key := rec.Package + "/" + rec.Namespace
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		records = append(records, rec)
	}
	return records, nil
}

func metaIsNoMatch(err error) bool {
	return k8serr.IsNotFound(err) || meta.IsNoMatchError(err)
}

// subscriptionToRecord resolves a subscription to its installed operator record. The
// bool return means "no record, but not an error" (e.g. no CSV installed yet); the
// error return means the CSV's install state could not be observed at all (e.g. a
// transient or Forbidden Get error), which the caller must treat as a failed
// collection rather than silently publishing an incomplete inventory as complete.
func subscriptionToRecord(
	ctx context.Context,
	dyn dynamic.Interface,
	sub *unstructured.Unstructured,
) (hubOperatorRecord, bool, error) {
	pkg, _, _ := unstructured.NestedString(sub.Object, "spec", "name")
	if pkg == "" {
		return hubOperatorRecord{}, false, nil
	}
	channel, _, _ := unstructured.NestedString(sub.Object, "spec", "channel")
	ns := sub.GetNamespace()

	// installedCSV is the version actually running; currentCSV is the newest version
	// known to the channel. During an OLM upgrade, installedCSV can still name the
	// outgoing CSV (phase "Replacing") while currentCSV already names its Succeeded
	// replacement - try both, in that order, and record whichever one has actually
	// succeeded, instead of dropping the operator from the inventory entirely.
	installedCSV, _, _ := unstructured.NestedString(sub.Object, "status", "installedCSV")
	currentCSV, _, _ := unstructured.NestedString(sub.Object, "status", "currentCSV")
	candidates := make([]string, 0, 2)
	if installedCSV != "" {
		candidates = append(candidates, installedCSV)
	}
	if currentCSV != "" && currentCSV != installedCSV {
		candidates = append(candidates, currentCSV)
	}

	for _, csvName := range candidates {
		csv, err := dyn.Resource(csvGVR).Namespace(ns).Get(ctx, csvName, metav1.GetOptions{})
		if err != nil {
			if k8serr.IsNotFound(err) {
				continue
			}
			return hubOperatorRecord{}, false, err
		}
		phase, _, _ := unstructured.NestedString(csv.Object, "status", "phase")
		if phase != "Succeeded" {
			continue
		}
		return hubOperatorRecord{
			Package:   pkg,
			Namespace: ns,
			Channel:   channel,
			CSV:       csvName,
			CRDs:      csvOwnedCRDNames(csv),
		}, true, nil
	}
	return hubOperatorRecord{}, false, nil
}

func csvOwnedCRDNames(csv *unstructured.Unstructured) []string {
	owned, found, _ := unstructured.NestedSlice(csv.Object, "spec", "customresourcedefinitions", "owned")
	if !found {
		return nil
	}
	out := make([]string, 0, len(owned))
	for i := range owned {
		m, ok := owned[i].(map[string]interface{})
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(m, "name")
		if name != "" {
			out = append(out, name)
		}
	}
	return out
}

func parseOperatorInventoryConfigMap(cm *corev1.ConfigMap) ([]hubOperatorRecord, string, error) {
	if cm == nil || cm.Data == nil {
		return nil, "", fmt.Errorf("empty configmap")
	}
	schema := cm.Data["schemaVersion"]
	if schema != operatorInventorySchemaVersion {
		return nil, schema, fmt.Errorf("unsupported operator inventory schemaVersion %q", schema)
	}
	raw, hasOperatorsKey := cm.Data["operators"]
	if !hasOperatorsKey {
		return nil, schema, fmt.Errorf("operator inventory ConfigMap missing the %q key", "operators")
	}
	if strings.TrimSpace(raw) == "" || raw == "[]" || raw == "null" {
		return []hubOperatorRecord{}, schema, nil
	}
	var records []hubOperatorRecord
	dec := yaml.NewDecoder(strings.NewReader(raw))
	if err := dec.Decode(&records); err != nil {
		return nil, schema, err
	}
	// yaml.Unmarshal silently reads only the first "---"-separated document; decode
	// again expecting EOF so a second document (which could smuggle extra required
	// operators past a seemingly-empty or short first document) is rejected instead
	// of silently ignored.
	var extra interface{}
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, schema, fmt.Errorf("operator inventory contains more than one YAML document")
		}
		return nil, schema, err
	}
	return records, schema, nil
}

func isOperatorValidationVeleroRestore(vr *veleroapi.Restore) bool {
	if vr == nil || vr.Labels == nil {
		return false
	}
	return vr.Labels[operatorRestorePhaseLabel] == operatorRestorePhaseValidationValue
}

// operatorValidationBackupMismatch reports whether the credentials backup that
// operator validation approved this reconcile differs from the one
// veleroRestoresToCreate actually resolved moments later, via an independent Backup
// List call in retrieveRestoreDetails. A new credentials backup can complete in that
// window, which would otherwise let initVeleroRestores restore it without ever
// validating its operators. Any name difference counts as a mismatch: occasionally
// re-validating a sibling backup that's practically equivalent to the one already
// validated is cheap, and far simpler and safer than trying to decide which
// differences are "close enough" to tolerate.
func operatorValidationBackupMismatch(
	restore *v1beta1.Restore,
	veleroRestoresToCreate map[ResourceType]*veleroapi.Restore,
) bool {
	st := restore.Status.OperatorValidation
	if st == nil || (st.State != v1beta1.OperatorValidationPassed && st.State != v1beta1.OperatorValidationSkipped) {
		return false
	}
	if st.BackupName == "" || st.BackupName == unresolvedBackupNamePlaceholder {
		// Validation ran against whatever required-operators ConfigMap was already on the
		// cluster, not against a concrete backup (credentials were "skip" at the time - see
		// reconcileOperatorValidation's skip branch). If the spec has since moved off "skip"
		// to a concrete credentials backup, that backup was never actually probed: treat
		// this as a mismatch so validation reruns against it, instead of letting the stale
		// skip-path result authorize restoring an unvalidated backup.
		return veleroRestoresToCreate[Credentials] != nil
	}
	for _, key := range []ResourceType{Credentials, CredentialsActive} {
		vr := veleroRestoresToCreate[key]
		if vr != nil && vr.Spec.BackupName != st.BackupName {
			return true
		}
	}
	return false
}

// isSkipAllBackupsExplicit reports whether every backup selector is explicitly set to
// "skip". Unlike isSkipAllRestores, an unset (nil) selector does not count as skip here -
// it only fires once the caller has actually opted out of restoring anything.
func isSkipAllBackupsExplicit(restore *v1beta1.Restore) bool {
	names := []*string{
		restore.Spec.VeleroManagedClustersBackupName,
		restore.Spec.VeleroCredentialsBackupName,
		restore.Spec.VeleroResourcesBackupName,
	}
	for _, n := range names {
		if n == nil || strings.ToLower(strings.TrimSpace(*n)) != skipRestoreStr {
			return false
		}
	}
	return true
}

// credentialsBackupSpec returns the normalized spec.veleroCredentialsBackupName value
// reconcileOperatorValidation uses to choose between probing a concrete credentials
// backup and trusting the cluster-local inventory ConfigMap ("skip").
func credentialsBackupSpec(restore *v1beta1.Restore) string {
	if restore.Spec.VeleroCredentialsBackupName == nil {
		return latestBackupStr
	}
	return strings.TrimSpace(strings.ToLower(*restore.Spec.VeleroCredentialsBackupName))
}

// validatedAgainstConcreteBackup reports whether st records an outcome checked against
// an actual credentials backup, as opposed to unresolvedBackupNamePlaceholder (the
// cluster-local "skip" path) or an empty/unset name.
func validatedAgainstConcreteBackup(st *v1beta1.OperatorValidationStatus) bool {
	return st != nil && st.BackupName != "" && st.BackupName != unresolvedBackupNamePlaceholder
}

// operatorValidationShouldRun reports whether operator validation must run (or
// re-run) this reconcile. A Passed/Skipped outcome normally ends validation for
// good, but sync-mode restores keep ingesting new credentials backups
// indefinitely (see initVeleroRestores), so they must keep re-checking against
// whichever backup is current — otherwise an operator that goes missing after
// the first pass would never be caught again. A Passed/Skipped result validated
// against a concrete backup is also re-run once credentials move to "skip", since
// that result no longer reflects what will actually be checked. A stale Bypassed
// status is also re-evaluated once spec.ignoreOpValidation is unset again.
func operatorValidationShouldRun(restore *v1beta1.Restore) bool {
	if restore.Spec.IgnoreOpValidation || isSkipAllBackupsExplicit(restore) {
		// A restore with every backup selector explicitly set to skip requests no data
		// restore at all, so there is nothing for a missing operator to block.
		return false
	}
	st := restore.Status.OperatorValidation
	if st == nil {
		return true
	}
	if st.State == v1beta1.OperatorValidationPassed || st.State == v1beta1.OperatorValidationSkipped {
		if validatedAgainstConcreteBackup(st) && credentialsBackupSpec(restore) == skipRestoreStr {
			// The validation source is changing from a specific credentials backup to
			// whatever's on the cluster right now - operatorValidationBackupMismatch
			// can't catch this direction (there's no Credentials entry left to compare
			// against once credentials are "skip"), so re-run here instead of trusting a
			// result that checked a different source entirely.
			return true
		}
		isValidSync, _ := isValidSyncOptions(restore)
		return isValidSync
	}
	return true
}

func ensureOperatorValidationBypassed(restore *v1beta1.Restore) {
	if !restore.Spec.IgnoreOpValidation {
		return
	}
	if restore.Status.OperatorValidation != nil &&
		restore.Status.OperatorValidation.State == v1beta1.OperatorValidationBypassed {
		return
	}
	restore.Status.OperatorValidation = &v1beta1.OperatorValidationStatus{
		State:   v1beta1.OperatorValidationBypassed,
		Message: msgOperatorValidationBypassed,
	}
	restore.Status.LastMessage = msgOperatorValidationBypassed
	appendRestoreStatusMessage(restore, msgOperatorValidationBypassed)
}

func appendRestoreStatusMessage(restore *v1beta1.Restore, msg string) {
	for i := range restore.Status.Messages {
		if restore.Status.Messages[i] == msg {
			return
		}
	}
	restore.Status.Messages = append(restore.Status.Messages, msg)
}

func (r *RestoreReconciler) reconcileOperatorValidation(
	ctx context.Context,
	restore *v1beta1.Restore,
) (ctrl.Result, bool, error) {
	if restore.Spec.IgnoreOpValidation {
		ensureOperatorValidationBypassed(restore)
		return ctrl.Result{}, true, nil
	}

	credBackup := credentialsBackupSpec(restore)

	if credBackup != skipRestoreStr {
		// Always validate against the concrete credentials backup that will actually be
		// restored, rather than trusting whatever required-operators ConfigMap happens to
		// already be on the cluster: that ConfigMap carries no record of which backup
		// produced it, so it could belong to a different backup, a stale sync cycle, or
		// be this hub's own live inventory (e.g. after a failback, the old primary still
		// has the inventory for its own operators, not the new primary's). This applies
		// equally to "latest" — reconcileOperatorListProbe resolves it to a concrete
		// backup and short-circuits once that exact backup has already passed, so this
		// doesn't re-probe on every reconcile.
		return r.reconcileOperatorListProbe(ctx, restore, credBackup)
	}

	// Read via the direct Kubernetes API, not the manager's cached r.Get: this ConfigMap is
	// expected to already be on the cluster (credentials are "skip"), but the informer cache
	// can still lag right after it was created, reporting a false NotFound that records
	// Skipped and lets the restore proceed unvalidated (see resolveOperatorListProbePhase's
	// equivalent direct read on the probe-completion path).
	cm, cmErr := r.KubeClient.CoreV1().ConfigMaps(operatorListTargetNamespace(restore)).Get(
		ctx, v1beta1.HubRequiredOperatorsConfigMapName, metav1.GetOptions{},
	)

	// A Passed/Skipped result recorded here checked whatever ConfigMap happens to be on
	// the cluster right now, not any specific backup - record the unresolved placeholder,
	// not whatever concrete backup name happened to be recorded before credentials moved
	// to "skip". Otherwise, if credentials later move back to that same concrete name,
	// reconcileOperatorListProbe's same-backup short-circuit (st.BackupName == credName)
	// would see a name "match" and skip re-validating a backup that was never actually
	// probed.
	if cmErr == nil {
		return r.validateOperatorsFromConfigMap(ctx, restore, unresolvedBackupNamePlaceholder, cm)
	}
	if k8serr.IsNotFound(cmErr) {
		setOperatorValidationSkipped(
			restore, unresolvedBackupNamePlaceholder, msgOperatorsNotValidatedCredsSkipped,
		)
		return ctrl.Result{}, true, nil
	}
	return operatorValidationError(
		ctx, restore, actionReadRequiredOperatorsConfigMap, existingOperatorValidationBackupName(restore), cmErr,
	)
}

// existingOperatorValidationBackupName returns the credentials backup name already
// recorded on the restore's operator validation status, if any, so error paths that
// don't resolve a backup name of their own don't clobber a previously known one.
func existingOperatorValidationBackupName(restore *v1beta1.Restore) string {
	if restore.Status.OperatorValidation == nil {
		return ""
	}
	return restore.Status.OperatorValidation.BackupName
}

// operatorValidationError records a clear, actionable restore status for an
// unexpected error encountered while validating required operators (e.g. an
// RBAC misconfiguration reading CSVs/CRDs), instead of silently bubbling a raw
// API error up through Reconcile with no explanation in status. It requeues
// like every other operator validation failure path so the check retries
// automatically once the underlying problem is fixed. backupName should be the
// credentials backup this check ran against, if known, so sync-mode's
// same-backup short-circuit and the status display keep tracking it through
// the failure instead of reverting to "n/a".
func operatorValidationError(
	ctx context.Context,
	restore *v1beta1.Restore,
	action, backupName string,
	err error,
) (ctrl.Result, bool, error) {
	msg := fmt.Sprintf("unable to %s for operator validation: %v", action, err)
	setOperatorValidationState(restore, v1beta1.OperatorValidationFailed, backupName, msg, nil)
	updateRestoreStatus(log.FromContext(ctx), v1beta1.RestorePhaseError, msg, restore)
	return ctrl.Result{RequeueAfter: failureInterval}, false, nil
}

// setOperatorValidationSkipped records a Skipped validation result against backupName
// (if known), so sync-mode's same-backup short-circuit recognizes this backup was
// already resolved to "skipped" and doesn't needlessly re-probe it every reconcile.
func setOperatorValidationSkipped(restore *v1beta1.Restore, backupName, msg string) {
	setOperatorValidationState(restore, v1beta1.OperatorValidationSkipped, backupName, msg, nil)
	restore.Status.LastMessage = msg
	appendRestoreStatusMessage(restore, msg)
}

// operatorListProbeName derives a deterministic, collision-safe name for the
// operator-list probe restore of a given credentials backup. The backup identity is
// encoded as a fixed-length hash suffix so two different (long) credential backup names
// that would otherwise be truncated to the same prefix by getValidKsRestoreName cannot
// collide; only the Restore name prefix is shortened if the result would exceed the
// Kubernetes name length limit.
func operatorListProbeName(restoreName, credName string) string {
	const maxNameLen = 252
	hash := sha256.Sum256([]byte(credName))
	suffix := "-" + operatorListProbeNameSuffix + "-" + hex.EncodeToString(hash[:])[:12]
	maxPrefixLen := maxNameLen - len(suffix)
	if maxPrefixLen < 0 {
		maxPrefixLen = 0
	}
	if len(restoreName) > maxPrefixLen {
		// A truncated prefix ending in "." would be followed immediately by the
		// suffix's leading "-", producing a label that starts with "-" and so fails
		// Kubernetes name validation (RFC 1123 subdomain) on every create attempt.
		restoreName = strings.TrimRight(restoreName[:maxPrefixLen], ".")
	}
	return restoreName + suffix
}

func (r *RestoreReconciler) reconcileOperatorListProbe(
	ctx context.Context,
	restore *v1beta1.Restore,
	credBackupSpec string,
) (ctrl.Result, bool, error) {
	veleroBackups := &veleroapi.BackupList{}
	if err := r.List(ctx, veleroBackups, client.InNamespace(restore.Namespace)); err != nil {
		return operatorValidationError(
			ctx, restore, "list Velero backups", existingOperatorValidationBackupName(restore), err,
		)
	}
	credName, _, err := getVeleroBackupName(
		ctx, r.Client, restore.Namespace, Credentials, credBackupSpec, veleroBackups,
	)
	if err != nil {
		return operatorValidationError(
			ctx, restore, "resolve the credentials backup", existingOperatorValidationBackupName(restore), err,
		)
	}

	// Already validated against this exact backup; skip re-probing and
	// re-checking CSVs/CRDs until a newer credentials backup supersedes it.
	// This is what lets sync-mode restores (which keep ingesting new backups —
	// see initVeleroRestores) notice a later-missing operator without redoing
	// the full check every reconcile once a backup has already passed.
	if st := restore.Status.OperatorValidation; st != nil && st.BackupName == credName &&
		(st.State == v1beta1.OperatorValidationPassed || st.State == v1beta1.OperatorValidationSkipped) {
		return ctrl.Result{}, true, nil
	}

	probeName := operatorListProbeName(restore.Name, credName)

	var existing veleroapi.Restore
	getErr := r.Get(ctx, types.NamespacedName{Name: probeName, Namespace: restore.Namespace}, &existing)
	if getErr != nil && !k8serr.IsNotFound(getErr) {
		return operatorValidationError(ctx, restore, "read the operator-list probe restore", credName, getErr)
	}
	if getErr == nil {
		// Two Restore names that share their truncated prefix (see
		// operatorListProbeName) and resolve the same credName produce the same probe
		// name. Never silently adopt another Restore's probe result - fail loudly
		// instead of validating against inventory data this Restore didn't actually
		// probe.
		if owner := metav1.GetControllerOf(&existing); owner == nil || owner.UID != restore.UID {
			return operatorValidationError(ctx, restore, "verify the operator-list probe restore's owner", credName,
				fmt.Errorf("probe restore %s/%s is owned by a different Restore (probe name collision)",
					existing.Namespace, existing.Name))
		}
	}
	if k8serr.IsNotFound(getErr) {
		// Captured here, not persisted to status yet: createNewOperatorListProbe must
		// delete this superseded probe before VeleroOperatorListRestoreName is updated to
		// probeName, or a failure in between would make the next reconcile think there is
		// nothing left to delete, letting the superseded probe outlive this clear/create
		// cycle (see createNewOperatorListProbe).
		previousProbeName := restore.Status.VeleroOperatorListRestoreName
		return r.createNewOperatorListProbe(ctx, restore, probeName, previousProbeName, credName)
	}

	restore.Status.VeleroOperatorListRestoreName = probeName
	return r.resolveOperatorListProbePhase(ctx, restore, &existing, probeName, credName)
}

// createNewOperatorListProbe starts a fresh probe restore for a credentials backup
// that hasn't been validated before (a different credName always means a new probe
// name - see getValidKsRestoreName). A still-outstanding probe for an earlier backup is
// deleted first: left running, it could restore the inventory ConfigMap after this
// probe's own clear below, so a later reconcile would validate this backup against the
// earlier backup's operators instead of this backup's own (or lack of) inventory. Any
// inventory ConfigMap left behind is then cleared: ExistingResourcePolicy=Update only
// updates resources present in the new backup, so if this backup has no inventory
// ConfigMap, a stale one would otherwise survive and be validated as if current.
func (r *RestoreReconciler) createNewOperatorListProbe(
	ctx context.Context,
	restore *v1beta1.Restore,
	probeName, previousProbeName, credName string,
) (ctrl.Result, bool, error) {
	if previousProbeName != "" && previousProbeName != probeName {
		staleProbe := &veleroapi.Restore{ObjectMeta: metav1.ObjectMeta{
			Name:      previousProbeName,
			Namespace: restore.Namespace,
		}}
		if delErr := r.Delete(ctx, staleProbe); delErr != nil && !k8serr.IsNotFound(delErr) {
			return operatorValidationError(
				ctx, restore, "delete the superseded operator-list probe restore", credName, delErr,
			)
		}
	}
	// Only now record the new probe name: recording it before the delete above succeeds
	// would let a later failure lose track of which probe still needs cleanup.
	restore.Status.VeleroOperatorListRestoreName = probeName

	staleCM := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name:      v1beta1.HubRequiredOperatorsConfigMapName,
		Namespace: operatorListTargetNamespace(restore),
	}}
	if delErr := r.Delete(ctx, staleCM); delErr != nil && !k8serr.IsNotFound(delErr) {
		return operatorValidationError(
			ctx, restore, "clear the stale required-operators ConfigMap", credName, delErr,
		)
	}
	if err := r.createOperatorListVeleroRestore(ctx, restore, probeName, credName); err != nil {
		return operatorValidationError(ctx, restore, "create the operator-list probe restore", credName, err)
	}
	setOperatorValidationPending(restore, credName, msgRestoringOperatorList)
	return ctrl.Result{RequeueAfter: pvcWaitInterval}, false, nil
}

// retryFailedOperatorListProbe records msg as a Failed validation result and deletes the
// terminally-failed probe once failureInterval has elapsed since it finished, so the next
// reconcile creates a fresh probe for the same credName (see createNewOperatorListProbe's
// NotFound path in reconcileOperatorListProbe). The probe is owned by this ACM Restore
// (Owns(&veleroapi.Restore{}) with no predicates), so deleting it queues an immediate
// reconcile - deleting it right away would bypass failureInterval and retry in a tight
// create/fail/delete loop if the underlying cause (e.g. a missing backup) hasn't been
// fixed yet. Only delete once failureInterval has actually elapsed since the probe
// finished. Velero leaves CompletionTimestamp unset for FailedValidation (it only sets it
// for Failed/PartiallyFailed/Completed), so fall back to CreationTimestamp then.
func (r *RestoreReconciler) retryFailedOperatorListProbe(
	ctx context.Context,
	restore *v1beta1.Restore,
	existing *veleroapi.Restore,
	credName, msg string,
) (ctrl.Result, bool, error) {
	setOperatorValidationState(restore, v1beta1.OperatorValidationFailed, credName, msg, nil)
	updateRestoreStatus(log.FromContext(ctx), v1beta1.RestorePhaseError, msg, restore)
	finished := existing.Status.CompletionTimestamp
	if finished == nil {
		finished = &existing.CreationTimestamp
	}
	if !finished.IsZero() {
		if wait := failureInterval - time.Since(finished.Time); wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, false, nil
		}
	}
	if delErr := r.Delete(ctx, existing); delErr != nil && !k8serr.IsNotFound(delErr) {
		return operatorValidationError(ctx, restore, "delete the failed operator-list probe restore", credName, delErr)
	}
	return ctrl.Result{RequeueAfter: failureInterval}, false, nil
}

// resolveOperatorListProbePhase reacts to the current phase of an already-existing
// operator-list probe restore.
func (r *RestoreReconciler) resolveOperatorListProbePhase(
	ctx context.Context,
	restore *v1beta1.Restore,
	existing *veleroapi.Restore,
	probeName, credName string,
) (ctrl.Result, bool, error) {
	phase := existing.Status.Phase
	if phase == "" {
		phase = veleroapi.RestorePhaseNew
	}
	switch phase {
	case veleroapi.RestorePhaseNew, veleroapi.RestorePhaseInProgress:
		setOperatorValidationState(restore, v1beta1.OperatorValidationRestoringList, credName, msgRestoringOperatorList, nil)
		restore.Status.LastMessage = msgRestoringOperatorList
		return ctrl.Result{RequeueAfter: pvcWaitInterval}, false, nil
	case veleroapi.RestorePhaseFailed, veleroapi.RestorePhaseFailedValidation:
		msg := fmt.Sprintf("operator list restore %s failed", probeName)
		return r.retryFailedOperatorListProbe(ctx, restore, existing, credName, msg)
	case veleroapi.RestorePhaseCompleted, veleroapi.RestorePhasePartiallyFailed:
		// Read via the direct Kubernetes API (not the manager's cached r.Get): the
		// ConfigMap was just written by Velero, a process outside this controller, so
		// the informer cache backing r.Get can still lag and report NotFound even though
		// the ConfigMap exists. A false NotFound here records Skipped, and for a
		// non-sync restore that ends validation for good - a stale read would then
		// silently bypass validation permanently instead of just delaying it one cycle.
		// Read from operatorListTargetNamespace, not restore.Namespace directly: the probe
		// restores the ConfigMap through the same NamespaceMapping as the main restore, so a
		// mapped restore.Namespace lands the ConfigMap in the mapped target namespace instead.
		cm, err := r.KubeClient.CoreV1().ConfigMaps(operatorListTargetNamespace(restore)).Get(
			ctx, v1beta1.HubRequiredOperatorsConfigMapName, metav1.GetOptions{},
		)
		if err != nil {
			if k8serr.IsNotFound(err) {
				if phase == veleroapi.RestorePhaseCompleted {
					setOperatorValidationSkipped(restore, credName, msgOperatorsNotValidatedNoList)
					return ctrl.Result{}, true, nil
				}
				// PartiallyFailed means Velero hit an item-level error restoring the probe,
				// so a missing ConfigMap can't be trusted as "no list was ever backed up"
				// the way it can for Completed - retry via the same bounded
				// recreate-after-backoff path as Failed/FailedValidation, rather than
				// leaving this probe terminally Failed: once the underlying cause (e.g. a
				// transient item-restore error) clears, a fresh probe can still succeed.
				msg := fmt.Sprintf(
					"operator list restore %s partially failed and the required-operators ConfigMap was not found",
					probeName,
				)
				return r.retryFailedOperatorListProbe(ctx, restore, existing, credName, msg)
			}
			return operatorValidationError(ctx, restore, actionReadRequiredOperatorsConfigMap, credName, err)
		}
		return r.validateOperatorsFromConfigMap(ctx, restore, credName, cm)
	default:
		return ctrl.Result{RequeueAfter: pvcWaitInterval}, false, nil
	}
}

func (r *RestoreReconciler) createOperatorListVeleroRestore(
	ctx context.Context,
	restore *v1beta1.Restore,
	name, backupName string,
) error {
	restorePVs := false
	labelKey := backupCredsClusterLabel
	labelVal := v1beta1.HubRequiredOperatorsBackupLabelValue
	veleroRestore := &veleroapi.Restore{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: restore.Namespace,
			Labels: map[string]string{
				operatorRestorePhaseLabel: operatorRestorePhaseValidationValue,
			},
		},
		Spec: veleroapi.RestoreSpec{
			BackupName:         backupName,
			IncludedNamespaces: []string{restore.Namespace},
			IncludedResources:  []string{"configmaps"},
			LabelSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{labelKey: labelVal},
			},
			ExistingResourcePolicy: veleroapi.PolicyTypeUpdate,
			RestorePVs:             &restorePVs,
		},
	}
	// Mirror the main restore's namespace mapping (see setVeleroRestoreOptionalFields in
	// restore.go): if the main restore remaps restore.Namespace to a different target, the
	// inventory ConfigMap lands there too, and this probe must restore it to the same place
	// or operatorListTargetNamespace's later lookup would miss it.
	if restore.Spec.NamespaceMapping != nil {
		veleroRestore.Spec.NamespaceMapping = restore.Spec.NamespaceMapping
	}
	if err := ctrl.SetControllerReference(restore, veleroRestore, r.Scheme); err != nil {
		return err
	}
	return r.Create(ctx, veleroRestore)
}

// operatorListTargetNamespace returns the namespace the operator-list probe's inventory
// ConfigMap actually lands in: restore.Namespace, unless the main restore's NamespaceMapping
// remaps it to a different target namespace.
func operatorListTargetNamespace(restore *v1beta1.Restore) string {
	if mapped, ok := restore.Spec.NamespaceMapping[restore.Namespace]; ok {
		return mapped
	}
	return restore.Namespace
}

func setOperatorValidationPending(restore *v1beta1.Restore, backupName, msg string) {
	setOperatorValidationState(restore, v1beta1.OperatorValidationPending, backupName, msg, nil)
}

func setOperatorValidationState(
	restore *v1beta1.Restore,
	state v1beta1.OperatorValidationState,
	backupName, msg string,
	missing []string,
) {
	restore.Status.OperatorValidation = &v1beta1.OperatorValidationStatus{
		State:            state,
		BackupName:       backupName,
		Message:          msg,
		MissingOperators: missing,
	}
}

func (r *RestoreReconciler) validateOperatorsFromConfigMap(
	ctx context.Context,
	restore *v1beta1.Restore,
	backupName string,
	cm *corev1.ConfigMap,
) (ctrl.Result, bool, error) {
	records, schema, err := parseOperatorInventoryConfigMap(cm)
	if err != nil {
		msg := fmt.Sprintf("invalid operator inventory ConfigMap: %v", err)
		failOperatorValidation(restore, backupName, msg, nil)
		return operatorValidationFailureResult(), false, nil
	}
	if schema != operatorInventorySchemaVersion {
		msg := fmt.Sprintf("unsupported operator inventory schemaVersion %q", schema)
		failOperatorValidation(restore, backupName, msg, nil)
		return operatorValidationFailureResult(), false, nil
	}
	if len(records) == 0 {
		setOperatorValidationSkipped(restore, backupName, msgOperatorsNotValidatedNoList)
		return ctrl.Result{}, true, nil
	}

	missing, err := findMissingHubOperators(ctx, r.DynamicClient, records)
	if err != nil {
		return operatorValidationError(ctx, restore, "check installed operators", backupName, err)
	}
	if len(missing) == 0 {
		if backupName == "" {
			backupName = unresolvedBackupNamePlaceholder
		}
		msg := fmt.Sprintf("operator validation passed (%d operators checked)", len(records))
		setOperatorValidationState(restore, v1beta1.OperatorValidationPassed, backupName, msg, nil)
		restore.Status.LastMessage = msg
		appendRestoreStatusMessage(restore, msg)
		return ctrl.Result{}, true, nil
	}

	msg := "required operators missing on this cluster: " + strings.Join(missing, "; ")
	failOperatorValidation(restore, backupName, msg, missing)
	return operatorValidationFailureResult(), false, nil
}

func failOperatorValidation(restore *v1beta1.Restore, backupName, msg string, missing []string) {
	setOperatorValidationState(restore, v1beta1.OperatorValidationFailed, backupName, msg, missing)
	restore.Status.LastMessage = msg
	appendRestoreStatusMessage(restore, msg)
	// Match updateRestoreStatus's sync-mode phase selection: a valid sync restore uses
	// EnabledError even before its first successful restore, since sync restores are
	// never meant to land on the terminal Error phase.
	if isValidSync, _ := isValidSyncOptions(restore); isValidSync || restore.IsPhaseEnabled() {
		restore.Status.Phase = v1beta1.RestorePhaseEnabledError
	} else {
		restore.Status.Phase = v1beta1.RestorePhaseError
	}
}

func operatorValidationFailureResult() ctrl.Result {
	return ctrl.Result{RequeueAfter: failureInterval}
}

func findMissingHubOperators(
	ctx context.Context,
	dyn dynamic.Interface,
	records []hubOperatorRecord,
) ([]string, error) {
	missing := make([]string, 0)
	for i := range records {
		rec := records[i]
		id := fmt.Sprintf("%s (namespace %s)", rec.Package, rec.Namespace)
		csvOK, csvErr := csvSucceededInNamespace(ctx, dyn, rec.Namespace, rec.CSV, rec.Package)
		if csvErr != nil {
			return nil, csvErr
		}
		if !csvOK {
			missing = append(missing, id+": CSV not Succeeded")
			continue
		}
		for j := range rec.CRDs {
			ok, crdErr := crdEstablished(ctx, dyn, rec.CRDs[j])
			if crdErr != nil {
				return nil, crdErr
			}
			if !ok {
				missing = append(missing, id+": CRD "+rec.CRDs[j]+" not established")
				break
			}
		}
	}
	return missing, nil
}

// olmPackageNamespaceLabelSuffix mirrors OLM's own normalization when it writes the
// "operators.coreos.com/<package>.<namespace>" label on a CSV: a Kubernetes label name
// segment is capped at 63 characters, so OLM truncates <package>.<namespace> to fit and
// trims any trailing ".", "_", "-" left dangling by the cut.
func olmPackageNamespaceLabelSuffix(pkg, namespace string) string {
	const maxLabelSegmentLen = 63
	suffix := pkg + "." + namespace
	if len(suffix) > maxLabelSegmentLen {
		suffix = suffix[:maxLabelSegmentLen]
	}
	return strings.TrimRight(suffix, "._-")
}

func csvSucceededInNamespace(
	ctx context.Context,
	dyn dynamic.Interface,
	namespace, csvName, pkg string,
) (bool, error) {
	if csvName != "" {
		csv, err := dyn.Resource(csvGVR).Namespace(namespace).Get(ctx, csvName, metav1.GetOptions{})
		if err == nil {
			if phase, _, _ := unstructured.NestedString(csv.Object, "status", "phase"); phase == "Succeeded" {
				return true, nil
			}
			// Fall through to the package-label search below instead of returning false
			// here: during an OLM upgrade the backed-up CSV name can still exist but sit in
			// "Replacing" until OLM deletes it, while its replacement (a different CSV
			// name, already Succeeded) is what's actually running the operator.
		} else if !k8serr.IsNotFound(err) {
			return false, err
		}
	}
	// AllNamespaces installs may copy the CSV to openshift-operators under the same
	// name but a CSV's own name follows no fixed convention relative to its package
	// name (e.g. package redhat-oadp-operator ships CSV oadp-operator.vX.Y.Z), so a
	// name-based guess is unreliable. OLM labels every CSV with
	// "operators.coreos.com/<package>.<namespace>" for each namespace it operates
	// in, which is the authoritative package identity to match on instead.
	list, err := dyn.Resource(csvGVR).Namespace(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("operators.coreos.com/%s", olmPackageNamespaceLabelSuffix(pkg, namespace)),
	})
	if err != nil {
		return false, err
	}
	for i := range list.Items {
		phase, _, _ := unstructured.NestedString(list.Items[i].Object, "status", "phase")
		if phase == "Succeeded" {
			return true, nil
		}
	}
	return false, nil
}

func crdEstablished(ctx context.Context, dyn dynamic.Interface, crdName string) (bool, error) {
	if dyn == nil {
		return false, fmt.Errorf("dynamic client is required")
	}
	crd, err := dyn.Resource(crdGVR).Get(ctx, crdName, metav1.GetOptions{})
	if err != nil {
		if k8serr.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	// A newly created CRD can exist before status.conditions is populated; treat
	// that the same as "not yet Established" rather than assuming success.
	conditions, _, _ := unstructured.NestedSlice(crd.Object, "status", "conditions")
	for i := range conditions {
		cond, ok := conditions[i].(map[string]interface{})
		if !ok {
			continue
		}
		ctype, _, _ := unstructured.NestedString(cond, "type")
		cstatus, _, _ := unstructured.NestedString(cond, "status")
		if ctype == "Established" && cstatus == "True" {
			return true, nil
		}
	}
	return false, nil
}
