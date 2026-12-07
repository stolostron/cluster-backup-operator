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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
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

func Test_operatorValidationAllowsHubRestore(t *testing.T) {
	t.Parallel()
	restore := &v1beta1.Restore{}
	if operatorValidationAllowsHubRestore(restore) {
		t.Fatal("expected false when no status")
	}
	restore.Spec.IgnoreOpValidation = true
	if !operatorValidationAllowsHubRestore(restore) {
		t.Fatal("expected true when ignoreOpValidation")
	}
	restore.Spec.IgnoreOpValidation = false
	for _, st := range []v1beta1.OperatorValidationState{
		v1beta1.OperatorValidationPassed,
		v1beta1.OperatorValidationSkipped,
		v1beta1.OperatorValidationBypassed,
	} {
		restore.Status.OperatorValidation = &v1beta1.OperatorValidationStatus{State: st}
		if !operatorValidationAllowsHubRestore(restore) {
			t.Fatalf("expected true for state %s", st)
		}
	}
	for _, st := range []v1beta1.OperatorValidationState{
		v1beta1.OperatorValidationFailed,
		v1beta1.OperatorValidationPending,
		v1beta1.OperatorValidationRestoringList,
	} {
		restore.Status.OperatorValidation = &v1beta1.OperatorValidationStatus{State: st}
		if operatorValidationAllowsHubRestore(restore) {
			t.Fatalf("expected false for state %s", st)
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

func Test_failOperatorValidation_setsPhase(t *testing.T) {
	t.Parallel()
	restore := &v1beta1.Restore{Status: v1beta1.RestoreStatus{Phase: v1beta1.RestorePhaseStarted}}
	failOperatorValidation(restore, "missing op", []string{"pkg (namespace ns)"})
	if restore.Status.Phase != v1beta1.RestorePhaseError {
		t.Fatalf("phase=%s", restore.Status.Phase)
	}
	restore.Status.Phase = v1beta1.RestorePhaseEnabled
	failOperatorValidation(restore, "missing op", nil)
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
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	nsEligible := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "openshift-operators"}}
	nsSkip := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "openshift-ingress"}}
	k8sClient := createFakeClient(scheme, nsEligible, nsSkip)

	sub := newOLMSubscription("sub1", "openshift-operators", "crunchy-postgres", "crunchy.v1")
	csv := newOLMCSV("crunchy.v1", "openshift-operators", "Succeeded", "postgresclusters.postgres-operator.crunchydata.com")
	dyn := newOLMDynamicClient(sub, csv)

	records, err := collectInstalledHubOperators(ctx, k8sClient, dyn)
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
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	nsSkip := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "openshift-monitoring"}}
	k8sClient := createFakeClient(scheme, nsSkip)
	dyn := newOLMDynamicClient()
	records, err := collectInstalledHubOperators(ctx, k8sClient, dyn)
	if err != nil || len(records) != 0 {
		t.Fatalf("records=%v err=%v", records, err)
	}
}

func Test_findMissingHubOperators(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	crdName := "postgresclusters.postgres-operator.crunchydata.com"
	csv := newOLMCSV("crunchy.v1", "openshift-operators", "Succeeded", crdName)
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

func Test_updateRequiredOperatorsConfigMap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	const backupNS = "open-cluster-management-backup"
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: backupNS}}
	k8sClient := createFakeClient(scheme, ns)

	sub := newOLMSubscription("sub1", backupNS, "my-op", "my-op.v1")
	csv := newOLMCSV("my-op.v1", backupNS, "Succeeded")
	dyn := newOLMDynamicClient(sub, csv)

	if err := updateRequiredOperatorsConfigMap(ctx, k8sClient, dyn, backupNS); err != nil {
		t.Fatalf("create: %v", err)
	}
	cm := &corev1.ConfigMap{}
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: v1beta1.HubRequiredOperatorsConfigMapName, Namespace: backupNS}, cm); err != nil {
		t.Fatalf("get cm: %v", err)
	}
	if cm.Labels[backupCredsClusterLabel] != v1beta1.HubRequiredOperatorsBackupLabelValue {
		t.Fatalf("labels=%v", cm.Labels)
	}

	if err := updateRequiredOperatorsConfigMap(ctx, k8sClient, dyn, backupNS); err != nil {
		t.Fatalf("update: %v", err)
	}
}

func Test_validateOperatorsFromConfigMap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1beta1.AddToScheme(scheme)

	crdName := "postgresclusters.postgres-operator.crunchydata.com"
	csv := newOLMCSV("crunchy.v1", "backup-ns", "Succeeded", crdName)
	crd := newEstablishedCRD(crdName)
	dyn := newOLMDynamicClient(csv, crd)
	r := &RestoreReconciler{Client: createFakeClient(scheme), DynamicClient: dyn}

	t.Run("pass", func(t *testing.T) {
		restore := &v1beta1.Restore{ObjectMeta: metav1.ObjectMeta{Namespace: "backup-ns"}}
		cm := operatorInventoryConfigMap(`- package: crunchy-postgres
  namespace: backup-ns
  csv: crunchy.v1
  crds:
    - postgresclusters.postgres-operator.crunchydata.com`)
		_, proceed, err := r.validateOperatorsFromConfigMap(ctx, restore, cm)
		if err != nil || !proceed || restore.Status.OperatorValidation.State != v1beta1.OperatorValidationPassed {
			t.Fatalf("proceed=%v err=%v st=%+v", proceed, err, restore.Status.OperatorValidation)
		}
	})
	t.Run("skip empty inventory", func(t *testing.T) {
		restore := &v1beta1.Restore{}
		cm := operatorInventoryConfigMap("[]")
		_, proceed, err := r.validateOperatorsFromConfigMap(ctx, restore, cm)
		if err != nil || !proceed || restore.Status.OperatorValidation.State != v1beta1.OperatorValidationSkipped {
			t.Fatalf("proceed=%v err=%v st=%+v", proceed, err, restore.Status.OperatorValidation)
		}
	})
	t.Run("fail missing csv", func(t *testing.T) {
		restore := &v1beta1.Restore{Status: v1beta1.RestoreStatus{Phase: v1beta1.RestorePhaseStarted}}
		cm := operatorInventoryConfigMap(`- package: crunchy-postgres
  namespace: backup-ns
  csv: absent.v1`)
		res, proceed, err := r.validateOperatorsFromConfigMap(ctx, restore, cm)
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

func Test_operatorValidationFailureResult(t *testing.T) {
	t.Parallel()
	res := operatorValidationFailureResult(&v1beta1.Restore{})
	if res.RequeueAfter != failureInterval {
		t.Fatalf("requeue=%v", res.RequeueAfter)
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

func newOLMCSV(name, ns, phase string, crds ...string) *unstructured.Unstructured {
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
			"phase": phase,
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