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

	v1beta1 "github.com/stolostron/cluster-backup-operator/api/v1beta1"
	veleroapi "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func Test_namespaceEligibleForOperatorInventory(t *testing.T) {
	t.Parallel()
	cases := []struct {
		ns   string
		want bool
	}{
		{"kube-system", false},
		{"openshift", false},
		{"openshift-ingress", false},
		{"openshift-operators", true},
		{"openshift-gitops", true},
		{"open-cluster-management", true},
		{"my-app", true},
	}
	for _, tc := range cases {
		if got := namespaceEligibleForOperatorInventory(tc.ns); got != tc.want {
			t.Errorf("namespaceEligibleForOperatorInventory(%q) = %v, want %v", tc.ns, got, tc.want)
		}
	}
}

func Test_metaIsNoMatch(t *testing.T) {
	t.Parallel()
	noKindMatch := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "operators.coreos.com", Kind: "Subscription"}}
	if !metaIsNoMatch(noKindMatch) {
		t.Fatal("expected a NoKindMatchError (CRD not installed) to match")
	}
	notFound := k8serrors.NewNotFound(schema.GroupResource{Group: "operators.coreos.com", Resource: "subscriptions"}, "")
	if !metaIsNoMatch(notFound) {
		t.Fatal("expected a typed NotFound error to match")
	}
	if metaIsNoMatch(errors.New("connection refused")) {
		t.Fatal("unexpected match for an unrelated error")
	}
	if metaIsNoMatch(k8serrors.NewForbidden(schema.GroupResource{Group: "operators.coreos.com", Resource: "subscriptions"},
		"", errors.New("denied"))) {
		t.Fatal("a Forbidden error must not match - it must propagate, not be treated as 'no OLM installed'")
	}
}

func Test_parseOperatorInventoryConfigMap_cases(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		cm := operatorInventoryConfigMap(`- package: crunchy-postgres
  namespace: openshift-operators
  channel: v5
  csv: crunchy-postgres-operator.v5.6.0
  crds:
    - postgresclusters.postgres-operator.crunchydata.com`)
		records, schema, err := parseOperatorInventoryConfigMap(cm)
		if err != nil || schema != "1" || len(records) != 1 {
			t.Fatalf("parse: err=%v schema=%q records=%+v", err, schema, records)
		}
	})
	t.Run("empty list", func(t *testing.T) {
		cm := operatorInventoryConfigMap("[]")
		records, _, err := parseOperatorInventoryConfigMap(cm)
		if err != nil || len(records) != 0 {
			t.Fatalf("empty: err=%v records=%+v", err, records)
		}
	})
	t.Run("bad schema", func(t *testing.T) {
		cm := &corev1.ConfigMap{Data: map[string]string{"schemaVersion": "2", "operators": "[]"}}
		_, _, err := parseOperatorInventoryConfigMap(cm)
		if err == nil || !strings.Contains(err.Error(), "unsupported") {
			t.Fatalf("expected schema error, got %v", err)
		}
	})
	t.Run("invalid yaml", func(t *testing.T) {
		cm := operatorInventoryConfigMap("{{")
		_, _, err := parseOperatorInventoryConfigMap(cm)
		if err == nil {
			t.Fatal("expected yaml error")
		}
	})
	t.Run("nil configmap", func(t *testing.T) {
		_, _, err := parseOperatorInventoryConfigMap(nil)
		if err == nil {
			t.Fatal("expected error")
		}
	})
	// Guards against a SonarQube-found regression: a ConfigMap with only schemaVersion
	// set (the "operators" key missing entirely, not merely empty) must be rejected as
	// invalid, not silently treated as a valid empty inventory - otherwise a
	// write/encoding bug that drops the key would pass validation as Skipped instead of
	// surfacing as a clear error.
	t.Run("missing operators key is rejected, not treated as an empty inventory", func(t *testing.T) {
		cm := &corev1.ConfigMap{Data: map[string]string{"schemaVersion": operatorInventorySchemaVersion}}
		_, _, err := parseOperatorInventoryConfigMap(cm)
		if err == nil {
			t.Fatal("expected an error for a ConfigMap missing the operators key")
		}
	})
	// Guards against a CodeRabbit-found issue: yaml.Unmarshal silently reads only the
	// first "---"-separated document, so a second document could smuggle a required
	// operator past validation behind an innocuous (or empty) first document.
	t.Run("a second YAML document is rejected, not silently dropped", func(t *testing.T) {
		cm := operatorInventoryConfigMap("[]\n---\n- package: sneaky\n  namespace: ns\n")
		_, _, err := parseOperatorInventoryConfigMap(cm)
		if err == nil {
			t.Fatal("expected an error for an inventory with more than one YAML document")
		}
	})
}

func operatorInventoryConfigMap(operatorsYAML string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		Data: map[string]string{
			"schemaVersion": operatorInventorySchemaVersion,
			"operators":     operatorsYAML,
		},
	}
}

func Test_csvOwnedCRDNames(t *testing.T) {
	t.Parallel()
	csv := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{
			"customresourcedefinitions": map[string]interface{}{
				"owned": []interface{}{
					map[string]interface{}{"name": "widgets.example.com"},
					map[string]interface{}{"name": "gadgets.example.com"},
				},
			},
		},
	}}
	got := csvOwnedCRDNames(csv)
	if len(got) != 2 || got[0] != "widgets.example.com" {
		t.Fatalf("got %v", got)
	}
}

func syncModeRestoreSpec() v1beta1.RestoreSpec {
	latest := latestBackupStr
	skip := skipRestoreStr
	return v1beta1.RestoreSpec{
		SyncRestoreWithNewBackups:       true,
		VeleroManagedClustersBackupName: &skip,
		VeleroCredentialsBackupName:     &latest,
		VeleroResourcesBackupName:       &latest,
	}
}

func Test_operatorValidationShouldRun(t *testing.T) {
	t.Parallel()

	restore := &v1beta1.Restore{}
	if !operatorValidationShouldRun(restore) {
		t.Fatal("expected true when no status yet")
	}

	restore.Spec.IgnoreOpValidation = true
	restore.Status.OperatorValidation = &v1beta1.OperatorValidationStatus{State: v1beta1.OperatorValidationPassed}
	if operatorValidationShouldRun(restore) {
		t.Fatal("expected false when ignoreOpValidation is set, regardless of status")
	}
	restore.Spec.IgnoreOpValidation = false

	for _, st := range []v1beta1.OperatorValidationState{
		v1beta1.OperatorValidationFailed,
		v1beta1.OperatorValidationPending,
		v1beta1.OperatorValidationRestoringList,
	} {
		restore.Status.OperatorValidation = &v1beta1.OperatorValidationStatus{State: st}
		if !operatorValidationShouldRun(restore) {
			t.Fatalf("expected true for state %s", st)
		}
	}

	// A stale Bypassed status (left over from a prior ignoreOpValidation: true)
	// must be re-evaluated once the spec no longer requests bypass.
	restore.Status.OperatorValidation = &v1beta1.OperatorValidationStatus{State: v1beta1.OperatorValidationBypassed}
	if !operatorValidationShouldRun(restore) {
		t.Fatal("expected true to re-run once ignoreOpValidation is unset, even with a stale Bypassed status")
	}

	// Passed/Skipped end validation for one-shot restores...
	nonSync := &v1beta1.Restore{}
	for _, st := range []v1beta1.OperatorValidationState{
		v1beta1.OperatorValidationPassed,
		v1beta1.OperatorValidationSkipped,
	} {
		nonSync.Status.OperatorValidation = &v1beta1.OperatorValidationStatus{State: st}
		if operatorValidationShouldRun(nonSync) {
			t.Fatalf("expected false for non-sync restore in state %s", st)
		}
	}

	// ...but sync-mode restores must keep re-checking against each new backup.
	sync := &v1beta1.Restore{Spec: syncModeRestoreSpec()}
	for _, st := range []v1beta1.OperatorValidationState{
		v1beta1.OperatorValidationPassed,
		v1beta1.OperatorValidationSkipped,
	} {
		sync.Status.OperatorValidation = &v1beta1.OperatorValidationStatus{State: st}
		if !operatorValidationShouldRun(sync) {
			t.Fatalf("expected true for sync-mode restore in state %s", st)
		}
	}
}

func Test_operatorValidationShouldRun_skipAllRestore(t *testing.T) {
	t.Parallel()

	skip := "skip"
	latest := "latest"

	skipAll := &v1beta1.Restore{Spec: v1beta1.RestoreSpec{
		VeleroManagedClustersBackupName: &skip,
		VeleroCredentialsBackupName:     &skip,
		VeleroResourcesBackupName:       &skip,
	}}
	if operatorValidationShouldRun(skipAll) {
		t.Fatal("expected false when every backup selector is explicitly set to skip")
	}

	partialSkip := &v1beta1.Restore{Spec: v1beta1.RestoreSpec{
		VeleroManagedClustersBackupName: &skip,
		VeleroCredentialsBackupName:     &skip,
		VeleroResourcesBackupName:       &latest,
	}}
	if !operatorValidationShouldRun(partialSkip) {
		t.Fatal("expected true when at least one backup selector requests an actual restore")
	}
}

// Test_operatorValidationShouldRun_concreteToSkipTransition guards against a non-sync
// restore that validated Passed against a concrete credentials backup, then had
// spec.veleroCredentialsBackupName edited to "skip" while the restore was still running.
// operatorValidationBackupMismatch can't catch this direction (there's no Credentials
// Velero restore to compare against once credentials are "skip"), so
// operatorValidationShouldRun must force a re-run itself instead of trusting the stale
// Passed status forever.
func Test_operatorValidationShouldRun_concreteToSkipTransition(t *testing.T) {
	t.Parallel()

	skip := "skip"
	restore := &v1beta1.Restore{Spec: v1beta1.RestoreSpec{VeleroCredentialsBackupName: &skip}}

	for _, st := range []v1beta1.OperatorValidationState{
		v1beta1.OperatorValidationPassed,
		v1beta1.OperatorValidationSkipped,
	} {
		restore.Status.OperatorValidation = &v1beta1.OperatorValidationStatus{
			State:      st,
			BackupName: "concrete-backup-a",
		}
		if !operatorValidationShouldRun(restore) {
			t.Fatalf(
				"expected true to re-validate once credentials move to skip, "+
					"even with a stale %s status against a concrete backup", st,
			)
		}
	}

	// A status already recording the skip placeholder (or no concrete backup at all)
	// is not a transition and must not force an extra re-run on every reconcile.
	restore.Status.OperatorValidation = &v1beta1.OperatorValidationStatus{
		State:      v1beta1.OperatorValidationSkipped,
		BackupName: unresolvedBackupNamePlaceholder,
	}
	if operatorValidationShouldRun(restore) {
		t.Fatal("expected false once the status already reflects the skip path")
	}
}

func Test_ensureOperatorValidationBypassed(t *testing.T) {
	t.Parallel()
	restore := &v1beta1.Restore{Spec: v1beta1.RestoreSpec{IgnoreOpValidation: true}}
	ensureOperatorValidationBypassed(restore)
	if restore.Status.OperatorValidation == nil ||
		restore.Status.OperatorValidation.State != v1beta1.OperatorValidationBypassed {
		t.Fatalf("status %+v", restore.Status.OperatorValidation)
	}
	ensureOperatorValidationBypassed(restore)
	if len(restore.Status.Messages) > 1 {
		t.Fatalf("expected deduped messages, got %v", restore.Status.Messages)
	}
}

func Test_ensureOperatorValidationBypassed_noopWhenNotIgnoring(t *testing.T) {
	t.Parallel()
	restore := &v1beta1.Restore{}
	ensureOperatorValidationBypassed(restore)
	if restore.Status.OperatorValidation != nil {
		t.Fatalf("expected no status change when ignoreOpValidation is false, got %+v", restore.Status.OperatorValidation)
	}
}

func Test_failOperatorValidation_setsPhase(t *testing.T) {
	t.Parallel()
	restore := &v1beta1.Restore{Status: v1beta1.RestoreStatus{Phase: v1beta1.RestorePhaseStarted}}
	failOperatorValidation(restore, "creds-backup-1", "missing op", []string{"pkg (namespace ns)"})
	if restore.Status.Phase != v1beta1.RestorePhaseError {
		t.Fatalf("phase=%s", restore.Status.Phase)
	}
	if restore.Status.OperatorValidation.BackupName != "creds-backup-1" {
		t.Fatalf("backupName=%s", restore.Status.OperatorValidation.BackupName)
	}
	restore.Status.Phase = v1beta1.RestorePhaseEnabled
	failOperatorValidation(restore, "creds-backup-1", "missing op", nil)
	if restore.Status.Phase != v1beta1.RestorePhaseEnabledError {
		t.Fatalf("phase=%s", restore.Status.Phase)
	}

	// A valid sync restore must use EnabledError even before its first successful
	// restore (still Started, never yet Enabled) - sync restores are never meant to
	// land on the terminal Error phase, matching updateRestoreStatus's own check.
	syncRestore := &v1beta1.Restore{
		Spec:   syncModeRestoreSpec(),
		Status: v1beta1.RestoreStatus{Phase: v1beta1.RestorePhaseStarted},
	}
	failOperatorValidation(syncRestore, "creds-backup-1", "missing op", nil)
	if syncRestore.Status.Phase != v1beta1.RestorePhaseEnabledError {
		t.Fatalf("phase=%s", syncRestore.Status.Phase)
	}
}

func Test_appendRestoreStatusMessage(t *testing.T) {
	t.Parallel()
	restore := &v1beta1.Restore{}
	appendRestoreStatusMessage(restore, "a")
	appendRestoreStatusMessage(restore, "a")
	appendRestoreStatusMessage(restore, "b")
	if len(restore.Status.Messages) != 2 {
		t.Fatalf("messages=%v", restore.Status.Messages)
	}
}

func Test_getLatestVeleroRestores_excludesOperatorProbe(t *testing.T) {
	t.Parallel()
	acm := &v1beta1.Restore{}
	list := &veleroapi.RestoreList{
		Items: []veleroapi.Restore{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "probe",
					Labels: map[string]string{
						operatorRestorePhaseLabel: operatorRestorePhaseValidationValue,
					},
				},
			},
			{ObjectMeta: metav1.ObjectMeta{Name: "hub-creds"}},
		},
	}
	got := getLatestVeleroRestores(list, acm)
	if len(got) != 1 || got[0].Name != "hub-creds" {
		t.Fatalf("got %+v", got)
	}
}

func Test_getLatestVeleroRestores_trackedStillExcludesProbe(t *testing.T) {
	t.Parallel()
	acm := &v1beta1.Restore{
		Status: v1beta1.RestoreStatus{VeleroCredentialsRestoreName: "hub-creds"},
	}
	list := &veleroapi.RestoreList{
		Items: []veleroapi.Restore{
			{ObjectMeta: metav1.ObjectMeta{Name: "hub-creds"}},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "probe",
					Labels: map[string]string{
						operatorRestorePhaseLabel: operatorRestorePhaseValidationValue,
					},
				},
			},
		},
	}
	got := getLatestVeleroRestores(list, acm)
	if len(got) != 1 || got[0].Name != "hub-creds" {
		t.Fatalf("got %+v", got)
	}
}

func Test_isOperatorValidationVeleroRestore(t *testing.T) {
	t.Parallel()
	vr := &veleroapi.Restore{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{
				operatorRestorePhaseLabel: operatorRestorePhaseValidationValue,
			},
		},
	}
	if !isOperatorValidationVeleroRestore(vr) {
		t.Fatal("expected operator validation restore")
	}
	if isOperatorValidationVeleroRestore(&veleroapi.Restore{}) {
		t.Fatal("expected false for no labels")
	}
}

func Test_collectInstalledHubOperators(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	sub := newOLMSubscription("sub1", "openshift-operators", "crunchy-postgres", "crunchy.v1")
	csv := newOLMCSV("crunchy.v1", "openshift-operators", "postgresclusters.postgres-operator.crunchydata.com")
	dyn := newOLMDynamicClient(sub, csv)

	records, err := collectInstalledHubOperators(ctx, dyn)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if len(records) != 1 || records[0].Package != "crunchy-postgres" {
		t.Fatalf("records=%+v", records)
	}
}

func Test_collectInstalledHubOperators_ignoresIneligibleNamespaces(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	sub := newOLMSubscription("sub1", "openshift-monitoring", "cluster-monitoring", "cluster-monitoring.v1")
	dyn := newOLMDynamicClient(sub)
	records, err := collectInstalledHubOperators(ctx, dyn)
	if err != nil || len(records) != 0 {
		t.Fatalf("records=%v err=%v", records, err)
	}
}

// Test_collectInstalledHubOperators_subscriptionListErrors covers the
// per-namespace subscription-listing error contract: a missing CRD (OLM not
// installed) must not block the backup, since the empty inventory collected so
// far is accurate; Forbidden and any other error must propagate so the caller
// (updateRequiredOperatorsConfigMap) fails open and keeps the prior ConfigMap
// instead of silently overwriting it with a partial inventory.
func Test_collectInstalledHubOperators_subscriptionListErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("CRD not installed fails open", func(t *testing.T) {
		dyn := newOLMDynamicClient()
		fakeDyn, ok := dyn.(*dynamicfake.FakeDynamicClient)
		if !ok {
			t.Fatal("expected *dynamicfake.FakeDynamicClient")
		}
		fakeDyn.PrependReactor("list", "subscriptions", func(clienttesting.Action) (bool, runtime.Object, error) {
			// A real API server returns a typed NotFound (not a string to pattern-match)
			// when the Subscription CRD isn't installed.
			return true, nil, k8serrors.NewNotFound(
				schema.GroupResource{Group: "operators.coreos.com", Resource: "subscriptions"}, "")
		})
		records, err := collectInstalledHubOperators(ctx, dyn)
		if err != nil || records == nil {
			t.Fatalf("expected fail-open empty result, got records=%v err=%v", records, err)
		}
	})

	propagateCases := []struct {
		name string
		err  error
	}{
		{"forbidden", k8serrors.NewForbidden(
			schema.GroupResource{Group: "operators.coreos.com", Resource: "subscriptions"}, "", errors.New("rbac"))},
		{"other errors", errors.New("connection refused")},
	}
	for _, tc := range propagateCases {
		t.Run(tc.name, func(t *testing.T) {
			dyn := newOLMDynamicClient()
			fakeDyn, ok := dyn.(*dynamicfake.FakeDynamicClient)
			if !ok {
				t.Fatal("expected *dynamicfake.FakeDynamicClient")
			}
			fakeDyn.PrependReactor("list", "subscriptions", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, tc.err
			})
			if _, err := collectInstalledHubOperators(ctx, dyn); err == nil {
				t.Fatal("expected error to propagate so the caller fails open and keeps the prior ConfigMap")
			}
		})
	}
}

func Test_subscriptionToRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("missing package name is rejected", func(t *testing.T) {
		sub := &unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{"namespace": "ns"},
			"spec":     map[string]interface{}{},
		}}
		if _, ok, err := subscriptionToRecord(ctx, newOLMDynamicClient(), sub); ok || err != nil {
			t.Fatalf("expected rejection for a subscription with no package name, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("falls back to currentCSV when installedCSV is empty", func(t *testing.T) {
		csv := newOLMCSV("my-op.v2", "ns")
		dyn := newOLMDynamicClient(csv)
		sub := &unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{"namespace": "ns"},
			"spec":     map[string]interface{}{"name": "my-op"},
			"status":   map[string]interface{}{"currentCSV": "my-op.v2"},
		}}
		rec, ok, err := subscriptionToRecord(ctx, dyn, sub)
		if !ok || err != nil || rec.CSV != "my-op.v2" {
			t.Fatalf("ok=%v err=%v rec=%+v", ok, err, rec)
		}
	})

	t.Run("prefers installedCSV over a pending currentCSV upgrade", func(t *testing.T) {
		// currentCSV can be a newer version pending manual approval that isn't
		// actually installed yet; installedCSV is the version really running.
		installed := newOLMCSV("my-op.v1", "ns")
		dyn := newOLMDynamicClient(installed)
		sub := &unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{"namespace": "ns"},
			"spec":     map[string]interface{}{"name": "my-op"},
			"status": map[string]interface{}{
				"installedCSV": "my-op.v1",
				"currentCSV":   "my-op.v2",
			},
		}}
		rec, ok, err := subscriptionToRecord(ctx, dyn, sub)
		if !ok || err != nil || rec.CSV != "my-op.v1" {
			t.Fatalf("ok=%v err=%v rec=%+v", ok, err, rec)
		}
	})

	t.Run("missing CSV name is rejected", func(t *testing.T) {
		sub := &unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{"namespace": "ns"},
			"spec":     map[string]interface{}{"name": "my-op"},
		}}
		if _, ok, err := subscriptionToRecord(ctx, newOLMDynamicClient(), sub); ok || err != nil {
			t.Fatalf("expected rejection when neither currentCSV nor installedCSV is set, got ok=%v err=%v", ok, err)
		}
	})

}

// Test_subscriptionToRecord_csvLookup is split out from Test_subscriptionToRecord
// to stay under the funlen limit.
func Test_subscriptionToRecord_csvLookup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("CSV not found is rejected without error", func(t *testing.T) {
		sub := &unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{"namespace": "ns"},
			"spec":     map[string]interface{}{"name": "my-op"},
			"status":   map[string]interface{}{"currentCSV": "missing.v1"},
		}}
		if _, ok, err := subscriptionToRecord(ctx, newOLMDynamicClient(), sub); ok || err != nil {
			t.Fatalf("expected rejection with no error when the CSV is absent, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("CSV get error other than not-found propagates", func(t *testing.T) {
		errDyn, ok := newOLMDynamicClient().(*dynamicfake.FakeDynamicClient)
		if !ok {
			t.Fatal("expected *dynamicfake.FakeDynamicClient")
		}
		errDyn.PrependReactor("get", "clusterserviceversions", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, k8serrors.NewForbidden(
				schema.GroupResource{Group: "operators.coreos.com", Resource: "clusterserviceversions"},
				"my-op.v1", errors.New("rbac"))
		})
		sub := &unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{"namespace": "ns"},
			"spec":     map[string]interface{}{"name": "my-op"},
			"status":   map[string]interface{}{"currentCSV": "my-op.v1"},
		}}
		if _, proceed, err := subscriptionToRecord(ctx, errDyn, sub); proceed || err == nil {
			t.Fatalf("expected the Forbidden error to propagate, got proceed=%v err=%v", proceed, err)
		}
	})

}

// Test_subscriptionToRecord_csvPhase is split out from Test_subscriptionToRecord_csvLookup
// to stay under the funlen limit.
func Test_subscriptionToRecord_csvPhase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("non-Succeeded CSV phase is rejected", func(t *testing.T) {
		csv := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "operators.coreos.com/v1alpha1",
			"kind":       "ClusterServiceVersion",
			"metadata":   map[string]interface{}{"name": "my-op.v1", "namespace": "ns"},
			"status":     map[string]interface{}{"phase": "Pending"},
		}}
		dyn := newOLMDynamicClient(csv)
		sub := &unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{"namespace": "ns"},
			"spec":     map[string]interface{}{"name": "my-op"},
			"status":   map[string]interface{}{"currentCSV": "my-op.v1"},
		}}
		if _, ok, err := subscriptionToRecord(ctx, dyn, sub); ok || err != nil {
			t.Fatalf("expected rejection for a non-Succeeded CSV phase, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("unset CSV phase is rejected, not treated as installed", func(t *testing.T) {
		csv := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "operators.coreos.com/v1alpha1",
			"kind":       "ClusterServiceVersion",
			"metadata":   map[string]interface{}{"name": "my-op.v1", "namespace": "ns"},
			"status":     map[string]interface{}{},
		}}
		dyn := newOLMDynamicClient(csv)
		// currentCSV (not installedCSV): a pending upgrade that may never have installed.
		sub := &unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{"namespace": "ns"},
			"spec":     map[string]interface{}{"name": "my-op"},
			"status":   map[string]interface{}{"currentCSV": "my-op.v1"},
		}}
		if _, ok, err := subscriptionToRecord(ctx, dyn, sub); ok || err != nil {
			t.Fatalf("expected rejection for an unset CSV phase, got ok=%v err=%v", ok, err)
		}
	})
}

// Test_subscriptionToRecord_midUpgradeFallback guards against a SonarQube-found
// backup-time gap symmetric to the restore-side csvSucceededInNamespace Replacing-phase
// fix: during an OLM upgrade, installedCSV can still name the outgoing CSV while
// currentCSV already names its Succeeded replacement - the operator must still be
// recorded, from currentCSV.
func Test_subscriptionToRecord_midUpgradeFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	outgoing := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "operators.coreos.com/v1alpha1",
		"kind":       "ClusterServiceVersion",
		"metadata":   map[string]interface{}{"name": "my-op.v1", "namespace": "ns"},
		"status":     map[string]interface{}{"phase": "Replacing"},
	}}
	replacement := newOLMCSV("my-op.v2", "ns")
	dyn := newOLMDynamicClient(outgoing, replacement)
	sub := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"namespace": "ns"},
		"spec":     map[string]interface{}{"name": "my-op"},
		"status": map[string]interface{}{
			"installedCSV": "my-op.v1",
			"currentCSV":   "my-op.v2",
		},
	}}
	rec, ok, err := subscriptionToRecord(ctx, dyn, sub)
	if !ok || err != nil || rec.CSV != "my-op.v2" {
		t.Fatalf("expected a fallback record naming the Succeeded replacement, got ok=%v err=%v rec=%+v",
			ok, err, rec)
	}
}

func Test_findMissingHubOperators(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	crdName := "postgresclusters.postgres-operator.crunchydata.com"
	csv := newOLMCSV("crunchy.v1", "openshift-operators", crdName)
	crd := newEstablishedCRD(crdName)
	dyn := newOLMDynamicClient(csv, crd)

	rec := hubOperatorRecord{
		Package:   "crunchy-postgres",
		Namespace: "openshift-operators",
		CSV:       "crunchy.v1",
		CRDs:      []string{crdName},
	}
	missing, err := findMissingHubOperators(ctx, dyn, []hubOperatorRecord{rec})
	if err != nil || len(missing) != 0 {
		t.Fatalf("missing=%v err=%v", missing, err)
	}

	missing, err = findMissingHubOperators(ctx, dyn, []hubOperatorRecord{{
		Package: "other", Namespace: "openshift-operators", CSV: "missing.v1",
	}})
	if err != nil || len(missing) != 1 || !strings.Contains(missing[0], "CSV not Succeeded") {
		t.Fatalf("missing=%v err=%v", missing, err)
	}
}

func Test_findMissingHubOperators_crdQueryErrorPropagates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	crdName := "widgets.example.com"
	csv := newOLMCSV("crunchy.v1", "ns", crdName)
	dyn := newOLMDynamicClient(csv)
	fakeDyn, ok := dyn.(*dynamicfake.FakeDynamicClient)
	if !ok {
		t.Fatal("expected *dynamicfake.FakeDynamicClient")
	}
	fakeDyn.PrependReactor("get", "customresourcedefinitions", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("etcd unavailable")
	})

	rec := hubOperatorRecord{Package: "crunchy", Namespace: "ns", CSV: "crunchy.v1", CRDs: []string{crdName}}
	if _, err := findMissingHubOperators(ctx, dyn, []hubOperatorRecord{rec}); err == nil {
		t.Fatal("expected CRD query error to propagate")
	}
}

// Test_csvSucceededInNamespace_fallback covers the AllNamespaces-install
// fallback: the recorded CSV name may no longer exist (e.g. the operator
// channel bumped a version since the backup), but an AllNamespaces install
// copies its CSV into the target namespace, discoverable by package name.
func Test_csvSucceededInNamespace_fallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("get error other than not found propagates", func(t *testing.T) {
		dyn := newOLMDynamicClient()
		fakeDyn, ok := dyn.(*dynamicfake.FakeDynamicClient)
		if !ok {
			t.Fatal("expected *dynamicfake.FakeDynamicClient")
		}
		fakeDyn.PrependReactor("get", "clusterserviceversions", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("etcd unavailable")
		})
		if _, err := csvSucceededInNamespace(ctx, dyn, "ns", "my-op.v1", "my-op"); err == nil {
			t.Fatal("expected error to propagate")
		}
	})

	t.Run("list error during fallback propagates", func(t *testing.T) {
		dyn := newOLMDynamicClient()
		fakeDyn, ok := dyn.(*dynamicfake.FakeDynamicClient)
		if !ok {
			t.Fatal("expected *dynamicfake.FakeDynamicClient")
		}
		fakeDyn.PrependReactor("list", "clusterserviceversions", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("etcd unavailable")
		})
		if _, err := csvSucceededInNamespace(ctx, dyn, "ns", "", "my-op"); err == nil {
			t.Fatal("expected list error to propagate")
		}
	})

	t.Run("matches by the OLM package/namespace label when the recorded CSV name is gone", func(t *testing.T) {
		// A CSV's own name follows no fixed convention relative to its package name
		// (e.g. package redhat-oadp-operator ships CSV oadp-operator.vX.Y.Z), so the
		// fallback must match on OLM's package/namespace label, not the CSV name.
		csv := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "operators.coreos.com/v1alpha1",
			"kind":       "ClusterServiceVersion",
			"metadata": map[string]interface{}{
				"name":      "oadp-operator.v1.5.0",
				"namespace": "openshift-operators",
				"labels":    map[string]interface{}{"operators.coreos.com/redhat-oadp-operator.openshift-operators": ""},
			},
			"spec":   map[string]interface{}{"displayName": "OADP Operator"},
			"status": map[string]interface{}{"phase": "Succeeded"},
		}}
		dyn := newOLMDynamicClient(csv)
		ok, err := csvSucceededInNamespace(ctx, dyn, "openshift-operators", "oadp-operator.v1.4.0", "redhat-oadp-operator")
		if err != nil || !ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
	})

	t.Run("no match found", func(t *testing.T) {
		csv := newOLMCSV("unrelated.v1", "openshift-operators")
		dyn := newOLMDynamicClient(csv)
		ok, err := csvSucceededInNamespace(ctx, dyn, "openshift-operators", "crunchy-postgres.v5.6.1", "crunchy-postgres")
		if err != nil || ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
	})
}

// Test_csvSucceededInNamespace_fallbackIdentityMatch is split out from
// Test_csvSucceededInNamespace_fallback to stay under the funlen limit.
func Test_csvSucceededInNamespace_fallbackIdentityMatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("a CSV without the matching OLM package/namespace label is not matched by identity", func(t *testing.T) {
		// package "widget" must not be satisfied by an unrelated "widget-helper.v2"
		// CSV just because its name contains "widget" as a substring; it carries no
		// "operators.coreos.com/widget.<namespace>" label, so the label-based lookup
		// must not match it.
		csv := newOLMCSV("widget-helper.v2", "openshift-operators")
		dyn := newOLMDynamicClient(csv)
		ok, err := csvSucceededInNamespace(ctx, dyn, "openshift-operators", "widget.v1", "widget")
		if err != nil || ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
	})
}

// Test_csvSucceededInNamespace_requiresExplicitSucceeded guards against treating
// an empty status.phase (e.g. a CSV that hasn't reported status yet) as success,
// in both the direct lookup and the AllNamespaces fallback.
func Test_csvSucceededInNamespace_requiresExplicitSucceeded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("empty phase on direct lookup is not Succeeded", func(t *testing.T) {
		csv := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "operators.coreos.com/v1alpha1",
			"kind":       "ClusterServiceVersion",
			"metadata":   map[string]interface{}{"name": "my-op.v1", "namespace": "ns"},
		}}
		dyn := newOLMDynamicClient(csv)
		ok, err := csvSucceededInNamespace(ctx, dyn, "ns", "my-op.v1", "my-op")
		if err != nil || ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
	})

	t.Run("empty phase on fallback match is not Succeeded", func(t *testing.T) {
		csv := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "operators.coreos.com/v1alpha1",
			"kind":       "ClusterServiceVersion",
			"metadata": map[string]interface{}{
				"name":      "my-op.v2",
				"namespace": "ns",
				"labels":    map[string]interface{}{"operators.coreos.com/my-op.ns": ""},
			},
		}}
		dyn := newOLMDynamicClient(csv)
		ok, err := csvSucceededInNamespace(ctx, dyn, "ns", "my-op.v1", "my-op")
		if err != nil || ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
	})
}

// Test_csvSucceededInNamespace_replacingFallsThroughToLabelMatch guards against an
// in-progress OLM upgrade blocking validation: the backed-up CSV name can still exist in
// "Replacing" phase until OLM deletes it, while its replacement (a different CSV name,
// already Succeeded) is what's actually running the operator. A non-Succeeded exact-name
// match must fall through to the package-label search instead of returning false outright.
func Test_csvSucceededInNamespace_replacingFallsThroughToLabelMatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	oldCSV := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "operators.coreos.com/v1alpha1",
		"kind":       "ClusterServiceVersion",
		"metadata":   map[string]interface{}{"name": "my-op.v1", "namespace": "ns"},
		"status":     map[string]interface{}{"phase": "Replacing"},
	}}
	newCSV := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "operators.coreos.com/v1alpha1",
		"kind":       "ClusterServiceVersion",
		"metadata": map[string]interface{}{
			"name":      "my-op.v2",
			"namespace": "ns",
			"labels":    map[string]interface{}{"operators.coreos.com/my-op.ns": ""},
		},
		"status": map[string]interface{}{"phase": "Succeeded"},
	}}
	dyn := newOLMDynamicClient(oldCSV, newCSV)
	ok, err := csvSucceededInNamespace(ctx, dyn, "ns", "my-op.v1", "my-op")
	if err != nil || !ok {
		t.Fatalf("expected the Succeeded replacement to be found via the package-label fallback, ok=%v err=%v",
			ok, err)
	}
}

func Test_crdEstablished(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	name := "widgets.example.com"
	dyn := newOLMDynamicClient(newEstablishedCRD(name))
	ok, err := crdEstablished(ctx, dyn, name)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	ok, err = crdEstablished(ctx, dyn, "missing.example.com")
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func Test_crdEstablished_edgeCases(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("dynamic client is nil", func(t *testing.T) {
		if _, err := crdEstablished(ctx, nil, "x"); err == nil {
			t.Fatal("expected error for a nil dynamic client")
		}
	})

	t.Run("no status.conditions is not yet established", func(t *testing.T) {
		crd := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "apiextensions.k8s.io/v1",
			"kind":       "CustomResourceDefinition",
			"metadata":   map[string]interface{}{"name": "nocrdstatus.example.com"},
		}}
		ok, err := crdEstablished(ctx, newOLMDynamicClient(crd), "nocrdstatus.example.com")
		if err != nil || ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
	})

	t.Run("conditions present but none Established", func(t *testing.T) {
		crd := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "apiextensions.k8s.io/v1",
			"kind":       "CustomResourceDefinition",
			"metadata":   map[string]interface{}{"name": "notyet.example.com"},
			"status": map[string]interface{}{
				"conditions": []interface{}{
					map[string]interface{}{"type": "NamesAccepted", "status": "True"},
				},
			},
		}}
		ok, err := crdEstablished(ctx, newOLMDynamicClient(crd), "notyet.example.com")
		if err != nil || ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
	})

	t.Run("get error other than not found propagates", func(t *testing.T) {
		dyn := newOLMDynamicClient()
		fakeDyn, ok := dyn.(*dynamicfake.FakeDynamicClient)
		if !ok {
			t.Fatal("expected *dynamicfake.FakeDynamicClient")
		}
		fakeDyn.PrependReactor("get", "customresourcedefinitions", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("etcd unavailable")
		})
		if _, err := crdEstablished(ctx, dyn, "x.example.com"); err == nil {
			t.Fatal("expected error to propagate")
		}
	})
}

func Test_updateRequiredOperatorsConfigMap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	const backupNS = "open-cluster-management-backup"
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: backupNS}}
	k8sClient := createFakeClient(scheme, ns)

	sub := newOLMSubscription("sub1", backupNS, "my-op", "my-op.v1")
	csv := newOLMCSV("my-op.v1", backupNS)
	dyn := newOLMDynamicClient(sub, csv)

	if err := updateRequiredOperatorsConfigMap(ctx, k8sClient, dyn, backupNS); err != nil {
		t.Fatalf("create: %v", err)
	}
	cm := &corev1.ConfigMap{}
	cmKey := client.ObjectKey{Name: v1beta1.HubRequiredOperatorsConfigMapName, Namespace: backupNS}
	if err := k8sClient.Get(ctx, cmKey, cm); err != nil {
		t.Fatalf("get cm: %v", err)
	}
	if cm.Labels[backupCredsClusterLabel] != v1beta1.HubRequiredOperatorsBackupLabelValue {
		t.Fatalf("labels=%v", cm.Labels)
	}

	if err := updateRequiredOperatorsConfigMap(ctx, k8sClient, dyn, backupNS); err != nil {
		t.Fatalf("update: %v", err)
	}
}

// Test_updateRequiredOperatorsConfigMap_failsOpenOnOperatorListError locks in
// the fail-open backup-side contract: a broken operator inventory must never
// block the backup schedule (see updateRequiredOperatorsConfigMap's comment).
func Test_updateRequiredOperatorsConfigMap_failsOpenOnOperatorListError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	k8sClient := createFakeClient(scheme)

	// A nil dynamic client makes collectInstalledHubOperators fail immediately.
	if err := updateRequiredOperatorsConfigMap(ctx, k8sClient, nil, "backup-ns"); err != nil {
		t.Fatalf("expected fail-open (nil error) when the operator list cannot be read, got %v", err)
	}

	cm := &corev1.ConfigMap{}
	cmKey := client.ObjectKey{Name: v1beta1.HubRequiredOperatorsConfigMapName, Namespace: "backup-ns"}
	if err := k8sClient.Get(ctx, cmKey, cm); !k8serrors.IsNotFound(err) {
		t.Fatalf("expected no ConfigMap to be written, got err=%v cm=%+v", err, cm)
	}
}

// Test_updateRequiredOperatorsConfigMap_deletesStaleConfigMapOnOperatorListError guards
// against a backup capturing a ConfigMap left over from an earlier successful run as if
// it reflected the operators currently installed: a failed collection must remove it so
// this backup validates as "no inventory" (Skipped) instead of against stale data.
func Test_updateRequiredOperatorsConfigMap_deletesStaleConfigMapOnOperatorListError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	staleCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: v1beta1.HubRequiredOperatorsConfigMapName, Namespace: "backup-ns"},
		Data:       map[string]string{"schemaVersion": operatorInventorySchemaVersion, "operators": "[]"},
	}
	k8sClient := createFakeClient(scheme, staleCM)

	if err := updateRequiredOperatorsConfigMap(ctx, k8sClient, nil, "backup-ns"); err != nil {
		t.Fatalf("expected fail-open (nil error) when the operator list cannot be read, got %v", err)
	}

	cm := &corev1.ConfigMap{}
	cmKey := client.ObjectKey{Name: v1beta1.HubRequiredOperatorsConfigMapName, Namespace: "backup-ns"}
	if err := k8sClient.Get(ctx, cmKey, cm); !k8serrors.IsNotFound(err) {
		t.Fatalf("expected the stale ConfigMap to be deleted, got err=%v cm=%+v", err, cm)
	}
}

func Test_validateOperatorsFromConfigMap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1beta1.AddToScheme(scheme)

	crdName := "postgresclusters.postgres-operator.crunchydata.com"
	csv := newOLMCSV("crunchy.v1", "backup-ns", crdName)
	crd := newEstablishedCRD(crdName)
	dyn := newOLMDynamicClient(csv, crd)
	r := &RestoreReconciler{Client: createFakeClient(scheme), DynamicClient: dyn}

	t.Run("pass", func(t *testing.T) {
		restore := &v1beta1.Restore{
			ObjectMeta: metav1.ObjectMeta{Namespace: "backup-ns"},
			Status: v1beta1.RestoreStatus{
				OperatorValidation: &v1beta1.OperatorValidationStatus{BackupName: "creds-backup-1"},
			},
		}
		cm := operatorInventoryConfigMap(`- package: crunchy-postgres
  namespace: backup-ns
  csv: crunchy.v1
  crds:
    - postgresclusters.postgres-operator.crunchydata.com`)
		_, proceed, err := r.validateOperatorsFromConfigMap(ctx, restore, "creds-backup-1", cm)
		if err != nil || !proceed || restore.Status.OperatorValidation.State != v1beta1.OperatorValidationPassed {
			t.Fatalf("proceed=%v err=%v st=%+v", proceed, err, restore.Status.OperatorValidation)
		}
		if restore.Status.OperatorValidation.BackupName != "creds-backup-1" {
			t.Fatalf("expected the prior BackupName to carry over, got %q", restore.Status.OperatorValidation.BackupName)
		}
	})
	t.Run("skip empty inventory", func(t *testing.T) {
		restore := &v1beta1.Restore{}
		cm := operatorInventoryConfigMap("[]")
		_, proceed, err := r.validateOperatorsFromConfigMap(ctx, restore, "", cm)
		if err != nil || !proceed || restore.Status.OperatorValidation.State != v1beta1.OperatorValidationSkipped {
			t.Fatalf("proceed=%v err=%v st=%+v", proceed, err, restore.Status.OperatorValidation)
		}
	})
	t.Run("fail missing csv", func(t *testing.T) {
		restore := &v1beta1.Restore{Status: v1beta1.RestoreStatus{Phase: v1beta1.RestorePhaseStarted}}
		cm := operatorInventoryConfigMap(`- package: crunchy-postgres
  namespace: backup-ns
  csv: absent.v1`)
		res, proceed, err := r.validateOperatorsFromConfigMap(ctx, restore, "", cm)
		if err != nil || proceed {
			t.Fatalf("proceed=%v err=%v", proceed, err)
		}
		if restore.Status.Phase != v1beta1.RestorePhaseError {
			t.Fatalf("phase=%s", restore.Status.Phase)
		}
		if res.RequeueAfter != failureInterval {
			t.Fatalf("requeue=%v", res.RequeueAfter)
		}
	})
}

// Test_validateOperatorsFromConfigMap_malformedContent is split out from
// Test_validateOperatorsFromConfigMap to stay under the funlen limit.
func Test_validateOperatorsFromConfigMap_malformedContent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := &RestoreReconciler{}

	t.Run("invalid YAML fails validation", func(t *testing.T) {
		restore := &v1beta1.Restore{}
		cm := operatorInventoryConfigMap("{{")
		res, proceed, err := r.validateOperatorsFromConfigMap(ctx, restore, "", cm)
		if err != nil || proceed {
			t.Fatalf("proceed=%v err=%v", proceed, err)
		}
		if res.RequeueAfter != failureInterval {
			t.Fatalf("requeue=%v", res.RequeueAfter)
		}
		opVal := restore.Status.OperatorValidation
		if opVal == nil || opVal.State != v1beta1.OperatorValidationFailed {
			t.Fatalf("operatorValidation=%+v", opVal)
		}
	})

	t.Run("unsupported schema version fails validation", func(t *testing.T) {
		restore := &v1beta1.Restore{}
		cm := &corev1.ConfigMap{Data: map[string]string{"schemaVersion": "2", "operators": "[]"}}
		res, proceed, err := r.validateOperatorsFromConfigMap(ctx, restore, "", cm)
		if err != nil || proceed {
			t.Fatalf("proceed=%v err=%v", proceed, err)
		}
		if res.RequeueAfter != failureInterval {
			t.Fatalf("requeue=%v", res.RequeueAfter)
		}
		opVal := restore.Status.OperatorValidation
		if opVal == nil || opVal.State != v1beta1.OperatorValidationFailed {
			t.Fatalf("operatorValidation=%+v", opVal)
		}
	})
}

// Test_validateOperatorsFromConfigMap_queryError is split out from
// Test_validateOperatorsFromConfigMap to stay under the funlen limit.
func Test_validateOperatorsFromConfigMap_queryError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1beta1.AddToScheme(scheme)

	errDyn := newOLMDynamicClient()
	fakeDyn, ok := errDyn.(*dynamicfake.FakeDynamicClient)
	if !ok {
		t.Fatal("expected *dynamicfake.FakeDynamicClient")
	}
	fakeDyn.PrependReactor("get", "clusterserviceversions", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, k8serrors.NewForbidden(
			schema.GroupResource{Group: "operators.coreos.com", Resource: "clusterserviceversions"},
			"crunchy.v1", errors.New("rbac"))
	})
	r := &RestoreReconciler{Client: createFakeClient(scheme), DynamicClient: errDyn}
	restore := &v1beta1.Restore{Status: v1beta1.RestoreStatus{Phase: v1beta1.RestorePhaseStarted}}
	cm := operatorInventoryConfigMap(`- package: crunchy-postgres
  namespace: backup-ns
  csv: crunchy.v1`)

	res, proceed, err := r.validateOperatorsFromConfigMap(ctx, restore, "", cm)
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
	if len(opVal.MissingOperators) != 0 {
		t.Fatalf("expected no missing-operator list for a query error, got %v", opVal.MissingOperators)
	}
}

func Test_reconcileOperatorValidation_skipCredNoCM(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1beta1.AddToScheme(scheme)
	skip := skipRestoreStr
	restore := &v1beta1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"},
		Spec:       v1beta1.RestoreSpec{VeleroCredentialsBackupName: &skip},
	}
	r := &RestoreReconciler{
		Client:     fake.NewClientBuilder().WithScheme(scheme).WithObjects(restore).Build(),
		KubeClient: k8sfake.NewSimpleClientset(),
	}

	_, proceed, err := r.reconcileOperatorValidation(ctx, restore)
	if err != nil || !proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationSkipped {
		t.Fatalf("state=%s", restore.Status.OperatorValidation.State)
	}
}

// Test_reconcileOperatorValidation_skipCredDoesNotRetainPriorBackupIdentity guards
// against a CodeRabbit-found regression: a cluster-local (credentials "skip") validation
// outcome must not retain whatever concrete backup name was recorded before credentials
// moved to "skip" (e.g. from a prior Failed probe against backup "A"). Retaining "A"
// here would let reconcileOperatorListProbe's same-backup short-circuit
// (st.BackupName == credName) see a name "match" if credentials later move back to "A",
// skipping re-validation of a backup that was never actually probed.
func Test_reconcileOperatorValidation_skipCredDoesNotRetainPriorBackupIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1beta1.AddToScheme(scheme)
	skip := skipRestoreStr
	restore := &v1beta1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"},
		Spec:       v1beta1.RestoreSpec{VeleroCredentialsBackupName: &skip},
		Status: v1beta1.RestoreStatus{
			OperatorValidation: &v1beta1.OperatorValidationStatus{
				State: v1beta1.OperatorValidationFailed, BackupName: "acm-credentials-schedule-A",
			},
		},
	}
	r := &RestoreReconciler{
		Client:     fake.NewClientBuilder().WithScheme(scheme).WithObjects(restore).Build(),
		KubeClient: k8sfake.NewSimpleClientset(),
	}

	_, proceed, err := r.reconcileOperatorValidation(ctx, restore)
	if err != nil || !proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationSkipped {
		t.Fatalf("state=%s", restore.Status.OperatorValidation.State)
	}
	if restore.Status.OperatorValidation.BackupName != unresolvedBackupNamePlaceholder {
		t.Fatalf("expected the stale backup identity to be cleared to %q, got %q",
			unresolvedBackupNamePlaceholder, restore.Status.OperatorValidation.BackupName)
	}
}

// Test_reconcileOperatorValidation_skipCredUsesMappedNamespace guards against a
// SonarQube-found regression: the "skip" credentials path must read the inventory
// ConfigMap from operatorListTargetNamespace(restore), the same mapped namespace the
// probe path and createNewOperatorListProbe already use - not restore.Namespace
// directly. Otherwise, with spec.namespaceMapping in effect, a real inventory sitting in
// the mapped namespace is missed (NotFound) and the restore proceeds unvalidated
// (Skipped) instead of actually being checked.
func Test_reconcileOperatorValidation_skipCredUsesMappedNamespace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1beta1.AddToScheme(scheme)
	skip := skipRestoreStr
	crdName := "postgresclusters.postgres-operator.crunchydata.com"
	cm := operatorInventoryConfigMap(`- package: crunchy-postgres
  namespace: backup-ns
  csv: crunchy.v1
  crds:
    - ` + crdName)
	cm.Name = v1beta1.HubRequiredOperatorsConfigMapName
	cm.Namespace = "mapped-ns"
	restore := &v1beta1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"},
		Spec: v1beta1.RestoreSpec{
			VeleroCredentialsBackupName: &skip,
			NamespaceMapping:            map[string]string{"backup-ns": "mapped-ns"},
		},
	}
	csv := newOLMCSV("crunchy.v1", "backup-ns", crdName)
	crd := newEstablishedCRD(crdName)
	r := &RestoreReconciler{
		Client:        fake.NewClientBuilder().WithScheme(scheme).WithObjects(restore).Build(),
		KubeClient:    k8sfake.NewSimpleClientset(cm),
		DynamicClient: newOLMDynamicClient(csv, crd),
	}

	_, proceed, err := r.reconcileOperatorValidation(ctx, restore)
	if err != nil || !proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationPassed {
		t.Fatalf("expected a Passed validation reading the ConfigMap from the mapped namespace, got %+v",
			restore.Status.OperatorValidation)
	}
}

func Test_reconcileOperatorValidation_bypass(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	restore := &v1beta1.Restore{Spec: v1beta1.RestoreSpec{IgnoreOpValidation: true}}
	r := &RestoreReconciler{}
	_, proceed, err := r.reconcileOperatorValidation(ctx, restore)
	if err != nil || !proceed || restore.Status.OperatorValidation.State != v1beta1.OperatorValidationBypassed {
		t.Fatalf("proceed=%v err=%v st=%+v", proceed, err, restore.Status.OperatorValidation)
	}
}
