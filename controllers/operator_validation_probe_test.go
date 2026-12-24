/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package controllers

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	v1beta1 "github.com/stolostron/cluster-backup-operator/api/v1beta1"
	veleroapi "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// fakeKubeClientFromObjects builds the direct-API kubernetes.Interface RestoreReconciler
// uses to read the operator-list ConfigMap (see resolveOperatorListProbePhase), seeded
// with any ConfigMaps among the given objects so tests stay in sync with the
// controller-runtime fake Client built from the same objects.
func fakeKubeClientFromObjects(objects ...client.Object) kubernetes.Interface {
	var configMaps []runtime.Object
	for _, obj := range objects {
		if cm, ok := obj.(*corev1.ConfigMap); ok {
			configMaps = append(configMaps, cm)
		}
	}
	return k8sfake.NewSimpleClientset(configMaps...)
}

func newSyncReconciler(t *testing.T, objects ...client.Object) *RestoreReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1beta1.AddToScheme(scheme)
	_ = veleroapi.AddToScheme(scheme)
	return &RestoreReconciler{
		Client:     fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(),
		KubeClient: fakeKubeClientFromObjects(objects...),
		Scheme:     scheme,
	}
}

func completedCredentialsBackup(name string, start time.Time) *veleroapi.Backup {
	return createBackup(name, "backup-ns").
		phase(veleroapi.BackupPhaseCompleted).
		startTimestamp(metav1.NewTime(start)).
		object
}

func Test_reconcileOperatorListProbe_shortCircuitsOnSameBackup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	credName := "acm-credentials-schedule-20260101000000"
	backup := completedCredentialsBackup(credName, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

	restore := &v1beta1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"},
		Status: v1beta1.RestoreStatus{
			OperatorValidation: &v1beta1.OperatorValidationStatus{
				State:      v1beta1.OperatorValidationPassed,
				BackupName: credName,
			},
		},
	}
	r := newSyncReconciler(t, restore, backup)

	_, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
	if err != nil || !proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationPassed {
		t.Fatalf("state changed unexpectedly: %+v", restore.Status.OperatorValidation)
	}

	veleroRestores := &veleroapi.RestoreList{}
	if err := r.List(ctx, veleroRestores, client.InNamespace("backup-ns")); err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(veleroRestores.Items) != 0 {
		t.Fatalf("expected no probe restore created, got %+v", veleroRestores.Items)
	}
}

func Test_reconcileOperatorListProbe_newBackupCreatesProbe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	newCredName := "acm-credentials-schedule-20260102000000"
	backup := completedCredentialsBackup(newCredName, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))

	restore := &v1beta1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"},
		Status: v1beta1.RestoreStatus{
			OperatorValidation: &v1beta1.OperatorValidationStatus{
				State:      v1beta1.OperatorValidationPassed,
				BackupName: "acm-credentials-schedule-20260101000000",
			},
		},
	}
	r := newSyncReconciler(t, restore, backup)

	res, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
	if err != nil || proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if res.RequeueAfter != pvcWaitInterval {
		t.Fatalf("requeue=%v", res.RequeueAfter)
	}
	if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationPending {
		t.Fatalf("state=%+v", restore.Status.OperatorValidation)
	}
	if restore.Status.OperatorValidation.BackupName != newCredName {
		t.Fatalf("backupName=%s, want %s", restore.Status.OperatorValidation.BackupName, newCredName)
	}

	veleroRestores := &veleroapi.RestoreList{}
	if err := r.List(ctx, veleroRestores, client.InNamespace("backup-ns")); err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(veleroRestores.Items) != 1 {
		t.Fatalf("expected exactly one probe restore, got %+v", veleroRestores.Items)
	}
	if veleroRestores.Items[0].Spec.BackupName != newCredName {
		t.Fatalf("probe backupName=%s, want %s", veleroRestores.Items[0].Spec.BackupName, newCredName)
	}
}

// Test_reconcileOperatorListProbe_newBackupClearsStaleConfigMap guards against
// validating a previous backup's leftover inventory ConfigMap as if it belonged
// to the new backup: ExistingResourcePolicy=Update only touches resources present
// in the new backup, so if the new backup carries no inventory ConfigMap, a stale
// one from an earlier probe would otherwise survive untouched.
func Test_reconcileOperatorListProbe_newBackupClearsStaleConfigMap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	newCredName := "acm-credentials-schedule-20260102000000"
	backup := completedCredentialsBackup(newCredName, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))

	staleCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      v1beta1.HubRequiredOperatorsConfigMapName,
			Namespace: "backup-ns",
		},
		Data: map[string]string{"schemaVersion": "1", "operators": "[]"},
	}

	restore := &v1beta1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"},
		Status: v1beta1.RestoreStatus{
			OperatorValidation: &v1beta1.OperatorValidationStatus{
				State:      v1beta1.OperatorValidationPassed,
				BackupName: "acm-credentials-schedule-20260101000000",
			},
		},
	}
	r := newSyncReconciler(t, restore, backup, staleCM)

	if _, _, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr); err != nil {
		t.Fatalf("err=%v", err)
	}

	cm := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{
		Name: v1beta1.HubRequiredOperatorsConfigMapName, Namespace: "backup-ns",
	}, cm)
	if !k8serrors.IsNotFound(err) {
		t.Fatalf("expected the stale ConfigMap to be deleted, got err=%v", err)
	}
}

// Test_reconcileOperatorListProbe_newBackupDeletesSupersededProbe guards against a
// still-outstanding probe for an earlier backup restoring the inventory ConfigMap after
// this probe's own clear, which would make a later reconcile validate the new backup
// against the earlier backup's operators (or a false Skipped/Passed) instead of its own.
func Test_reconcileOperatorListProbe_newBackupDeletesSupersededProbe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	oldCredName := "acm-credentials-schedule-20260101000000"
	newCredName := "acm-credentials-schedule-20260102000000"
	backup := completedCredentialsBackup(newCredName, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))
	oldProbeName := operatorListProbeName("r1", oldCredName)

	oldProbe := &veleroapi.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: oldProbeName, Namespace: "backup-ns"},
		Status:     veleroapi.RestoreStatus{Phase: veleroapi.RestorePhaseInProgress},
	}
	restore := &v1beta1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"},
		Status: v1beta1.RestoreStatus{
			VeleroOperatorListRestoreName: oldProbeName,
			OperatorValidation: &v1beta1.OperatorValidationStatus{
				State:      v1beta1.OperatorValidationRestoringList,
				BackupName: oldCredName,
			},
		},
	}
	r := newSyncReconciler(t, restore, backup, oldProbe)

	if _, _, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr); err != nil {
		t.Fatalf("err=%v", err)
	}

	err := r.Get(ctx, types.NamespacedName{Name: oldProbeName, Namespace: "backup-ns"}, &veleroapi.Restore{})
	if !k8serrors.IsNotFound(err) {
		t.Fatalf("expected the superseded probe %s to be deleted, got err=%v", oldProbeName, err)
	}
}

// Test_reconcileOperatorListProbe_supersededProbeNameSurvivesDeleteFailure guards
// against losing track of a superseded probe that still needs cleanup: if deleting it
// fails, VeleroOperatorListRestoreName must still name it, not the new probe, or the
// next reconcile would think there's nothing left to delete and the superseded probe
// could outlive this backup's clear/create cycle.
func Test_reconcileOperatorListProbe_supersededProbeNameSurvivesDeleteFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	oldCredName := "acm-credentials-schedule-20260101000000"
	newCredName := "acm-credentials-schedule-20260102000000"
	backup := completedCredentialsBackup(newCredName, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))
	oldProbeName := operatorListProbeName("r1", oldCredName)

	oldProbe := &veleroapi.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: oldProbeName, Namespace: "backup-ns"},
		Status:     veleroapi.RestoreStatus{Phase: veleroapi.RestorePhaseInProgress},
	}
	restore := &v1beta1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"},
		Status: v1beta1.RestoreStatus{
			VeleroOperatorListRestoreName: oldProbeName,
			OperatorValidation: &v1beta1.OperatorValidationStatus{
				State:      v1beta1.OperatorValidationRestoringList,
				BackupName: oldCredName,
			},
		},
	}
	deleteErr := errors.New("etcd unavailable")
	r := newInterceptedSyncReconciler(t, interceptor.Funcs{
		Delete: func(
			ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption,
		) error {
			if vr, ok := obj.(*veleroapi.Restore); ok && vr.Name == oldProbeName {
				return deleteErr
			}
			return c.Delete(ctx, obj, opts...)
		},
	}, restore, backup, oldProbe)

	if _, _, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr); err != nil {
		t.Fatalf("err=%v", err)
	}
	if restore.Status.VeleroOperatorListRestoreName != oldProbeName {
		t.Fatalf("expected VeleroOperatorListRestoreName to still name the undeleted superseded probe, got %s",
			restore.Status.VeleroOperatorListRestoreName)
	}
}

// probePhaseFixture returns the shared credentials backup / probe name / restore
// builder used by the reconcileOperatorListProbe phase-transition tests below.
// testRestoreUID is the fixed UID probePhaseFixture gives its Restore, so probe fixtures
// built with probeOwnerRefs() pass reconcileOperatorListProbe's controller-ownership check.
const testRestoreUID = types.UID("test-restore-uid")

func probePhaseFixture() (
	backup *veleroapi.Backup,
	probeName string,
	newRestore func() *v1beta1.Restore,
) {
	credName := "acm-credentials-schedule-20260101000000"
	backup = completedCredentialsBackup(credName, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	probeName = operatorListProbeName("r1", credName)
	newRestore = func() *v1beta1.Restore {
		return &v1beta1.Restore{
			ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns", UID: testRestoreUID},
		}
	}
	return backup, probeName, newRestore
}

// probeOwnerRefs marks a probe fixture as controlled by the "r1" Restore
// probePhaseFixture/newRestore builds, so reconcileOperatorListProbe's ownership check
// (added to guard against a probe name collision between two Restores) accepts it as this
// Restore's own probe.
func probeOwnerRefs() []metav1.OwnerReference {
	controller := true
	return []metav1.OwnerReference{{
		APIVersion: v1beta1.GroupVersion.String(),
		Kind:       "Restore",
		Name:       "r1",
		UID:        testRestoreUID,
		Controller: &controller,
	}}
}

func Test_reconcileOperatorListProbe_phaseTransitions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	backup, probeName, newRestore := probePhaseFixture()

	t.Run("New/InProgress keeps waiting", func(t *testing.T) {
		probe := &veleroapi.Restore{
			ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns", OwnerReferences: probeOwnerRefs()},
			Status:     veleroapi.RestoreStatus{Phase: veleroapi.RestorePhaseInProgress},
		}
		restore := newRestore()
		r := newSyncReconciler(t, restore, backup, probe)

		res, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
		if err != nil || proceed {
			t.Fatalf("proceed=%v err=%v", proceed, err)
		}
		if res.RequeueAfter != pvcWaitInterval {
			t.Fatalf("requeue=%v", res.RequeueAfter)
		}
		if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationRestoringList {
			t.Fatalf("state=%+v", restore.Status.OperatorValidation)
		}
	})

	t.Run("Failed sets Error and requeues", func(t *testing.T) {
		probe := &veleroapi.Restore{
			ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns", OwnerReferences: probeOwnerRefs()},
			Status:     veleroapi.RestoreStatus{Phase: veleroapi.RestorePhaseFailed},
		}
		restore := newRestore()
		r := newSyncReconciler(t, restore, backup, probe)

		res, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
		if err != nil || proceed {
			t.Fatalf("proceed=%v err=%v", proceed, err)
		}
		if res.RequeueAfter != failureInterval {
			t.Fatalf("requeue=%v", res.RequeueAfter)
		}
		if restore.Status.Phase != v1beta1.RestorePhaseError {
			t.Fatalf("phase=%s", restore.Status.Phase)
		}
		opVal := restore.Status.OperatorValidation
		if opVal == nil || opVal.State != v1beta1.OperatorValidationFailed ||
			opVal.BackupName != "acm-credentials-schedule-20260101000000" {
			t.Fatalf("expected a Failed operator validation status against the probed backup, got %+v", opVal)
		}

		// The failed probe itself must be deleted so the next reconcile (after
		// failureInterval) retries with a fresh probe instead of finding this same
		// terminal Restore forever - otherwise fixing the underlying cause (e.g. an
		// RBAC gap) would never let validation resume.
		err = r.Get(ctx, types.NamespacedName{Name: probeName, Namespace: "backup-ns"}, &veleroapi.Restore{})
		if !k8serrors.IsNotFound(err) {
			t.Fatalf("expected the failed probe %s to be deleted, got err=%v", probeName, err)
		}
	})

}

// Test_reconcileOperatorListProbe_failedProbeBackoff is split out from
// Test_reconcileOperatorListProbe_phaseTransitions to stay under the funlen limit.
//
// The probe is owned by this ACM Restore with no Owns() predicates, so deleting it
// queues an immediate reconcile. Deleting a just-failed probe right away would skip
// failureInterval entirely and retry in a tight loop while the underlying cause is
// still broken - the delete (and so the retry) must wait out the remaining backoff.
func Test_reconcileOperatorListProbe_failedProbeBackoff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	backup, probeName, newRestore := probePhaseFixture()

	now := metav1.Now()
	probe := &veleroapi.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns", OwnerReferences: probeOwnerRefs()},
		Status: veleroapi.RestoreStatus{
			Phase:               veleroapi.RestorePhaseFailed,
			CompletionTimestamp: &now,
		},
	}
	restore := newRestore()
	r := newSyncReconciler(t, restore, backup, probe)

	res, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
	if err != nil || proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > failureInterval {
		t.Fatalf("expected a bounded requeue within the backoff, got %v", res.RequeueAfter)
	}

	if getErr := r.Get(
		ctx, types.NamespacedName{Name: probeName, Namespace: "backup-ns"}, &veleroapi.Restore{},
	); getErr != nil {
		t.Fatalf("expected the failed probe to still exist during the backoff, got err=%v", getErr)
	}
}

// Test_reconcileOperatorListProbe_failedValidationProbeBackoff guards against the same
// tight create/fail/delete loop as Test_reconcileOperatorListProbe_failedProbeBackoff, but
// for FailedValidation: Velero leaves CompletionTimestamp unset for that phase (it only
// sets it for Failed/PartiallyFailed/Completed), so the backoff must fall back to
// CreationTimestamp instead of treating a nil CompletionTimestamp as "safe to delete now".
func Test_reconcileOperatorListProbe_failedValidationProbeBackoff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	backup, probeName, newRestore := probePhaseFixture()

	probe := &veleroapi.Restore{
		ObjectMeta: metav1.ObjectMeta{
			Name:              probeName,
			Namespace:         "backup-ns",
			CreationTimestamp: metav1.Now(),
			OwnerReferences:   probeOwnerRefs(),
		},
		Status: veleroapi.RestoreStatus{Phase: veleroapi.RestorePhaseFailedValidation},
	}
	restore := newRestore()
	r := newSyncReconciler(t, restore, backup, probe)

	res, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
	if err != nil || proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	// Strictly less than failureInterval: an ownership-rejection (a different code path)
	// also returns exactly failureInterval, so a <= check here couldn't tell the backoff
	// path apart from the probe fixture silently losing its OwnerReferences again.
	if res.RequeueAfter <= 0 || res.RequeueAfter >= failureInterval {
		t.Fatalf("expected a bounded requeue strictly within the backoff, got %v", res.RequeueAfter)
	}

	if getErr := r.Get(
		ctx, types.NamespacedName{Name: probeName, Namespace: "backup-ns"}, &veleroapi.Restore{},
	); getErr != nil {
		t.Fatalf("expected the failed probe to still exist during the backoff, got err=%v", getErr)
	}
}

// Test_reconcileOperatorListProbe_phaseTransitions_completed is split out from
// Test_reconcileOperatorListProbe_phaseTransitions to stay under the funlen limit.
func Test_reconcileOperatorListProbe_phaseTransitions_completed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	backup, probeName, newRestore := probePhaseFixture()

	t.Run("PartiallyFailed with a valid ConfigMap validates", func(t *testing.T) {
		probe := &veleroapi.Restore{
			ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns", OwnerReferences: probeOwnerRefs()},
			Status:     veleroapi.RestoreStatus{Phase: veleroapi.RestorePhasePartiallyFailed},
		}
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta1.HubRequiredOperatorsConfigMapName, Namespace: "backup-ns"},
			Data:       map[string]string{"schemaVersion": operatorInventorySchemaVersion, "operators": "[]"},
		}
		restore := newRestore()
		r := newSyncReconciler(t, restore, backup, probe, cm)

		_, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
		if err != nil || !proceed {
			t.Fatalf("proceed=%v err=%v", proceed, err)
		}
		if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationSkipped {
			t.Fatalf("state=%+v", restore.Status.OperatorValidation)
		}
	})
}

// Test_reconcileOperatorListProbe_missingConfigMap covers the two probe phases that can
// observe a missing required-operators ConfigMap, which must not be treated the same way:
// Completed means the list was never backed up (safe to Skip), while PartiallyFailed means
// Velero hit an item-level error restoring the probe, so the absence can't be trusted.
func Test_reconcileOperatorListProbe_missingConfigMap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("Completed with no ConfigMap skips", func(t *testing.T) {
		backup, probeName, newRestore := probePhaseFixture()
		probe := &veleroapi.Restore{
			ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns", OwnerReferences: probeOwnerRefs()},
			Status:     veleroapi.RestoreStatus{Phase: veleroapi.RestorePhaseCompleted},
		}
		restore := newRestore()
		r := newSyncReconciler(t, restore, backup, probe)

		_, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
		if err != nil || !proceed {
			t.Fatalf("proceed=%v err=%v", proceed, err)
		}
		if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationSkipped {
			t.Fatalf("state=%+v", restore.Status.OperatorValidation)
		}
	})

	t.Run("PartiallyFailed with no ConfigMap retries via the bounded recreate path, not a Skip", func(t *testing.T) {
		backup, probeName, newRestore := probePhaseFixture()
		probe := &veleroapi.Restore{
			ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns", OwnerReferences: probeOwnerRefs()},
			Status:     veleroapi.RestoreStatus{Phase: veleroapi.RestorePhasePartiallyFailed},
		}
		restore := newRestore()
		r := newSyncReconciler(t, restore, backup, probe)

		res, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
		if err != nil || proceed {
			t.Fatalf("proceed=%v err=%v", proceed, err)
		}
		if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationFailed {
			t.Fatalf("expected a Failed operator validation status, got %+v", restore.Status.OperatorValidation)
		}
		if res.RequeueAfter != failureInterval {
			t.Fatalf("expected the same bounded requeue as a Failed/FailedValidation probe, got %v", res.RequeueAfter)
		}
		// No CreationTimestamp/CompletionTimestamp set (zero value), so the backoff
		// treats the probe as already past the wait and deletes it immediately: once
		// deleted, the next reconcile creates a fresh probe for the same credName instead
		// of being stuck re-reading the same terminal probe forever.
		getErr := r.Get(ctx, types.NamespacedName{Name: probeName, Namespace: "backup-ns"}, &veleroapi.Restore{})
		if !k8serrors.IsNotFound(getErr) {
			t.Fatalf("expected the partially-failed probe to be deleted so a fresh one can be created, got err=%v", getErr)
		}
	})
}

// Test_reconcileOperatorListProbe_completedSkipShortCircuits is split out from
// Test_reconcileOperatorListProbe_phaseTransitions_completed to stay under the funlen limit.
func Test_reconcileOperatorListProbe_completedSkipShortCircuits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	backup, probeName, newRestore := probePhaseFixture()

	probe := &veleroapi.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns", OwnerReferences: probeOwnerRefs()},
		Status:     veleroapi.RestoreStatus{Phase: veleroapi.RestorePhaseCompleted},
	}
	restore := newRestore()
	r := newSyncReconciler(t, restore, backup, probe)

	_, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
	if err != nil || !proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationSkipped {
		t.Fatalf("state=%+v", restore.Status.OperatorValidation)
	}
	if restore.Status.OperatorValidation.BackupName != "acm-credentials-schedule-20260101000000" {
		t.Fatalf("expected the resolved backup name to be recorded on skip, got %+v", restore.Status.OperatorValidation)
	}

	// A later reconcile against the same backup must short-circuit instead of
	// re-probing, which requires reconcileOperatorListProbe's same-backup check to see
	// this BackupName. Proven here by failing any further Restore Get: the short-circuit
	// returns before reconcileOperatorListProbe ever fetches the probe restore again, so
	// a non-short-circuited call would hit this error.
	noMoreProbeGets := newInterceptedSyncReconciler(t, interceptor.Funcs{
		Get: func(
			ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
		) error {
			if _, ok := obj.(*veleroapi.Restore); ok {
				return errors.New("unexpected Restore Get: the same-backup short-circuit should have skipped it")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}, restore, backup)

	res, proceed, err := noMoreProbeGets.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
	if err != nil || !proceed || res.RequeueAfter != 0 {
		t.Fatalf("expected an already-skipped same backup to short-circuit, got proceed=%v err=%v res=%+v",
			proceed, err, res)
	}
}

// Test_reconcileOperatorListProbe_completedPassRecordsBackupName is split out from
// Test_reconcileOperatorListProbe_phaseTransitions_completed to stay under the funlen limit.
func Test_reconcileOperatorListProbe_completedPassRecordsBackupName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	backup, probeName, newRestore := probePhaseFixture()

	probe := &veleroapi.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns", OwnerReferences: probeOwnerRefs()},
		Status:     veleroapi.RestoreStatus{Phase: veleroapi.RestorePhaseCompleted},
	}
	crdName := "postgresclusters.postgres-operator.crunchydata.com"
	cm := operatorInventoryConfigMap(`- package: crunchy-postgres
  namespace: backup-ns
  csv: crunchy.v1
  crds:
    - ` + crdName)
	cm.Name = v1beta1.HubRequiredOperatorsConfigMapName
	cm.Namespace = "backup-ns"
	csv := newOLMCSV("crunchy.v1", "backup-ns", crdName)
	crd := newEstablishedCRD(crdName)
	restore := newRestore()
	r := newSyncReconciler(t, restore, backup, probe, cm)
	r.DynamicClient = newOLMDynamicClient(csv, crd)

	_, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
	if err != nil || !proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationPassed ||
		restore.Status.OperatorValidation.BackupName != "acm-credentials-schedule-20260101000000" {
		t.Fatalf("expected a Passed validation recording the probed backup name, got %+v",
			restore.Status.OperatorValidation)
	}
}

func newInterceptedSyncReconciler(t *testing.T, funcs interceptor.Funcs, objects ...client.Object) *RestoreReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1beta1.AddToScheme(scheme)
	_ = veleroapi.AddToScheme(scheme)
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	return &RestoreReconciler{
		Client:     interceptor.NewClient(base, funcs),
		KubeClient: fakeKubeClientFromObjects(objects...),
		Scheme:     scheme,
	}
}

func Test_reconcileOperatorListProbe_listBackupsErrorIsActionable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	restore := &v1beta1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"}}
	listErr := errors.New("etcd unavailable")
	r := newInterceptedSyncReconciler(t, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*veleroapi.BackupList); ok {
				return listErr
			}
			return c.List(ctx, list, opts...)
		},
	}, restore)

	res, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
	if err != nil || proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if res.RequeueAfter != failureInterval {
		t.Fatalf("requeue=%v", res.RequeueAfter)
	}
	if restore.Status.Phase != v1beta1.RestorePhaseError {
		t.Fatalf("phase=%s", restore.Status.Phase)
	}
}

// Test_reconcileOperatorListProbe_credentialsBackupResolutionFailureClearsStalePassed
// guards against a SonarQube-found regression: a credentials-backup resolution failure
// (e.g. every credentials backup has since expired) must record Failed, not leave a
// stale Passed/Skipped status from a backup that's no longer being validated against.
func Test_reconcileOperatorListProbe_credentialsBackupResolutionFailureClearsStalePassed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	restore := &v1beta1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"},
		Status: v1beta1.RestoreStatus{
			OperatorValidation: &v1beta1.OperatorValidationStatus{
				State: v1beta1.OperatorValidationPassed, BackupName: "acm-credentials-schedule-20260101000000",
			},
		},
	}
	// No Velero backups exist at all, so getVeleroBackupName fails to resolve one.
	r := newSyncReconciler(t, restore)

	res, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
	if err != nil || proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if res.RequeueAfter != failureInterval {
		t.Fatalf("requeue=%v", res.RequeueAfter)
	}
	if restore.Status.Phase != v1beta1.RestorePhaseError {
		t.Fatalf("phase=%s", restore.Status.Phase)
	}
	if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationFailed {
		t.Fatalf("expected stale Passed status to be replaced with Failed, got state=%s",
			restore.Status.OperatorValidation.State)
	}
}

func Test_reconcileOperatorListProbe_probeGetErrorIsActionable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	credName := "acm-credentials-schedule-20260101000000"
	backup := completedCredentialsBackup(credName, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	restore := &v1beta1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"}}
	getErr := errors.New("etcd unavailable")
	r := newInterceptedSyncReconciler(t, interceptor.Funcs{
		Get: func(
			ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
		) error {
			if _, ok := obj.(*veleroapi.Restore); ok {
				return getErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}, restore, backup)

	res, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
	if err != nil || proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if res.RequeueAfter != failureInterval {
		t.Fatalf("requeue=%v", res.RequeueAfter)
	}
	if restore.Status.Phase != v1beta1.RestorePhaseError {
		t.Fatalf("phase=%s", restore.Status.Phase)
	}
}

// Test_reconcileOperatorListProbe_rejectsProbeOwnedByAnotherRestore guards against a
// SonarQube-found regression: two Restore names that share operatorListProbeName's
// truncated prefix and resolve the same credName would otherwise produce the same probe
// name, letting the second Restore silently adopt the first Restore's probe result. A
// found probe not controlled by this Restore must fail validation instead.
func Test_reconcileOperatorListProbe_rejectsProbeOwnedByAnotherRestore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	credName := "acm-credentials-schedule-20260101000000"
	backup := completedCredentialsBackup(credName, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	probeName := operatorListProbeName("r1", credName)
	restore := &v1beta1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns", UID: "a-different-uid"},
	}
	// Owned by a different Restore (testRestoreUID), not this one.
	foreignProbe := &veleroapi.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns", OwnerReferences: probeOwnerRefs()},
		Status:     veleroapi.RestoreStatus{Phase: veleroapi.RestorePhaseCompleted},
	}
	r := newSyncReconciler(t, restore, backup, foreignProbe)

	_, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
	if err != nil || proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if restore.Status.Phase != v1beta1.RestorePhaseError {
		t.Fatalf("phase=%s", restore.Status.Phase)
	}
	if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationFailed {
		t.Fatalf("expected Failed when adopting a foreign-owned probe is rejected, got %+v",
			restore.Status.OperatorValidation)
	}
}

// Test_reconcileOperatorListProbe_completedConfigMapReadErrorIsActionable verifies an
// unexpected error reading the just-restored ConfigMap via the direct Kubernetes API
// (KubeClient, not the cached Client - see resolveOperatorListProbePhase) surfaces as a
// clear Error status instead of a silently-retried raw error.
func Test_reconcileOperatorListProbe_completedConfigMapReadErrorIsActionable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	backup, probeName, newRestore := probePhaseFixture()
	probe := &veleroapi.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns", OwnerReferences: probeOwnerRefs()},
		Status:     veleroapi.RestoreStatus{Phase: veleroapi.RestorePhaseCompleted},
	}
	restore := newRestore()
	getErr := errors.New("etcd unavailable")
	r := newSyncReconciler(t, restore, backup, probe)
	kubeClient := r.KubeClient.(*k8sfake.Clientset)
	kubeClient.PrependReactor("get", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, getErr
	})

	res, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
	if err != nil || proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if res.RequeueAfter != failureInterval {
		t.Fatalf("requeue=%v", res.RequeueAfter)
	}
	if restore.Status.Phase != v1beta1.RestorePhaseError {
		t.Fatalf("phase=%s", restore.Status.Phase)
	}
}

func Test_reconcileOperatorListProbe_unknownPhaseKeepsWaiting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	backup, probeName, newRestore := probePhaseFixture()
	probe := &veleroapi.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns", OwnerReferences: probeOwnerRefs()},
		Status:     veleroapi.RestoreStatus{Phase: veleroapi.RestorePhaseFinalizing},
	}
	restore := newRestore()
	r := newSyncReconciler(t, restore, backup, probe)

	res, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
	if err != nil || proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if res.RequeueAfter != pvcWaitInterval {
		t.Fatalf("requeue=%v", res.RequeueAfter)
	}
}

func Test_operatorListProbeName_distinctAfterTruncation(t *testing.T) {
	t.Parallel()
	// A Restore name long enough that getValidKsRestoreName's old scheme (plain
	// concatenation, truncated to 252 chars) would cut off the distinguishing suffix
	// of both credential backup names at an identical point, colliding them.
	longRestoreName := strings.Repeat("r", 230)
	credA := "acm-credentials-schedule-20261207090000"
	credB := "acm-credentials-schedule-20261207100000"

	nameA := operatorListProbeName(longRestoreName, credA)
	nameB := operatorListProbeName(longRestoreName, credB)
	if nameA == nameB {
		t.Fatalf("expected distinct probe names for distinct backups, got %q for both", nameA)
	}
	if len(nameA) > 252 || len(nameB) > 252 {
		t.Fatalf("expected probe names within the Kubernetes name length limit, got %d and %d", len(nameA), len(nameB))
	}

	// Short Restore names must also stay distinct and deterministic across calls.
	first := operatorListProbeName("r1", credA)
	second := operatorListProbeName("r1", credA)
	if first != second {
		t.Fatalf("expected operatorListProbeName to be deterministic for the same inputs, got %q and %q", first, second)
	}
	if operatorListProbeName("r1", credA) == operatorListProbeName("r1", credB) {
		t.Fatal("expected distinct probe names for distinct backups with a short Restore name")
	}
}

// Test_operatorListProbeName_trimsTrailingDotAfterTruncation guards against a
// CodeRabbit-found issue: if byte 225 of a long Restore name is ".", truncating the
// prefix there leaves it ending in "." right before the suffix's leading "-", producing
// a label that starts with "-" and so fails Kubernetes name validation on every probe
// create attempt.
func Test_operatorListProbeName_trimsTrailingDotAfterTruncation(t *testing.T) {
	t.Parallel()

	const maxPrefixLen = 225 // maxNameLen(252) - len(suffix)(27), mirroring operatorListProbeName.
	restoreName := strings.Repeat("a", maxPrefixLen-1) + "." + strings.Repeat("b", 50)

	name := operatorListProbeName(restoreName, "acm-credentials-schedule-20261207090000")
	if len(name) > 252 {
		t.Fatalf("expected a name within the Kubernetes name length limit, got %d", len(name))
	}
	if strings.Contains(name, ".-") {
		t.Fatalf("expected the truncated prefix's trailing dot to be trimmed, got %q", name)
	}
}

func Test_createOperatorListVeleroRestore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	restore := &v1beta1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns", UID: "uid-1"}}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1beta1.AddToScheme(scheme)
	_ = veleroapi.AddToScheme(scheme)
	r := &RestoreReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(restore).Build(),
		Scheme: scheme,
	}

	if err := r.createOperatorListVeleroRestore(ctx, restore, "probe-1", "creds-backup-1"); err != nil {
		t.Fatalf("create: %v", err)
	}

	got := &veleroapi.Restore{}
	if err := r.Get(ctx, client.ObjectKey{Name: "probe-1", Namespace: "backup-ns"}, got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Labels[operatorRestorePhaseLabel] != operatorRestorePhaseValidationValue {
		t.Fatalf("labels=%v", got.Labels)
	}
	if got.Spec.BackupName != "creds-backup-1" {
		t.Fatalf("backupName=%s", got.Spec.BackupName)
	}
	if len(got.Spec.IncludedNamespaces) != 1 || got.Spec.IncludedNamespaces[0] != "backup-ns" {
		t.Fatalf("includedNamespaces=%v", got.Spec.IncludedNamespaces)
	}
	if len(got.Spec.IncludedResources) != 1 || got.Spec.IncludedResources[0] != "configmaps" {
		t.Fatalf("includedResources=%v", got.Spec.IncludedResources)
	}
	if got.Spec.LabelSelector == nil ||
		got.Spec.LabelSelector.MatchLabels[backupCredsClusterLabel] != v1beta1.HubRequiredOperatorsBackupLabelValue {
		t.Fatalf("labelSelector=%+v", got.Spec.LabelSelector)
	}
	if got.Spec.ExistingResourcePolicy != veleroapi.PolicyTypeUpdate {
		t.Fatalf("existingResourcePolicy=%s", got.Spec.ExistingResourcePolicy)
	}
	if got.Spec.RestorePVs == nil || *got.Spec.RestorePVs {
		t.Fatalf("restorePVs=%v", got.Spec.RestorePVs)
	}
	owners := got.GetOwnerReferences()
	if len(owners) != 1 || owners[0].Name != "r1" {
		t.Fatalf("ownerReferences=%+v", owners)
	}
}

// Test_createOperatorListVeleroRestore_propagatesNamespaceMapping verifies the probe's
// Velero Restore carries the same NamespaceMapping as the main restore: without it, a
// restore.Namespace entry would relocate the main restore's inventory ConfigMap while
// leaving the probe to restore its copy unmapped, into the wrong namespace (see
// operatorListTargetNamespace, used to read it back).
func Test_createOperatorListVeleroRestore_propagatesNamespaceMapping(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	restore := &v1beta1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns", UID: "uid-1"},
		Spec:       v1beta1.RestoreSpec{NamespaceMapping: map[string]string{"backup-ns": "mapped-ns"}},
	}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1beta1.AddToScheme(scheme)
	_ = veleroapi.AddToScheme(scheme)
	r := &RestoreReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(restore).Build(),
		Scheme: scheme,
	}

	if err := r.createOperatorListVeleroRestore(ctx, restore, "probe-1", "creds-backup-1"); err != nil {
		t.Fatalf("create: %v", err)
	}

	got := &veleroapi.Restore{}
	if err := r.Get(ctx, client.ObjectKey{Name: "probe-1", Namespace: "backup-ns"}, got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.NamespaceMapping["backup-ns"] != "mapped-ns" {
		t.Fatalf("namespaceMapping=%v, want backup-ns mapped to mapped-ns", got.Spec.NamespaceMapping)
	}
}

// Test_reconcileOperatorListProbe_completedPassWithNamespaceMapping is split out from
// Test_reconcileOperatorListProbe_completedPassRecordsBackupName to stay under the funlen
// limit. It covers a restore that maps its own namespace to a different target: the
// inventory ConfigMap lands in the mapped namespace, and validation must look for it there
// (operatorListTargetNamespace) instead of restore.Namespace.
func Test_reconcileOperatorListProbe_completedPassWithNamespaceMapping(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	backup, probeName, newRestore := probePhaseFixture()

	probe := &veleroapi.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns", OwnerReferences: probeOwnerRefs()},
		Status:     veleroapi.RestoreStatus{Phase: veleroapi.RestorePhaseCompleted},
	}
	crdName := "postgresclusters.postgres-operator.crunchydata.com"
	cm := operatorInventoryConfigMap(`- package: crunchy-postgres
  namespace: backup-ns
  csv: crunchy.v1
  crds:
    - ` + crdName)
	cm.Name = v1beta1.HubRequiredOperatorsConfigMapName
	cm.Namespace = "mapped-ns"
	csv := newOLMCSV("crunchy.v1", "backup-ns", crdName)
	crd := newEstablishedCRD(crdName)
	restore := newRestore()
	restore.Spec.NamespaceMapping = map[string]string{"backup-ns": "mapped-ns"}
	r := newSyncReconciler(t, restore, backup, probe, cm)
	r.DynamicClient = newOLMDynamicClient(csv, crd)

	_, proceed, err := r.reconcileOperatorListProbe(ctx, restore, latestBackupStr)
	if err != nil || !proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationPassed {
		t.Fatalf("expected a Passed validation reading the ConfigMap from the mapped namespace, got %+v",
			restore.Status.OperatorValidation)
	}
}

func Test_reconcileOperatorValidation_syncModeIgnoresStaleClusterConfigMap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	credName := "acm-credentials-schedule-20260101000000"
	backup := completedCredentialsBackup(credName, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

	// A ConfigMap already sits on the cluster (e.g. leftover from an earlier
	// attempt) but is not tied to the backup actually being synced.
	staleCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: v1beta1.HubRequiredOperatorsConfigMapName, Namespace: "backup-ns"},
		Data:       map[string]string{"schemaVersion": operatorInventorySchemaVersion, "operators": "[]"},
	}

	restore := &v1beta1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"},
		Spec:       syncModeRestoreSpec(),
	}
	r := newSyncReconciler(t, restore, backup, staleCM)

	_, proceed, err := r.reconcileOperatorValidation(ctx, restore)
	if err != nil || proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationPending {
		t.Fatalf("expected sync mode to go through the probe path instead of trusting the stale ConfigMap, got %+v",
			restore.Status.OperatorValidation)
	}

	veleroRestores := &veleroapi.RestoreList{}
	if err := r.List(ctx, veleroRestores, client.InNamespace("backup-ns")); err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(veleroRestores.Items) != 1 {
		t.Fatalf("expected a probe restore to be created, got %+v", veleroRestores.Items)
	}
}

// Test_reconcileOperatorValidation_nonSyncLatestIgnoresStaleClusterConfigMap guards
// against a non-sync restore with credentials "latest" trusting whatever
// required-operators ConfigMap happens to already be on the cluster: that ConfigMap
// carries no record of which backup produced it (e.g. after a failback, the old primary
// still has its own live inventory, not the new primary's), so "latest" must resolve to
// the concrete credentials backup and validate it through the probe path like every
// other credBackup value.
func Test_reconcileOperatorValidation_nonSyncLatestIgnoresStaleClusterConfigMap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	credName := "acm-credentials-schedule-20260101000000"
	backup := completedCredentialsBackup(credName, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	latest := latestBackupStr

	staleCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: v1beta1.HubRequiredOperatorsConfigMapName, Namespace: "backup-ns"},
		Data:       map[string]string{"schemaVersion": operatorInventorySchemaVersion, "operators": "[]"},
	}
	restore := &v1beta1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"},
		Spec:       v1beta1.RestoreSpec{VeleroCredentialsBackupName: &latest},
	}
	r := newSyncReconciler(t, restore, backup, staleCM)

	_, proceed, err := r.reconcileOperatorValidation(ctx, restore)
	if err != nil || proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationPending ||
		restore.Status.OperatorValidation.BackupName != credName {
		t.Fatalf("expected latest to resolve and go through the probe path instead of the stale ConfigMap, got %+v",
			restore.Status.OperatorValidation)
	}

	veleroRestores := &veleroapi.RestoreList{}
	if err := r.List(ctx, veleroRestores, client.InNamespace("backup-ns")); err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(veleroRestores.Items) != 1 {
		t.Fatalf("expected a probe restore to be created, got %+v", veleroRestores.Items)
	}
}

// Test_reconcileOperatorValidation_explicitBackupIgnoresStaleConfigMap guards against a
// non-sync restore validating an explicit, non-latest credentials backup against a
// required-operators ConfigMap left on the cluster by something else entirely (e.g. a
// live inventory refreshed by BackupSchedule's own reconcile, or a different restore's
// probe) - the ConfigMap carries no record of which backup produced it.
func Test_reconcileOperatorValidation_explicitBackupIgnoresStaleConfigMap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	credName := "acm-credentials-schedule-20260101000000"
	backup := completedCredentialsBackup(credName, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	// A ConfigMap already on the cluster for an unrelated/live inventory, not this backup.
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: v1beta1.HubRequiredOperatorsConfigMapName, Namespace: "backup-ns"},
		Data:       map[string]string{"schemaVersion": operatorInventorySchemaVersion, "operators": "[]"},
	}
	restore := &v1beta1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"},
		Spec:       v1beta1.RestoreSpec{VeleroCredentialsBackupName: &credName},
	}
	r := newSyncReconciler(t, restore, backup, cm)

	_, proceed, err := r.reconcileOperatorValidation(ctx, restore)
	if err != nil || proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationPending ||
		restore.Status.OperatorValidation.BackupName != credName {
		t.Fatalf("expected an explicit backup to go through the probe path instead of the stale ConfigMap, got %+v",
			restore.Status.OperatorValidation)
	}

	veleroRestores := &veleroapi.RestoreList{}
	if err := r.List(ctx, veleroRestores, client.InNamespace("backup-ns")); err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(veleroRestores.Items) != 1 {
		t.Fatalf("expected a probe restore to be created, got %+v", veleroRestores.Items)
	}
}

// Test_reconcileOperatorValidation_configMapReadErrorsAreActionable verifies
// an unexpected ConfigMap read error (e.g. RBAC drift) surfaces as a clear
// Error status instead of a silently-retried raw error (see operatorValidationError).
// Only credentials "skip" reads the ConfigMap directly from reconcileOperatorValidation;
// every other credBackup value goes through reconcileOperatorListProbe instead, which has
// its own dedicated ConfigMap-read-error coverage (see Test_reconcileOperatorListProbe_*).
func Test_reconcileOperatorValidation_configMapReadErrorsAreActionable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	skip := skipRestoreStr
	readErr := errors.New("etcd unavailable")

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1beta1.AddToScheme(scheme)
	_ = veleroapi.AddToScheme(scheme)

	cases := []struct {
		name string
		spec v1beta1.RestoreSpec
	}{
		{"credentials skip", v1beta1.RestoreSpec{VeleroCredentialsBackupName: &skip}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			restore := &v1beta1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"}, Spec: tc.spec}
			base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(restore).Build()
			kubeClient := k8sfake.NewSimpleClientset()
			kubeClient.PrependReactor("get", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, readErr
			})
			r := &RestoreReconciler{Client: base, KubeClient: kubeClient}

			res, proceed, err := r.reconcileOperatorValidation(ctx, restore)
			if err != nil || proceed {
				t.Fatalf("proceed=%v err=%v", proceed, err)
			}
			if res.RequeueAfter != failureInterval {
				t.Fatalf("requeue=%v", res.RequeueAfter)
			}
			if restore.Status.Phase != v1beta1.RestorePhaseError {
				t.Fatalf("phase=%s", restore.Status.Phase)
			}
			opVal := restore.Status.OperatorValidation
			if opVal == nil || opVal.State != v1beta1.OperatorValidationFailed {
				t.Fatalf("operatorValidation=%+v", opVal)
			}
		})
	}
}

func Test_operatorValidationFailureResult(t *testing.T) {
	t.Parallel()
	res := operatorValidationFailureResult()
	if res.RequeueAfter != failureInterval {
		t.Fatalf("requeue=%v", res.RequeueAfter)
	}
}

func Test_operatorValidationError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	restore := &v1beta1.Restore{Status: v1beta1.RestoreStatus{Phase: v1beta1.RestorePhaseStarted}}
	res, proceed, err := operatorValidationError(
		ctx, restore, "list Velero backups", "creds-backup-1", errors.New("forbidden"),
	)
	if err != nil || proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if res.RequeueAfter != failureInterval {
		t.Fatalf("requeue=%v", res.RequeueAfter)
	}
	if restore.Status.Phase != v1beta1.RestorePhaseError {
		t.Fatalf("phase=%s", restore.Status.Phase)
	}
	opVal := restore.Status.OperatorValidation
	if opVal == nil || opVal.State != v1beta1.OperatorValidationFailed {
		t.Fatalf("operatorValidation=%+v", opVal)
	}
	if opVal.BackupName != "creds-backup-1" {
		t.Fatalf("backupName=%s", opVal.BackupName)
	}
	if !strings.Contains(restore.Status.LastMessage, "list Velero backups") {
		t.Fatalf("lastMessage=%q", restore.Status.LastMessage)
	}

	// A sync-mode restore gets EnabledWithErrors instead of Error (same behavior
	// as every other failure path — see updateRestoreStatus).
	syncRestore := &v1beta1.Restore{Spec: syncModeRestoreSpec()}
	_, _, err = operatorValidationError(ctx, syncRestore, "list Velero backups", "", errors.New("boom"))
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if syncRestore.Status.Phase != v1beta1.RestorePhaseEnabledError {
		t.Fatalf("phase=%s", syncRestore.Status.Phase)
	}
}

// --- OLM test fixtures ---

func newOLMDynamicClient(objects ...*unstructured.Unstructured) dynamic.Interface {
	listKinds := map[schema.GroupVersionResource]string{
		subscriptionGVR: "SubscriptionList",
		csvGVR:          "ClusterServiceVersionList",
		crdGVR:          "CustomResourceDefinitionList",
	}
	args := make([]runtime.Object, 0, len(objects))
	for i := range objects {
		args = append(args, objects[i])
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, args...)
}

func newOLMSubscription(name, ns, pkg, csv string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "operators.coreos.com/v1alpha1",
		"kind":       "Subscription",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": ns,
		},
		"spec": map[string]interface{}{
			"name":    pkg,
			"channel": "stable",
		},
		"status": map[string]interface{}{
			"currentCSV": csv,
		},
	}}
}

func newOLMCSV(name, ns string, crds ...string) *unstructured.Unstructured {
	owned := make([]interface{}, 0, len(crds))
	for i := range crds {
		owned = append(owned, map[string]interface{}{"name": crds[i]})
	}
	obj := map[string]interface{}{
		"apiVersion": "operators.coreos.com/v1alpha1",
		"kind":       "ClusterServiceVersion",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": ns,
		},
		"spec": map[string]interface{}{
			"displayName": "test",
		},
		"status": map[string]interface{}{
			"phase": "Succeeded",
		},
	}
	if len(owned) > 0 {
		obj["spec"].(map[string]interface{})["customresourcedefinitions"] = map[string]interface{}{
			"owned": owned,
		}
	}
	return &unstructured.Unstructured{Object: obj}
}

func newEstablishedCRD(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata": map[string]interface{}{
			"name": name,
		},
		"status": map[string]interface{}{
			"conditions": []interface{}{
				map[string]interface{}{"type": "Established", "status": "True"},
			},
		},
	}}
}

// Test_operatorValidationBackupMismatch guards against a critical regression found by
// SonarQube: comparing an unresolved placeholder BackupName ("" or "n/a", recorded by
// the ConfigMap-trust path for non-sync "latest" restores) against a concrete resolved
// backup name would permanently deadlock those restores, since operatorValidationShouldRun
// never re-runs validation for a non-sync Passed/Skipped status.
func Test_operatorValidationBackupMismatch(t *testing.T) {
	t.Parallel()

	credsRestore := func(backupName string) map[ResourceType]*veleroapi.Restore {
		return map[ResourceType]*veleroapi.Restore{
			Credentials: {Spec: veleroapi.RestoreSpec{BackupName: backupName}},
		}
	}

	t.Run("nil status never mismatches", func(t *testing.T) {
		restore := &v1beta1.Restore{}
		if operatorValidationBackupMismatch(restore, credsRestore("acm-credentials-schedule-1")) {
			t.Fatal("expected no mismatch with no operator validation status yet")
		}
	})

	t.Run("unresolved placeholder names mismatch once a concrete backup is planned", func(t *testing.T) {
		// A placeholder BackupName means validation ran against the skip-path cluster
		// ConfigMap, not a real backup (see reconcileOperatorValidation). If the spec has
		// since moved off "skip" to a concrete credentials backup, that backup was never
		// probed and must be treated as a mismatch so validation reruns against it.
		for _, placeholder := range []string{"", unresolvedBackupNamePlaceholder} {
			restore := &v1beta1.Restore{Status: v1beta1.RestoreStatus{
				OperatorValidation: &v1beta1.OperatorValidationStatus{
					State: v1beta1.OperatorValidationPassed, BackupName: placeholder,
				},
			}}
			if !operatorValidationBackupMismatch(restore, credsRestore("acm-credentials-schedule-1")) {
				t.Fatalf("expected placeholder BackupName %q to mismatch once Credentials is planned", placeholder)
			}
			if operatorValidationBackupMismatch(restore, map[ResourceType]*veleroapi.Restore{}) {
				t.Fatalf("expected placeholder BackupName %q to never mismatch with no Credentials restore planned",
					placeholder)
			}
		}
	})

	t.Run("non-terminal state never mismatches", func(t *testing.T) {
		restore := &v1beta1.Restore{Status: v1beta1.RestoreStatus{
			OperatorValidation: &v1beta1.OperatorValidationStatus{
				State: v1beta1.OperatorValidationRestoringList, BackupName: "acm-credentials-schedule-1",
			},
		}}
		if operatorValidationBackupMismatch(restore, credsRestore("acm-credentials-schedule-2")) {
			t.Fatal("expected no mismatch check while validation is still in progress")
		}
	})

	t.Run("matching concrete backup names do not mismatch", func(t *testing.T) {
		restore := &v1beta1.Restore{Status: v1beta1.RestoreStatus{
			OperatorValidation: &v1beta1.OperatorValidationStatus{
				State: v1beta1.OperatorValidationPassed, BackupName: "acm-credentials-schedule-1",
			},
		}}
		if operatorValidationBackupMismatch(restore, credsRestore("acm-credentials-schedule-1")) {
			t.Fatal("expected no mismatch when the validated and resolved backups match")
		}
	})

}

// Test_operatorValidationBackupMismatch_credentialsActive is split out from
// Test_operatorValidationBackupMismatch to stay under the funlen limit.
//
// CredentialsActive is checked against the validated BackupName by exact string
// equality, same as Credentials: any name difference - even a same-timestamp sibling
// backup - counts as a mismatch, rather than trying to decide which differences are
// "close enough" to tolerate.
func Test_operatorValidationBackupMismatch_credentialsActive(t *testing.T) {
	t.Parallel()

	credsRestore := func(backupName string) map[ResourceType]*veleroapi.Restore {
		return map[ResourceType]*veleroapi.Restore{
			Credentials: {Spec: veleroapi.RestoreSpec{BackupName: backupName}},
		}
	}

	t.Run("differing concrete backup names mismatch", func(t *testing.T) {
		restore := &v1beta1.Restore{Status: v1beta1.RestoreStatus{
			OperatorValidation: &v1beta1.OperatorValidationStatus{
				State: v1beta1.OperatorValidationSkipped, BackupName: "acm-credentials-schedule-1",
			},
		}}
		if !operatorValidationBackupMismatch(restore, credsRestore("acm-credentials-schedule-2")) {
			t.Fatal("expected a mismatch when a newer backup was resolved after validation")
		}
	})

	t.Run("CredentialsActive to a same-timestamp but different backup name still mismatches", func(t *testing.T) {
		restore := &v1beta1.Restore{Status: v1beta1.RestoreStatus{
			OperatorValidation: &v1beta1.OperatorValidationStatus{
				State: v1beta1.OperatorValidationPassed, BackupName: "acm-credentials-cluster-schedule-20260101000000",
			},
		}}
		veleroRestores := map[ResourceType]*veleroapi.Restore{
			CredentialsActive: {Spec: veleroapi.RestoreSpec{BackupName: "acm-credentials-schedule-20260101000000"}},
		}
		if !operatorValidationBackupMismatch(restore, veleroRestores) {
			t.Fatal("expected a mismatch for any CredentialsActive name difference, even a same-timestamp sibling")
		}
	})

	t.Run("CredentialsActive matching the validated name exactly does not mismatch", func(t *testing.T) {
		restore := &v1beta1.Restore{Status: v1beta1.RestoreStatus{
			OperatorValidation: &v1beta1.OperatorValidationStatus{
				State: v1beta1.OperatorValidationPassed, BackupName: "acm-credentials-cluster-schedule-20260101000000",
			},
		}}
		veleroRestores := map[ResourceType]*veleroapi.Restore{
			CredentialsActive: {Spec: veleroapi.RestoreSpec{BackupName: "acm-credentials-cluster-schedule-20260101000000"}},
		}
		if operatorValidationBackupMismatch(restore, veleroRestores) {
			t.Fatal("expected no mismatch when CredentialsActive exactly matches the validated backup name")
		}
	})

	t.Run("Credentials to a same-timestamp but different backup still mismatches", func(t *testing.T) {
		restore := &v1beta1.Restore{Status: v1beta1.RestoreStatus{
			OperatorValidation: &v1beta1.OperatorValidationStatus{
				State: v1beta1.OperatorValidationPassed, BackupName: "acm-credentials-cluster-schedule-20260101000000",
			},
		}}
		if !operatorValidationBackupMismatch(
			restore, credsRestore("acm-credentials-schedule-20260101000000"),
		) {
			t.Fatal("expected a mismatch for Credentials even when timestamps match but names differ")
		}
	})
}
