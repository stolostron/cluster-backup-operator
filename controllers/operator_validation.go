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
	"strings"

	v1beta1 "github.com/stolostron/cluster-backup-operator/api/v1beta1"
	veleroapi "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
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
		logger.Error(err, "unable to list OLM subscriptions for operator inventory; keeping prior ConfigMap if any")
		return nil // fail open on backup — do not block schedules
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
		// updateRequiredOperatorsConfigMap fails open and keeps it.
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
			// publish as complete, so fail open and keep the prior ConfigMap.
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
	return strings.Contains(err.Error(), "no matches for kind") ||
		strings.Contains(err.Error(), "the server could not find the requested resource")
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
	// installedCSV is the version actually running; currentCSV is the newest version
	// known to the channel and can be a pending upgrade that isn't installed yet.
	csvName, _, _ := unstructured.NestedString(sub.Object, "status", "installedCSV")
	if csvName == "" {
		csvName, _, _ = unstructured.NestedString(sub.Object, "status", "currentCSV")
	}
	if csvName == "" {
		return hubOperatorRecord{}, false, nil
	}

	ns := sub.GetNamespace()
	csv, err := dyn.Resource(csvGVR).Namespace(ns).Get(ctx, csvName, metav1.GetOptions{})
	if err != nil {
		if k8serr.IsNotFound(err) {
			return hubOperatorRecord{}, false, nil
		}
		return hubOperatorRecord{}, false, err
	}
	phase, _, _ := unstructured.NestedString(csv.Object, "status", "phase")
	if phase != "" && phase != "Succeeded" {
		return hubOperatorRecord{}, false, nil
	}

	crds := csvOwnedCRDNames(csv)
	return hubOperatorRecord{
		Package:   pkg,
		Namespace: ns,
		Channel:   channel,
		CSV:       csvName,
		CRDs:      crds,
	}, true, nil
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
	raw := cm.Data["operators"]
	if strings.TrimSpace(raw) == "" || raw == "[]" || raw == "null" {
		return []hubOperatorRecord{}, schema, nil
	}
	var records []hubOperatorRecord
	if err := yaml.Unmarshal([]byte(raw), &records); err != nil {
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
// validating its operators.
func operatorValidationBackupMismatch(
	restore *v1beta1.Restore,
	veleroRestoresToCreate map[ResourceType]*veleroapi.Restore,
) bool {
	st := restore.Status.OperatorValidation
	if st == nil || st.BackupName == "" ||
		(st.State != v1beta1.OperatorValidationPassed && st.State != v1beta1.OperatorValidationSkipped) {
		return false
	}
	for _, key := range []ResourceType{Credentials, CredentialsActive} {
		if vr := veleroRestoresToCreate[key]; vr != nil && vr.Spec.BackupName != st.BackupName {
			return true
		}
	}
	return false
}

// operatorValidationShouldRun reports whether operator validation must run (or
// re-run) this reconcile. A Passed/Skipped outcome normally ends validation for
// good, but sync-mode restores keep ingesting new credentials backups
// indefinitely (see initVeleroRestores), so they must keep re-checking against
// whichever backup is current — otherwise an operator that goes missing after
// the first pass would never be caught again. A stale Bypassed status is also
// re-evaluated once spec.ignoreOpValidation is unset again.
func operatorValidationShouldRun(restore *v1beta1.Restore) bool {
	if restore.Spec.IgnoreOpValidation {
		return false
	}
	st := restore.Status.OperatorValidation
	if st == nil {
		return true
	}
	if st.State == v1beta1.OperatorValidationPassed || st.State == v1beta1.OperatorValidationSkipped {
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

	credBackup := latestBackupStr
	if restore.Spec.VeleroCredentialsBackupName != nil {
		credBackup = strings.TrimSpace(strings.ToLower(*restore.Spec.VeleroCredentialsBackupName))
	}

	if credBackup != skipRestoreStr {
		// Sync-mode restores keep ingesting new credentials backups indefinitely
		// (see initVeleroRestores), so always resolve validation through the probe
		// path — it is the only place that knows which concrete backup is
		// current — instead of trusting whatever ConfigMap happens to already be
		// on the cluster, which could be stale once a newer backup has landed.
		if isValidSync, _ := isValidSyncOptions(restore); isValidSync {
			return r.reconcileOperatorListProbe(ctx, restore, credBackup)
		}
		// An explicit, non-latest credentials backup must be validated against that
		// backup's own inventory, not whatever required-operators ConfigMap happens to
		// be on the cluster: the ConfigMap carries no record of which backup produced
		// it, so it could belong to a different backup (e.g. a live inventory refreshed
		// by BackupSchedule's own reconcile, or a probe run for a different restore).
		if credBackup != latestBackupStr {
			return r.reconcileOperatorListProbe(ctx, restore, credBackup)
		}
	}

	cm := &corev1.ConfigMap{}
	cmErr := r.Get(ctx, types.NamespacedName{
		Name:      v1beta1.HubRequiredOperatorsConfigMapName,
		Namespace: restore.Namespace,
	}, cm)

	if credBackup == skipRestoreStr {
		if cmErr == nil {
			return r.validateOperatorsFromConfigMap(ctx, restore, existingOperatorValidationBackupName(restore), cm)
		}
		if k8serr.IsNotFound(cmErr) {
			setOperatorValidationSkipped(
				restore, existingOperatorValidationBackupName(restore), msgOperatorsNotValidatedCredsSkipped,
			)
			return ctrl.Result{}, true, nil
		}
		return operatorValidationError(
			ctx, restore, actionReadRequiredOperatorsConfigMap, existingOperatorValidationBackupName(restore), cmErr,
		)
	}

	if cmErr == nil {
		return r.validateOperatorsFromConfigMap(ctx, restore, existingOperatorValidationBackupName(restore), cm)
	}
	if !k8serr.IsNotFound(cmErr) {
		return operatorValidationError(
			ctx, restore, actionReadRequiredOperatorsConfigMap, existingOperatorValidationBackupName(restore), cmErr,
		)
	}

	// ConfigMap not on cluster — run probe Velero restore from credentials backup.
	return r.reconcileOperatorListProbe(ctx, restore, credBackup)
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
		restoreName = restoreName[:maxPrefixLen]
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
		updateRestoreStatus(log.FromContext(ctx), v1beta1.RestorePhaseError,
			fmt.Sprintf("cannot resolve credentials backup for operator validation: %v", err), restore)
		return ctrl.Result{RequeueAfter: failureInterval}, false, nil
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
	restore.Status.VeleroOperatorListRestoreName = probeName

	var existing veleroapi.Restore
	getErr := r.Get(ctx, types.NamespacedName{Name: probeName, Namespace: restore.Namespace}, &existing)
	if getErr != nil && !k8serr.IsNotFound(getErr) {
		return operatorValidationError(ctx, restore, "read the operator-list probe restore", credName, getErr)
	}
	if k8serr.IsNotFound(getErr) {
		return r.createNewOperatorListProbe(ctx, restore, probeName, credName)
	}

	return r.resolveOperatorListProbePhase(ctx, restore, &existing, probeName, credName)
}

// createNewOperatorListProbe starts a fresh probe restore for a credentials backup
// that hasn't been validated before (a different credName always means a new probe
// name - see getValidKsRestoreName). Any inventory ConfigMap left by a previous
// backup's probe is cleared first: ExistingResourcePolicy=Update only updates
// resources present in the new backup, so if this backup has no inventory
// ConfigMap, a stale one would otherwise survive and be validated as if current.
func (r *RestoreReconciler) createNewOperatorListProbe(
	ctx context.Context,
	restore *v1beta1.Restore,
	probeName, credName string,
) (ctrl.Result, bool, error) {
	staleCM := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name:      v1beta1.HubRequiredOperatorsConfigMapName,
		Namespace: restore.Namespace,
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
		setOperatorValidationState(restore, v1beta1.OperatorValidationFailed, credName, msg, nil)
		updateRestoreStatus(log.FromContext(ctx), v1beta1.RestorePhaseError, msg, restore)
		return ctrl.Result{RequeueAfter: failureInterval}, false, nil
	case veleroapi.RestorePhaseCompleted, veleroapi.RestorePhasePartiallyFailed:
		cm := &corev1.ConfigMap{}
		if err := r.Get(ctx, types.NamespacedName{
			Name:      v1beta1.HubRequiredOperatorsConfigMapName,
			Namespace: restore.Namespace,
		}, cm); err != nil {
			if k8serr.IsNotFound(err) {
				setOperatorValidationSkipped(restore, credName, msgOperatorsNotValidatedNoList)
				return ctrl.Result{}, true, nil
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
	if err := ctrl.SetControllerReference(restore, veleroRestore, r.Scheme); err != nil {
		return err
	}
	return r.Create(ctx, veleroRestore)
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
			backupName = "n/a"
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
	if restore.IsPhaseEnabled() {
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
			phase, _, _ := unstructured.NestedString(csv.Object, "status", "phase")
			return phase == "Succeeded", nil
		}
		if !k8serr.IsNotFound(err) {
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
