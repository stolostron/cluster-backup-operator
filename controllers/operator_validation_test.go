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
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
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
	if !metaIsNoMatch(errors.New("no matches for kind Subscription")) {
		t.Fatal("expected no match error")
	}
	if metaIsNoMatch(errors.New("connection refused")) {
		t.Fatal("unexpected match")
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
			return true, nil, errors.New(`no matches for kind "Subscription" in version "operators.coreos.com/v1alpha1"`)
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
	r := &RestoreReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(restore).Build()}

	_, proceed, err := r.reconcileOperatorValidation(ctx, restore)
	if err != nil || !proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationSkipped {
		t.Fatalf("state=%s", restore.Status.OperatorValidation.State)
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

func newSyncReconciler(t *testing.T, objects ...client.Object) *RestoreReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1beta1.AddToScheme(scheme)
	_ = veleroapi.AddToScheme(scheme)
	return &RestoreReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(),
		Scheme: scheme,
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

// probePhaseFixture returns the shared credentials backup / probe name / restore
// builder used by the reconcileOperatorListProbe phase-transition tests below.
func probePhaseFixture() (
	backup *veleroapi.Backup,
	probeName string,
	newRestore func() *v1beta1.Restore,
) {
	credName := "acm-credentials-schedule-20260101000000"
	backup = completedCredentialsBackup(credName, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	probeName = operatorListProbeName("r1", credName)
	newRestore = func() *v1beta1.Restore {
		return &v1beta1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"}}
	}
	return backup, probeName, newRestore
}

func Test_reconcileOperatorListProbe_phaseTransitions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	backup, probeName, newRestore := probePhaseFixture()

	t.Run("New/InProgress keeps waiting", func(t *testing.T) {
		probe := &veleroapi.Restore{
			ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns"},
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
			ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns"},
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
	})
}

// Test_reconcileOperatorListProbe_phaseTransitions_completed is split out from
// Test_reconcileOperatorListProbe_phaseTransitions to stay under the funlen limit.
func Test_reconcileOperatorListProbe_phaseTransitions_completed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	backup, probeName, newRestore := probePhaseFixture()

	t.Run("PartiallyFailed with a valid ConfigMap validates", func(t *testing.T) {
		probe := &veleroapi.Restore{
			ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns"},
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

// Test_reconcileOperatorListProbe_completedSkipShortCircuits is split out from
// Test_reconcileOperatorListProbe_phaseTransitions_completed to stay under the funlen limit.
func Test_reconcileOperatorListProbe_completedSkipShortCircuits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	backup, probeName, newRestore := probePhaseFixture()

	probe := &veleroapi.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns"},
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
		ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns"},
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
	return &RestoreReconciler{Client: interceptor.NewClient(base, funcs), Scheme: scheme}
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

func Test_reconcileOperatorListProbe_completedConfigMapReadErrorIsActionable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	backup, probeName, newRestore := probePhaseFixture()
	probe := &veleroapi.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns"},
		Status:     veleroapi.RestoreStatus{Phase: veleroapi.RestorePhaseCompleted},
	}
	restore := newRestore()
	getErr := errors.New("etcd unavailable")
	r := newInterceptedSyncReconciler(t, interceptor.Funcs{
		Get: func(
			ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
		) error {
			if _, ok := obj.(*corev1.ConfigMap); ok {
				return getErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}, restore, backup, probe)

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
		ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "backup-ns"},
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

func Test_reconcileOperatorValidation_nonSyncTrustsClusterConfigMap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	latest := latestBackupStr
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: v1beta1.HubRequiredOperatorsConfigMapName, Namespace: "backup-ns"},
		Data:       map[string]string{"schemaVersion": operatorInventorySchemaVersion, "operators": "[]"},
	}
	restore := &v1beta1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"},
		Spec:       v1beta1.RestoreSpec{VeleroCredentialsBackupName: &latest},
	}
	r := newSyncReconciler(t, restore, cm)

	_, proceed, err := r.reconcileOperatorValidation(ctx, restore)
	if err != nil || !proceed {
		t.Fatalf("proceed=%v err=%v", proceed, err)
	}
	if restore.Status.OperatorValidation.State != v1beta1.OperatorValidationSkipped {
		t.Fatalf("state=%+v", restore.Status.OperatorValidation)
	}

	veleroRestores := &veleroapi.RestoreList{}
	if err := r.List(ctx, veleroRestores, client.InNamespace("backup-ns")); err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(veleroRestores.Items) != 0 {
		t.Fatalf("expected no probe restore for a one-shot restore with an existing ConfigMap, got %+v",
			veleroRestores.Items)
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

// erroringConfigMapGetClient wraps a fake client so Get on a ConfigMap fails
// with err, letting tests reach operatorValidationError's call sites without a
// real broken cluster.
func erroringConfigMapGetClient(base client.WithWatch, err error) client.WithWatch {
	return interceptor.NewClient(base, interceptor.Funcs{
		Get: func(
			ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
		) error {
			if _, ok := obj.(*corev1.ConfigMap); ok {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
}

// Test_reconcileOperatorValidation_configMapReadErrorsAreActionable verifies
// an unexpected ConfigMap read error (e.g. RBAC drift) surfaces as a clear
// Error status instead of a silently-retried raw error (see operatorValidationError).
func Test_reconcileOperatorValidation_configMapReadErrorsAreActionable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	latest := latestBackupStr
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
		{"credentials latest, non-sync", v1beta1.RestoreSpec{VeleroCredentialsBackupName: &latest}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			restore := &v1beta1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "backup-ns"}, Spec: tc.spec}
			base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(restore).Build()
			r := &RestoreReconciler{Client: erroringConfigMapGetClient(base, readErr)}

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
