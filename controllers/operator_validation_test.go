/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package controllers

import (
	"testing"

	v1beta1 "github.com/stolostron/cluster-backup-operator/api/v1beta1"
	veleroapi "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

func Test_parseOperatorInventoryConfigMap(t *testing.T) {
	t.Parallel()
	cm := &corev1.ConfigMap{
		Data: map[string]string{
			"schemaVersion": "1",
			"operators": `- package: crunchy-postgres
  namespace: openshift-operators
  channel: v5
  csv: crunchy-postgres-operator.v5.6.0
  crds:
    - postgresclusters.postgres-operator.crunchydata.com`,
		},
	}
	records, schema, err := parseOperatorInventoryConfigMap(cm)
	if err != nil {
		t.Fatalf("parseOperatorInventoryConfigMap: %v", err)
	}
	if schema != "1" {
		t.Fatalf("schema = %q", schema)
	}
	if len(records) != 1 || records[0].Package != "crunchy-postgres" {
		t.Fatalf("records = %+v", records)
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
	restore.Status.OperatorValidation = &v1beta1.OperatorValidationStatus{
		State: v1beta1.OperatorValidationPassed,
	}
	if !operatorValidationAllowsHubRestore(restore) {
		t.Fatal("expected true when passed")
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
		},
	}
	got := getLatestVeleroRestores(list, acm)
	if len(got) != 0 {
		t.Fatalf("expected probe to be excluded, got %d restores", len(got))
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
}
