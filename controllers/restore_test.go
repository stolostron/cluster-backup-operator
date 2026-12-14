/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

//nolint:funlen
package controllers

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	v1beta1 "github.com/stolostron/cluster-backup-operator/api/v1beta1"
	veleroapi "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

// Test_isVeleroRestoreFinished tests the detection of completed Velero restore operations.
//
// This test validates the logic that determines whether a Velero restore has finished,
// which is essential for coordinating multi-step restore workflows.
//
// Test Coverage:
// - Nil restore handling (no restore object)
// - Completed restore detection (phase: completed)
// - Non-completed restore detection (phase: in-progress)
// - Various Velero restore phase states
//
// Test Scenarios:
// - No velero restore object provided
// - Finished restore with completed phase
// - Not finished restore with in-progress phase
//
// Implementation Details:
// - Uses Velero API types for realistic test scenarios
// - Tests various restore phase states
// - Validates proper null/nil handling
//
// Business Logic:
// This function is critical for restore orchestration, allowing the controller
// to determine when individual Velero restore operations have completed so
// it can proceed with subsequent restore steps or finalization.
func Test_isVeleroRestoreFinished(t *testing.T) {
	type args struct {
		restore *veleroapi.Restore
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			name: "No velero restore",
			args: args{
				restore: nil,
			},
			want: false,
		},
		{
			name: "empty phase",
			args: args{
				restore: &veleroapi.Restore{
					Status: veleroapi.RestoreStatus{Phase: ""},
				},
			},
			want: false,
		},
		{
			name: "Completed",
			args: args{
				restore: &veleroapi.Restore{
					Status: veleroapi.RestoreStatus{
						Phase: veleroapi.RestorePhaseCompleted,
					},
				},
			},
			want: true,
		},
		{
			name: "PartiallyFailed",
			args: args{
				restore: &veleroapi.Restore{
					Status: veleroapi.RestoreStatus{
						Phase: veleroapi.RestorePhasePartiallyFailed,
					},
				},
			},
			want: true,
		},
		{
			name: "Failed",
			args: args{
				restore: &veleroapi.Restore{
					Status: veleroapi.RestoreStatus{
						Phase: veleroapi.RestorePhaseFailed,
					},
				},
			},
			want: true,
		},
		{
			name: "FailedValidation",
			args: args{
				restore: &veleroapi.Restore{
					Status: veleroapi.RestoreStatus{
						Phase: veleroapi.RestorePhaseFailedValidation,
					},
				},
			},
			want: true,
		},
		{
			name: "InProgress not finished",
			args: args{
				restore: &veleroapi.Restore{
					Status: veleroapi.RestoreStatus{
						Phase: veleroapi.RestorePhaseInProgress,
					},
				},
			},
			want: false,
		},
		{
			name: "New not finished",
			args: args{
				restore: &veleroapi.Restore{
					Status: veleroapi.RestoreStatus{
						Phase: veleroapi.RestorePhaseNew,
					},
				},
			},
			want: false,
		},
		{
			name: "Finalizing not finished",
			args: args{
				restore: &veleroapi.Restore{
					Status: veleroapi.RestoreStatus{
						Phase: veleroapi.RestorePhaseFinalizing,
					},
				},
			},
			want: false,
		},
		{
			name: "WaitingForPluginOperations not finished",
			args: args{
				restore: &veleroapi.Restore{
					Status: veleroapi.RestoreStatus{
						Phase: veleroapi.RestorePhaseWaitingForPluginOperations,
					},
				},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isVeleroRestoreFinished(tt.args.restore); got != tt.want {
				t.Errorf("isVeleroRestoreFinished() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Test_isVeleroRestoreRunning tests the detection of active Velero restore operations.
//
// This test validates the logic that determines whether a Velero restore is currently
// running, which is critical for preventing concurrent restore conflicts.
//
// Test Coverage:
// - Nil restore handling (no restore object)
// - Active restore detection (phase: new)
// - Inactive restore detection (phase: failed)
// - Various Velero restore phase states
//
// Test Scenarios:
// - No velero restore object provided
// - New velero restore (considered running)
// - Failed velero restore (not running)
//
// Implementation Details:
// - Uses Velero API types for realistic test scenarios
// - Tests different restore phase states
// - Validates proper null/nil handling
//
// Business Logic:
// This function prevents restore conflicts by ensuring only one restore
// operation runs at a time, maintaining data integrity and preventing
// resource conflicts during restore operations.
func Test_isVeleroRestoreRunning(t *testing.T) {
	type args struct {
		restore *veleroapi.Restore
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			name: "No velero restore",
			args: args{
				restore: nil,
			},
		},
		{
			name: "New velero restore",
			args: args{
				restore: &veleroapi.Restore{
					Status: veleroapi.RestoreStatus{
						Phase: veleroapi.RestorePhaseNew,
					},
				},
			},
			want: true,
		},
		{
			name: "Failed velero restore",
			args: args{
				restore: &veleroapi.Restore{
					Status: veleroapi.RestoreStatus{
						Phase: veleroapi.RestorePhaseFailed,
					},
				},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isVeleroRestoreRunning(tt.args.restore); got != tt.want {
				t.Errorf("isVeleroRestoreRunning() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Test_isValidSyncOptions tests validation of sync operation configuration settings.
//
// This test validates the sync configuration validation logic that ensures
// proper setup for continuous restore synchronization with new backups.
//
// Test Coverage:
// - Skip-all configuration validation (should be invalid)
// - Missing backup name validation
// - Credential backup name validation (must be "skip" or "latest")
// - Resource backup name validation (must be "latest")
// - Sync flag requirement validation
// - Valid sync configuration scenarios
//
// Test Scenarios:
// - Skip all backups (invalid sync config)
// - No backup name provided (invalid)
// - Credentials with specific backup name (invalid for sync)
// - Resources set to skip (invalid for sync)
// - No sync flag enabled (invalid)
// - Valid sync configuration
//
// Implementation Details:
// - Uses predefined constants for "skip" and "latest" values
// - Tests various backup name combinations
// - Validates sync flag requirements
// - Uses ACM restore builder for realistic configurations
//
// Business Logic:
// Sync operations require specific backup configurations to work correctly.
// This validation ensures that only valid sync configurations are accepted,
// preventing misconfigured sync operations that could cause data inconsistencies.
func Test_isValidSyncOptions(t *testing.T) {
	skipRestore := "skip"
	latestBackup := "latest"
	backupName := "acm-managed-clusters-schedule-111"
	type args struct {
		restore *v1beta1.Restore
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			name: "Skip all",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					cleanupBeforeRestore(v1beta1.CleanupTypeNone).syncRestoreWithNewBackups(true).
					veleroManagedClustersBackupName(skipRestore).
					veleroCredentialsBackupName(skipRestore).
					veleroResourcesBackupName(skipRestore).object,
			},
			want: false,
		},
		{
			name: "No backup name",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					cleanupBeforeRestore(v1beta1.CleanupTypeNone).syncRestoreWithNewBackups(true).object,
			},
			want: false,
		},
		{
			name: "Credentials should be set to skip or latest",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					cleanupBeforeRestore(v1beta1.CleanupTypeAll).syncRestoreWithNewBackups(true).
					veleroManagedClustersBackupName(skipRestore).
					veleroCredentialsBackupName(backupName).
					veleroResourcesBackupName(latestBackup).object,
			},
			want: false,
		},
		{
			name: "Resources should be set to latest",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).syncRestoreWithNewBackups(true).
					veleroManagedClustersBackupName(skipRestore).
					veleroCredentialsBackupName(latestBackup).
					veleroResourcesBackupName(skipRestore).object,
			},
			want: false,
		},
		{
			name: "InValid config, no sync",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(skipRestore).
					veleroCredentialsBackupName(latestBackup).
					veleroResourcesBackupName(latestBackup).object,
			},
			want: false,
		},
		{
			name: "Valid config",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					syncRestoreWithNewBackups(true).
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(skipRestore).
					veleroCredentialsBackupName(latestBackup).
					veleroResourcesBackupName(latestBackup).object,
			},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, msg := isValidSyncOptions(tt.args.restore); got != tt.want {
				t.Errorf("failed test %s isValidSyncOptions() = %v, want %v, message: %s", tt.name, got, tt.want, msg)
			}
		})
	}
}

// Test_isSkipAllRestores tests detection of skip-all restore configuration.
//
// This test validates the logic that determines when all restore operations
// should be skipped, which is useful for sync operations that only monitor
// without performing actual restores.
//
// Test Coverage:
// - All backup types set to "skip" (should return true)
// - Mixed backup configurations with some skipped
// - Latest backup configurations (should return false)
// - Various combinations of skip/latest/specific backup names
//
// Test Scenarios:
// - Skip all backup types (managed clusters, credentials, resources)
// - Mixed configuration with some skipped and some using latest
// - All latest backup configuration
// - Combinations of skip, latest, and specific backup names
//
// Implementation Details:
// - Uses predefined constants for "skip" and "latest" values
// - Tests various backup name combinations
// - Uses ACM restore builder for realistic configurations
// - Validates different backup type combinations
//
// Business Logic:
// This function is essential for sync operations where monitoring is needed
// but actual restore operations should be skipped. It helps determine when
// a restore configuration is set to skip all operations, allowing the
// controller to handle these cases appropriately.
func Test_isSkipAllRestores(t *testing.T) {
	skipRestore := "skip"
	latestBackup := "latest"
	type args struct {
		restore *v1beta1.Restore
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			name: "Skip all",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					cleanupBeforeRestore(v1beta1.CleanupTypeNone).
					veleroManagedClustersBackupName(skipRestore).
					veleroCredentialsBackupName(skipRestore).
					veleroResourcesBackupName(skipRestore).object,
			},
			want: true,
		},
		{
			name: "No backup name",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					object,
			},
			want: true,
		},
		{
			name: "Do not skip all",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(skipRestore).
					veleroCredentialsBackupName(latestBackup).
					veleroResourcesBackupName(latestBackup).object,
			},
			want: false,
		},
		{
			name: "Managed clusters name is not skip",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(latestBackup).
					veleroCredentialsBackupName(latestBackup).
					veleroResourcesBackupName(latestBackup).object,
			},
			want: false,
		},
		{
			name: "Resources is not skip",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					cleanupBeforeRestore(v1beta1.CleanupTypeNone).
					veleroManagedClustersBackupName(skipRestore).
					veleroCredentialsBackupName(skipRestore).
					veleroResourcesBackupName(latestBackup).object,
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isSkipAllRestores(tt.args.restore); got != tt.want {
				t.Errorf("isSkipAllRestores() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Test_sendResults tests the notification and result reporting functionality for restore operations.
//
// This test validates the result reporting logic that sends restore operation
// outcomes to external systems or logs for monitoring and alerting purposes.
//
// Test Coverage:
// - Successful restore result reporting
// - Error condition result reporting
// - Sync restore configurations with different phases
// - Result handling for various restore states
//
// Test Scenarios:
// - Try restore again (enabled phase with sync interval)
// - Skip restore again (finished phase with skip configuration)
// - Different sync configurations and cleanup settings
// - Various restore phases and error conditions
//
// Implementation Details:
// - Uses sync restore configurations for testing
// - Tests both success and failure scenarios
// - Validates proper error handling and reporting
// - Uses realistic restore objects with sync settings
//
// Business Logic:
// Result reporting is crucial for monitoring restore operations and
// providing feedback to users and monitoring systems about restore
// success or failure, enabling proper operational awareness and
// determining when to retry or skip future restore attempts.
func Test_sendResults(t *testing.T) {
	skipRestore := "skip"
	type args struct {
		restore *v1beta1.Restore
		err     error
	}
	tests := []struct {
		name string
		args args
		want error
	}{
		{
			name: "Try restore again",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					syncRestoreWithNewBackups(true).
					restoreSyncInterval(metav1.Duration{Duration: time.Minute * 15}).
					cleanupBeforeRestore(v1beta1.CleanupTypeNone).
					veleroManagedClustersBackupName(skipRestore).
					veleroCredentialsBackupName(skipRestore).
					veleroResourcesBackupName(skipRestore).
					phase(v1beta1.RestorePhaseEnabled).object,

				err: nil,
			},
			want: nil,
		},
		{
			name: "Skip restore again",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					syncRestoreWithNewBackups(true).
					cleanupBeforeRestore(v1beta1.CleanupTypeNone).
					veleroManagedClustersBackupName(skipRestore).
					veleroCredentialsBackupName(skipRestore).
					veleroResourcesBackupName(skipRestore).
					phase(v1beta1.RestorePhaseFinished).object,

				err: nil,
			},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := sendResult(tt.args.restore, tt.args.err); err != tt.want {
				t.Errorf("isSkipAllRestores() = %v, want %v", err, tt.want)
			}
		})
	}
}

// Test_updateRestoreStatus tests the restore status update logic including
// the conversion of RestorePhaseError to RestorePhaseEnabledError for sync restores.
//
// This test validates that when a restore with valid sync options encounters an error,
// the status is set to RestorePhaseEnabledError instead of RestorePhaseError.
//
// Test Coverage:
// - Error status for non-sync restore -> RestorePhaseError
// - Error status for sync restore with valid options -> RestorePhaseEnabledError
// - Error status for sync restore with invalid options -> RestorePhaseError
// - Non-error status for sync restore -> unchanged
// - Completion timestamp for Finished / FinishedWithErrors only (not Error — recoverable)
//
// Business Logic:
// Sync restores that encounter errors should be set to EnabledError state
// so they can recover when new backups become available, unlike regular
// restores which move to Error state (terminal).
func Test_updateRestoreStatus(t *testing.T) {
	skipRestore := "skip"
	latestBackupStr := "latest"

	tests := []struct {
		name             string
		inputStatus      v1beta1.RestorePhase
		inputMessage     string
		restore          *v1beta1.Restore
		expectedPhase    v1beta1.RestorePhase
		expectedMessage  string
		expectCompletion bool
		description      string
	}{
		{
			name:         "Error status for non-sync restore becomes RestorePhaseError",
			inputStatus:  v1beta1.RestorePhaseError,
			inputMessage: "restore failed",
			restore: createACMRestore("test-restore", "test-ns").
				syncRestoreWithNewBackups(false).
				veleroManagedClustersBackupName(latestBackupStr).
				veleroCredentialsBackupName(latestBackupStr).
				veleroResourcesBackupName(latestBackupStr).object,
			expectedPhase:    v1beta1.RestorePhaseError,
			expectedMessage:  "restore failed",
			expectCompletion: false,
			description:      "Non-sync restore error should be RestorePhaseError",
		},
		{
			name:         "Error status for sync restore with valid options becomes RestorePhaseEnabledError",
			inputStatus:  v1beta1.RestorePhaseError,
			inputMessage: "velero restore failed",
			restore: createACMRestore("test-restore", "test-ns").
				syncRestoreWithNewBackups(true).
				veleroManagedClustersBackupName(skipRestore).
				veleroCredentialsBackupName(latestBackupStr).
				veleroResourcesBackupName(latestBackupStr).object,
			expectedPhase:    v1beta1.RestorePhaseEnabledError,
			expectedMessage:  "velero restore failed",
			expectCompletion: false, // EnabledError is not terminal - can recover on next sync
			description:      "Sync restore error with valid options should be RestorePhaseEnabledError (line 180)",
		},
		{
			name:         "Error status for sync restore with invalid options becomes RestorePhaseError",
			inputStatus:  v1beta1.RestorePhaseError,
			inputMessage: "invalid configuration",
			restore: createACMRestore("test-restore", "test-ns").
				syncRestoreWithNewBackups(true).
				veleroManagedClustersBackupName(latestBackupStr). // invalid: should be skip or latest
				veleroCredentialsBackupName(skipRestore).         // invalid: should be latest
				veleroResourcesBackupName(skipRestore).object,    // invalid: should be latest
			expectedPhase:    v1beta1.RestorePhaseError,
			expectedMessage:  "invalid configuration",
			expectCompletion: false,
			description:      "Sync restore with invalid options should be RestorePhaseError",
		},
		{
			name:         "Finished status remains unchanged",
			inputStatus:  v1beta1.RestorePhaseFinished,
			inputMessage: "restore completed successfully",
			restore: createACMRestore("test-restore", "test-ns").
				syncRestoreWithNewBackups(true).
				veleroManagedClustersBackupName(skipRestore).
				veleroCredentialsBackupName(latestBackupStr).
				veleroResourcesBackupName(latestBackupStr).object,
			expectedPhase:    v1beta1.RestorePhaseFinished,
			expectedMessage:  "restore completed successfully",
			expectCompletion: true,
			description:      "Finished status should remain unchanged",
		},
		{
			name:         "Running status remains unchanged and no completion timestamp",
			inputStatus:  v1beta1.RestorePhaseRunning,
			inputMessage: "restore in progress",
			restore: createACMRestore("test-restore", "test-ns").
				syncRestoreWithNewBackups(true).
				veleroManagedClustersBackupName(skipRestore).
				veleroCredentialsBackupName(latestBackupStr).
				veleroResourcesBackupName(latestBackupStr).object,
			expectedPhase:    v1beta1.RestorePhaseRunning,
			expectedMessage:  "restore in progress",
			expectCompletion: false,
			description:      "Running status should not set completion timestamp",
		},
		{
			name:         "FinishedWithErrors status sets completion timestamp",
			inputStatus:  v1beta1.RestorePhaseFinishedWithErrors,
			inputMessage: "restore completed with errors",
			restore: createACMRestore("test-restore", "test-ns").
				syncRestoreWithNewBackups(false).
				veleroManagedClustersBackupName(latestBackupStr).
				veleroCredentialsBackupName(latestBackupStr).
				veleroResourcesBackupName(latestBackupStr).object,
			expectedPhase:    v1beta1.RestorePhaseFinishedWithErrors,
			expectedMessage:  "restore completed with errors",
			expectCompletion: true,
			description:      "FinishedWithErrors should set completion timestamp",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Clear any existing completion timestamp
			tt.restore.Status.CompletionTimestamp = nil

			// Call the function with a discard logger (no output needed for unit test)
			updateRestoreStatus(logr.Discard(), tt.inputStatus, tt.inputMessage, tt.restore)

			// Verify the phase
			if tt.restore.Status.Phase != tt.expectedPhase {
				t.Errorf("%s: updateRestoreStatus() phase = %v, want %v",
					tt.description, tt.restore.Status.Phase, tt.expectedPhase)
			}

			// Verify the message
			if tt.restore.Status.LastMessage != tt.expectedMessage {
				t.Errorf("%s: updateRestoreStatus() message = %q, want %q",
					tt.description, tt.restore.Status.LastMessage, tt.expectedMessage)
			}

			// Verify completion timestamp
			if tt.expectCompletion {
				if tt.restore.Status.CompletionTimestamp == nil {
					t.Errorf("%s: updateRestoreStatus() expected completion timestamp to be set, but it's nil",
						tt.description)
				}
			} else {
				if tt.restore.Status.CompletionTimestamp != nil {
					t.Errorf("%s: updateRestoreStatus() expected completion timestamp to be nil, but it's set",
						tt.description)
				}
			}
		})
	}
}

// Test_getLatestVeleroRestores tests the filtering logic that ensures only
// the latest/current velero restores are evaluated for restore status.
//
// This test validates the core filtering mechanism that prevents old or failed
// velero restores from affecting the current restore status, which is critical
// for sync mode where new velero restores are created periodically.
//
// Test Coverage:
// - Nil velero restore list handling
// - Empty velero restore list handling
// - No restore names tracked in status (initial state) - returns all restores
// - Single restore type tracked - filters correctly
// - Multiple restore types tracked - filters all correctly
// - All restore types tracked (managed clusters, resources, generic, credentials)
// - Mix of tracked and untracked restores - only returns tracked ones
// - Old/failed restores mixed with new ones - correctly filters old ones out
//
// Business Logic:
// This filtering is essential for sync restore mode, where the operator creates
// new velero restores when new backups are available. Without filtering, old
// failed restores would continue to set the restore phase to error even after
// new successful restores have been created.
func Test_getLatestVeleroRestores(t *testing.T) {
	type args struct {
		veleroRestoreList *veleroapi.RestoreList
		restore           *v1beta1.Restore
	}
	tests := []struct {
		name         string
		args         args
		wantCount    int
		wantRestores []string // names of expected restores in result
		description  string
	}{
		{
			name: "Nil velero restore list returns empty",
			args: args{
				veleroRestoreList: nil,
				restore: createACMRestore("test-restore", "test-ns").
					veleroCredentialsRestoreName("creds-restore").object,
			},
			wantCount:    0,
			wantRestores: []string{},
			description:  "Should return empty slice when velero restore list is nil",
		},
		{
			name: "Empty velero restore list returns empty",
			args: args{
				veleroRestoreList: &veleroapi.RestoreList{
					Items: []veleroapi.Restore{},
				},
				restore: createACMRestore("test-restore", "test-ns").
					veleroCredentialsRestoreName("creds-restore").object,
			},
			wantCount:    0,
			wantRestores: []string{},
			description:  "Should return empty slice when velero restore list is empty",
		},
		{
			name: "No restore names in status (initial state) returns all restores",
			args: args{
				veleroRestoreList: &veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						{
							ObjectMeta: metav1.ObjectMeta{Name: "restore-1"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "restore-2"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "restore-3"},
						},
					},
				},
				restore: createACMRestore("test-restore", "test-ns").object,
			},
			wantCount:    3,
			wantRestores: []string{"restore-1", "restore-2", "restore-3"},
			description:  "Should return all restores when no restore names are tracked in status (initial creation)",
		},
		{
			name: "Single restore type tracked filters correctly",
			args: args{
				veleroRestoreList: &veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						{
							ObjectMeta: metav1.ObjectMeta{Name: "creds-restore"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "old-restore"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "another-old-restore"},
						},
					},
				},
				restore: createACMRestore("test-restore", "test-ns").
					veleroCredentialsRestoreName("creds-restore").object,
			},
			wantCount:    1,
			wantRestores: []string{"creds-restore"},
			description:  "Should only return the tracked credentials restore",
		},
		{
			name: "Multiple restore types tracked filters all correctly",
			args: args{
				veleroRestoreList: &veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						{
							ObjectMeta: metav1.ObjectMeta{Name: "creds-restore"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "resources-restore"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "old-restore-1"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "old-restore-2"},
						},
					},
				},
				restore: createACMRestore("test-restore", "test-ns").
					veleroCredentialsRestoreName("creds-restore").
					veleroResourcesRestoreName("resources-restore").object,
			},
			wantCount:    2,
			wantRestores: []string{"creds-restore", "resources-restore"},
			description:  "Should return both tracked restores and ignore old ones",
		},
		{
			name: "All restore types tracked - comprehensive filtering",
			args: args{
				veleroRestoreList: &veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						{
							ObjectMeta: metav1.ObjectMeta{Name: "managed-clusters-restore"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "resources-restore"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "generic-restore"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "creds-restore"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "old-failed-restore"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "another-old-restore"},
						},
					},
				},
				restore: createACMRestore("test-restore", "test-ns").
					veleroManagedClustersRestoreName("managed-clusters-restore").
					veleroResourcesRestoreName("resources-restore").
					veleroGenericResourcesRestoreName("generic-restore").
					veleroCredentialsRestoreName("creds-restore").object,
			},
			wantCount: 4,
			wantRestores: []string{
				"managed-clusters-restore",
				"resources-restore",
				"generic-restore",
				"creds-restore",
			},
			description: "Should return all 4 tracked restores and filter out 2 old ones",
		},
		{
			name: "Sync mode scenario - new restores replace old failed ones",
			args: args{
				veleroRestoreList: &veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						// Old failed restores from previous sync cycle
						{
							ObjectMeta: metav1.ObjectMeta{Name: "creds-restore-old-failed"},
							Status: veleroapi.RestoreStatus{
								Phase: veleroapi.RestorePhaseFailed,
							},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "resources-restore-old-failed"},
							Status: veleroapi.RestoreStatus{
								Phase: veleroapi.RestorePhaseFailed,
							},
						},
						// New restores from current sync cycle
						{
							ObjectMeta: metav1.ObjectMeta{Name: "creds-restore-new"},
							Status: veleroapi.RestoreStatus{
								Phase: veleroapi.RestorePhaseCompleted,
							},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "resources-restore-new"},
							Status: veleroapi.RestoreStatus{
								Phase: veleroapi.RestorePhaseCompleted,
							},
						},
					},
				},
				restore: createACMRestore("test-restore", "test-ns").
					veleroCredentialsRestoreName("creds-restore-new").
					veleroResourcesRestoreName("resources-restore-new").object,
			},
			wantCount:    2,
			wantRestores: []string{"creds-restore-new", "resources-restore-new"},
			description:  "Should only return new successful restores, ignoring old failed ones",
		},
		{
			name: "No matching restores - all are old",
			args: args{
				veleroRestoreList: &veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						{
							ObjectMeta: metav1.ObjectMeta{Name: "old-restore-1"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "old-restore-2"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "old-restore-3"},
						},
					},
				},
				restore: createACMRestore("test-restore", "test-ns").
					veleroCredentialsRestoreName("current-creds-restore").
					veleroResourcesRestoreName("current-resources-restore").object,
			},
			wantCount:    0,
			wantRestores: []string{},
			description:  "Should return empty when none of the velero restores match the status",
		},
		{
			name: "Empty string restore names in status are ignored",
			args: args{
				veleroRestoreList: &veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						{
							ObjectMeta: metav1.ObjectMeta{Name: "creds-restore"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "other-restore"},
						},
					},
				},
				restore: createACMRestore("test-restore", "test-ns").
					veleroCredentialsRestoreName("creds-restore").
					veleroResourcesRestoreName("").        // empty string
					veleroGenericResourcesRestoreName(""). // empty string
					object,
			},
			wantCount:    1,
			wantRestores: []string{"creds-restore"},
			description:  "Should only track non-empty restore names",
		},
		{
			name: "Includes both regular and -active suffix restores from same batch",
			args: args{
				veleroRestoreList: &veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						{
							ObjectMeta: metav1.ObjectMeta{Name: "restore-acm-credentials-schedule-20260219150039"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "restore-acm-credentials-schedule-20260219150039-active"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "restore-acm-resources-generic-schedule-20260219150039-active"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "restore-acm-managed-clusters-schedule-20260219150039"},
						},
						{
							ObjectMeta: metav1.ObjectMeta{Name: "restore-acm-credentials-schedule-old-failed"},
						},
					},
				},
				restore: createACMRestore("test-restore", "test-ns").
					veleroCredentialsRestoreName("restore-acm-credentials-schedule-20260219150039").
					veleroGenericResourcesRestoreName("restore-acm-resources-generic-schedule-20260219150039-active").
					veleroManagedClustersRestoreName("restore-acm-managed-clusters-schedule-20260219150039").object,
			},
			wantCount: 4,
			wantRestores: []string{
				"restore-acm-credentials-schedule-20260219150039",
				"restore-acm-credentials-schedule-20260219150039-active",
				"restore-acm-resources-generic-schedule-20260219150039-active",
				"restore-acm-managed-clusters-schedule-20260219150039",
			},
			description: "Should include both regular credentials and credentials-active from same batch",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getLatestVeleroRestores(tt.args.veleroRestoreList, tt.args.restore)

			// Check count
			if len(got) != tt.wantCount {
				t.Errorf("%s: getLatestVeleroRestores() returned %d restores, want %d",
					tt.description, len(got), tt.wantCount)
			}

			// Check that all expected restores are present
			gotNames := make(map[string]bool)
			for _, restore := range got {
				gotNames[restore.Name] = true
			}

			for _, wantName := range tt.wantRestores {
				if !gotNames[wantName] {
					t.Errorf("%s: getLatestVeleroRestores() missing expected restore %q",
						tt.description, wantName)
				}
			}

			// Check that no unexpected restores are present
			for gotName := range gotNames {
				found := false
				for _, wantName := range tt.wantRestores {
					if gotName == wantName {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("%s: getLatestVeleroRestores() returned unexpected restore %q",
						tt.description, gotName)
				}
			}
		})
	}
}

// Test_setRestorePhase tests restore phase management and state transitions.
//
// This test validates the logic that determines and sets appropriate restore phases
// based on restore configuration and current Velero restore states.
//
// Test Coverage:
// - Phase transitions for skip-all configurations
// - Phase transitions for active restore configurations
// - Cleanup enablement logic during phase transitions
// - Empty restore list handling
// - Various restore phases and configurations
//
// Test Scenarios:
// - Empty restore list with skip-all config (should finish)
// - Empty restore list with active config (should start)
// - Various sync configurations and cleanup settings
// - Different initial phases and expected transitions
//
// Implementation Details:
// - Uses various restore configurations for comprehensive testing
// - Tests phase transition logic
// - Validates cleanup enablement flags
// - Uses realistic restore objects and Velero restore lists
//
// Business Logic:
// Phase management is critical for restore orchestration, ensuring that
// restores progress through appropriate states (started, running, finished)
// while triggering cleanup operations at the right times and handling
// sync operations correctly.
// Test_mainVeleroRestoreCount verifies that operator-validation probe restores
// (see isOperatorValidationVeleroRestore) are excluded from the count Reconcile
// uses to decide whether to initialize data restores - a probe restore being
// owned by the ACM Restore must not make Reconcile think data restores already
// exist.
func Test_mainVeleroRestoreCount(t *testing.T) {
	t.Parallel()

	probe := veleroapi.Restore{
		ObjectMeta: metav1.ObjectMeta{
			Name: "r1-operator-list-probe",
			Labels: map[string]string{
				operatorRestorePhaseLabel: operatorRestorePhaseValidationValue,
			},
		},
	}
	mainRestore := veleroapi.Restore{ObjectMeta: metav1.ObjectMeta{Name: "r1-creds-restore"}}

	if got := mainVeleroRestoreCount(veleroapi.RestoreList{}); got != 0 {
		t.Fatalf("empty list: got %d, want 0", got)
	}
	if got := mainVeleroRestoreCount(veleroapi.RestoreList{Items: []veleroapi.Restore{probe}}); got != 0 {
		t.Fatalf("probe-only list: got %d, want 0", got)
	}
	if got := mainVeleroRestoreCount(
		veleroapi.RestoreList{Items: []veleroapi.Restore{probe, mainRestore}},
	); got != 1 {
		t.Fatalf("probe+main list: got %d, want 1", got)
	}
}

// Test_phaseAfterWait guards against downgrading an already-Enabled sync restore to
// Started while Reconcile waits and retries (e.g. for operator validation to catch up to
// a newer backup): IsPhaseEnabled() gates whether the next reconcile still treats the
// restore as an ongoing sync, so losing it would stall sync restores for an extra cycle.
func Test_phaseAfterWait(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		phase v1beta1.RestorePhase
		want  v1beta1.RestorePhase
	}{
		{"Enabled stays Enabled", v1beta1.RestorePhaseEnabled, v1beta1.RestorePhaseEnabled},
		{"EnabledError stays EnabledError", v1beta1.RestorePhaseEnabledError, v1beta1.RestorePhaseEnabledError},
		{"empty phase becomes Started", "", v1beta1.RestorePhaseStarted},
		{"Started stays Started", v1beta1.RestorePhaseStarted, v1beta1.RestorePhaseStarted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			restore := &v1beta1.Restore{Status: v1beta1.RestoreStatus{Phase: tc.phase}}
			if got := phaseAfterWait(restore); got != tc.want {
				t.Fatalf("phaseAfterWait(%q) = %q, want %q", tc.phase, got, tc.want)
			}
		})
	}
}

func Test_setRestorePhase(t *testing.T) {
	skipRestore := "skip"
	latestBackupStr := "latest"
	type args struct {
		restore     *v1beta1.Restore
		restoreList *veleroapi.RestoreList
	}
	tests := []struct {
		name                 string
		args                 args
		wantPhase            v1beta1.RestorePhase
		wantCleanupOnEnabled bool
	}{
		{
			name: "Restore list empty and skip all, return finished phase",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					syncRestoreWithNewBackups(true).
					restoreSyncInterval(metav1.Duration{Duration: time.Minute * 15}).
					cleanupBeforeRestore(v1beta1.CleanupTypeNone).
					veleroManagedClustersBackupName(skipRestore).
					veleroCredentialsBackupName(skipRestore).
					veleroResourcesBackupName(skipRestore).
					phase(v1beta1.RestorePhaseRunning).object,

				restoreList: nil,
			},
			wantPhase:            v1beta1.RestorePhaseFinished,
			wantCleanupOnEnabled: false,
		},
		{
			name: "Restore list empty and NOT skip all, return finished RestorePhaseStarted",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					syncRestoreWithNewBackups(true).
					restoreSyncInterval(metav1.Duration{Duration: time.Minute * 15}).
					cleanupBeforeRestore(v1beta1.CleanupTypeNone).
					veleroManagedClustersBackupName(latestBackupStr).
					veleroCredentialsBackupName(skipRestore).
					veleroResourcesBackupName(skipRestore).
					phase(v1beta1.RestorePhaseRunning).object,

				restoreList: nil,
			},
			wantPhase:            v1beta1.RestorePhaseStarted,
			wantCleanupOnEnabled: false,
		},
		{
			name: "Restore phase is RestorePhaseEnabled and sync option, return wantCleanupOnEnabled is false",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					syncRestoreWithNewBackups(true).
					restoreSyncInterval(metav1.Duration{Duration: time.Minute * 15}).
					cleanupBeforeRestore(v1beta1.CleanupTypeNone).
					veleroManagedClustersBackupName(skipRestore).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).
					phase(v1beta1.RestorePhaseEnabled).object,

				restoreList: nil,
			},
			wantPhase:            v1beta1.RestorePhaseEnabled,
			wantCleanupOnEnabled: false,
		},
		{
			name: "Velero restore with empty Status.Phase is treated like New (ACM Started)",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					syncRestoreWithNewBackups(false).
					cleanupBeforeRestore(v1beta1.CleanupTypeNone).
					veleroManagedClustersBackupName(latestBackupStr).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).
					veleroCredentialsRestoreName("one-creds-restore").
					phase(v1beta1.RestorePhaseRunning).object,

				restoreList: &veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						{
							TypeMeta: metav1.TypeMeta{
								APIVersion: "velero/v1",
								Kind:       "Restore",
							},
							ObjectMeta: metav1.ObjectMeta{
								Name:      "one-creds-restore",
								Namespace: "velero-ns",
							},
							Spec: veleroapi.RestoreSpec{
								BackupName: "backup",
							},
							Status: veleroapi.RestoreStatus{
								Phase: "",
							},
						},
					},
				},
			},
			wantPhase:            v1beta1.RestorePhaseStarted,
			wantCleanupOnEnabled: false,
		},
		{
			name: "Restore list empty and NOT skip all, return finished RestorePhaseEnabled and wantCleanupOnEnabled is TRUE",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					syncRestoreWithNewBackups(true).
					restoreSyncInterval(metav1.Duration{Duration: time.Minute * 15}).
					cleanupBeforeRestore(v1beta1.CleanupTypeNone).
					veleroManagedClustersBackupName(skipRestore).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).
					phase(v1beta1.RestorePhaseRunning).object,

				restoreList: &veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						{
							TypeMeta: metav1.TypeMeta{
								APIVersion: "velero/v1",
								Kind:       "Restore",
							},
							ObjectMeta: metav1.ObjectMeta{
								Name:      "restore",
								Namespace: "velero-ns",
							},
							Spec: veleroapi.RestoreSpec{
								BackupName: "backup",
							},
							Status: veleroapi.RestoreStatus{
								Phase: veleroapi.RestorePhaseCompleted,
							},
						},
					},
				},
			},
			wantPhase:            v1beta1.RestorePhaseEnabled,
			wantCleanupOnEnabled: true,
		},
		{
			name: "Sync restore with failed velero restore should return RestorePhaseEnabledError",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					syncRestoreWithNewBackups(true).
					restoreSyncInterval(metav1.Duration{Duration: time.Minute * 15}).
					cleanupBeforeRestore(v1beta1.CleanupTypeNone).
					veleroManagedClustersBackupName(skipRestore).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).
					phase(v1beta1.RestorePhaseRunning).
					veleroCredentialsRestoreName("failed-restore").object,

				restoreList: &veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						{
							TypeMeta: metav1.TypeMeta{
								APIVersion: "velero/v1",
								Kind:       "Restore",
							},
							ObjectMeta: metav1.ObjectMeta{
								Name:      "failed-restore",
								Namespace: "velero-ns",
							},
							Spec: veleroapi.RestoreSpec{
								BackupName: "backup",
							},
							Status: veleroapi.RestoreStatus{
								Phase: veleroapi.RestorePhaseFailed,
							},
						},
					},
				},
			},
			wantPhase:            v1beta1.RestorePhaseEnabledError,
			wantCleanupOnEnabled: true,
		},
		{
			name: "Velero Finalizing is not finished; leaves ACM phase unchanged (covers allveleroRestoresCompleted=false)",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					syncRestoreWithNewBackups(false).
					cleanupBeforeRestore(v1beta1.CleanupTypeNone).
					veleroManagedClustersBackupName(latestBackupStr).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).
					phase(v1beta1.RestorePhaseRunning).object,

				restoreList: &veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						{
							TypeMeta: metav1.TypeMeta{
								APIVersion: "velero/v1",
								Kind:       "Restore",
							},
							ObjectMeta: metav1.ObjectMeta{
								Name:      "restore-finalizing",
								Namespace: "velero-ns",
							},
							Spec: veleroapi.RestoreSpec{
								BackupName: "backup",
							},
							Status: veleroapi.RestoreStatus{
								Phase: veleroapi.RestorePhaseFinalizing,
							},
						},
					},
				},
			},
			wantPhase:            v1beta1.RestorePhaseRunning,
			wantCleanupOnEnabled: false,
		},
		{
			name: "All Velero restores finished with one PartiallyFailed yields RestorePhaseFinishedWithErrors",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					syncRestoreWithNewBackups(false).
					cleanupBeforeRestore(v1beta1.CleanupTypeNone).
					veleroManagedClustersBackupName(latestBackupStr).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).
					phase(v1beta1.RestorePhaseRunning).object,

				restoreList: &veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						{
							TypeMeta: metav1.TypeMeta{
								APIVersion: "velero/v1",
								Kind:       "Restore",
							},
							ObjectMeta: metav1.ObjectMeta{
								Name:      "restore-completed",
								Namespace: "velero-ns",
							},
							Spec: veleroapi.RestoreSpec{
								BackupName: "backup-1",
							},
							Status: veleroapi.RestoreStatus{
								Phase: veleroapi.RestorePhaseCompleted,
							},
						},
						{
							TypeMeta: metav1.TypeMeta{
								APIVersion: "velero/v1",
								Kind:       "Restore",
							},
							ObjectMeta: metav1.ObjectMeta{
								Name:      "restore-partially-failed",
								Namespace: "velero-ns",
							},
							Spec: veleroapi.RestoreSpec{
								BackupName: "backup-2",
							},
							Status: veleroapi.RestoreStatus{
								Phase: veleroapi.RestorePhasePartiallyFailed,
							},
						},
					},
				},
			},
			wantPhase:            v1beta1.RestorePhaseFinishedWithErrors,
			wantCleanupOnEnabled: false,
		},
		{
			// Operator-validation probe restores (see isOperatorValidationVeleroRestore)
			// are owned by the ACM Restore too, so they can be the only item in
			// restoreList before any data restore is created. A restore whose only
			// owned Velero Restore is a probe has not actually run yet.
			name: "Restore list has only an operator-validation probe, NOT skip all, return Started",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					syncRestoreWithNewBackups(false).
					cleanupBeforeRestore(v1beta1.CleanupTypeNone).
					veleroManagedClustersBackupName(skipRestore).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).
					phase(v1beta1.RestorePhaseRunning).object,

				restoreList: &veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						{
							ObjectMeta: metav1.ObjectMeta{
								Name:      "r1-operator-list-probe",
								Namespace: "velero-ns",
								Labels: map[string]string{
									operatorRestorePhaseLabel: operatorRestorePhaseValidationValue,
								},
							},
							Spec: veleroapi.RestoreSpec{BackupName: "backup-1"},
							Status: veleroapi.RestoreStatus{
								Phase: veleroapi.RestorePhaseCompleted,
							},
						},
					},
				},
			},
			wantPhase:            v1beta1.RestorePhaseStarted,
			wantCleanupOnEnabled: false,
		},
		{
			name: "Restore list has only an operator-validation probe AND skip all, return Finished",
			args: args{
				restore: createACMRestore("Restore", "velero-ns").
					syncRestoreWithNewBackups(false).
					cleanupBeforeRestore(v1beta1.CleanupTypeNone).
					veleroManagedClustersBackupName(skipRestore).
					veleroCredentialsBackupName(skipRestore).
					veleroResourcesBackupName(skipRestore).
					phase(v1beta1.RestorePhaseRunning).object,

				restoreList: &veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						{
							ObjectMeta: metav1.ObjectMeta{
								Name:      "r1-operator-list-probe",
								Namespace: "velero-ns",
								Labels: map[string]string{
									operatorRestorePhaseLabel: operatorRestorePhaseValidationValue,
								},
							},
							Spec: veleroapi.RestoreSpec{BackupName: "backup-1"},
							Status: veleroapi.RestoreStatus{
								Phase: veleroapi.RestorePhaseCompleted,
							},
						},
					},
				},
			},
			wantPhase:            v1beta1.RestorePhaseFinished,
			wantCleanupOnEnabled: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			phase, cleanupOnEnabled := setRestorePhase(tt.args.restoreList, tt.args.restore)
			if phase != tt.wantPhase || cleanupOnEnabled != tt.wantCleanupOnEnabled {
				t.Errorf("setRestorePhase() phase = %v, want %v, cleanupOnEnabled = %v, want %v",
					phase, tt.wantPhase, cleanupOnEnabled, tt.wantCleanupOnEnabled)
			}
		})
	}
}

// Test_getVeleroBackupName tests retrieval of Velero backup names for different resource types.
//
// This test validates the logic that resolves backup names for different resource
// types, handling both specific backup names and "latest" backup resolution.
//
// Test Coverage:
// - Latest backup resolution for different resource types
// - Specific backup name handling
// - Backup retrieval from Kubernetes API
// - Error handling for missing backups
// - Timestamp-based backup correlation for cluster credentials
//
// Test Scenarios:
// - Schema registration error handling
// - No backup items available
// - Backup timestamp mismatch scenarios
// - Successful backup resolution for credentials
// - Missing backup scenarios for credentials hive
// - Timestamp-based matching for cluster credentials
//
// Implementation Details:
// - Uses fake Kubernetes client with Velero scheme
// - Creates realistic backup objects with proper timestamps
// - Tests different resource types and backup scenarios
// - Validates proper backup name resolution and error handling
//
// Business Logic:
// Backup name resolution is essential for restore operations, allowing
// the system to determine which specific backup to use for each resource
// type, whether using the latest available backup or a specific backup name.
// Special handling for cluster credentials requires timestamp correlation.
func Test_getVeleroBackupName(t *testing.T) {
	veleroNamespaceName := "backup-ns"
	veleroNamespace := *createNamespace(veleroNamespaceName)
	latestBackupStr := "latest"

	backup := *createBackup("acm-credentials-schedule-20220922170041", veleroNamespaceName).
		labels(map[string]string{
			BackupVeleroLabel:          "aa",
			BackupScheduleClusterLabel: "abcd",
		}).
		phase(veleroapi.BackupPhaseCompleted).
		errors(0).object

	backupClsNoMatch := *createBackup("acm-credentials-cluster-schedule-20220922170039", veleroNamespaceName).
		labels(map[string]string{
			BackupVeleroLabel:          "aa",
			BackupScheduleClusterLabel: "abcd",
		}).
		phase(veleroapi.BackupPhaseCompleted).
		errors(0).object

	type args struct {
		ctx              context.Context
		c                client.Client
		restoreNamespace string
		resourceType     ResourceType
		backupName       string
	}
	tests := []struct {
		name         string
		args         args
		want         string
		setupObjects []client.Object
		setupScheme  bool
	}{
		{
			name: "no kind is registered for the type v1.BackupList",
			args: args{
				ctx:              context.Background(),
				resourceType:     CredentialsActive,
				backupName:       latestBackupStr,
				restoreNamespace: veleroNamespaceName,
			},
			want:        "",
			setupScheme: false, // Don't add velero scheme to test error case
		},
		{
			name: "no backup items",
			args: args{
				ctx:              context.Background(),
				resourceType:     CredentialsActive,
				backupName:       latestBackupStr,
				restoreNamespace: veleroNamespaceName,
			},
			want:        "",
			setupScheme: true,
			setupObjects: []client.Object{
				&veleroNamespace,
			},
		},
		{
			name: "found backup item for credentials",
			args: args{
				ctx:              context.Background(),
				resourceType:     Credentials,
				backupName:       latestBackupStr,
				restoreNamespace: veleroNamespaceName,
			},
			want:        backup.Name,
			setupScheme: true,
			setupObjects: []client.Object{
				&veleroNamespace,
				&backup,
				&backupClsNoMatch,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup scheme
			testScheme := runtime.NewScheme()
			if tt.setupScheme {
				if err := corev1.AddToScheme(testScheme); err != nil {
					t.Fatalf("Error adding corev1 api to scheme: %s", err.Error())
				}
				if err := veleroapi.AddToScheme(testScheme); err != nil {
					t.Fatalf("Error adding velero api to scheme: %s", err.Error())
				}
			}

			// Setup fake client
			fakeClient := fake.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(tt.setupObjects...).
				Build()

			tt.args.c = fakeClient

			// Get backup list for the function call
			veleroBackups := &veleroapi.BackupList{}
			if tt.setupScheme {
				err := tt.args.c.List(tt.args.ctx, veleroBackups, client.InNamespace(veleroNamespace.Name))
				if err != nil {
					t.Errorf("Error listing veleroBackups: %s", err.Error())
				}
			}

			// Call function under test
			if name, _, _ := getVeleroBackupName(tt.args.ctx, tt.args.c,
				tt.args.restoreNamespace, tt.args.resourceType, tt.args.backupName, veleroBackups); name != tt.want {
				t.Errorf("getVeleroBackupName() returns = %v, want %v", name, tt.want)
			}
		})
	}
}

// Test_isNewBackupAvailable tests detection of new backup availability for sync operations.
//
// This test validates the logic that determines when new backups are available
// for sync operations, which is critical for continuous restore synchronization.
//
// Test Coverage:
// - New backup detection for different resource types
// - Backup timestamp comparison logic
// - Latest backup resolution and comparison
// - Error handling for missing or invalid backups
// - Multiple backup scenarios with different timestamps
//
// Test Scenarios:
// - Schema registration error handling
// - No backup items available
// - Missing restore items
// - Same backup scenarios (no new backup)
// - New backup available scenarios
// - Complex restore and backup relationships
//
// Implementation Details:
// - Uses fake Kubernetes client with realistic backup and restore objects
// - Creates multiple backup scenarios with varied timestamps
// - Tests different resource types (credentials, resources, clusters)
// - Validates proper timestamp comparison and restore correlation logic
//
// Business Logic:
// New backup detection is essential for sync operations, allowing the
// system to automatically detect when newer backups are available and
// trigger appropriate restore or synchronization actions to keep the
// restored environment up-to-date with the latest backup data.
func Test_isNewBackupAvailable(t *testing.T) {
	skipRestore := "skip"
	latestBackup := "latest"

	veleroNamespaceName := "backup-ns"
	veleroNamespace := *createNamespace(veleroNamespaceName)

	passiveStr := "passive"
	backupName := "acm-credentials-schedule-20220922170041"
	restoreName := passiveStr + "-" + backupName

	backup := *createBackup(backupName, veleroNamespaceName).
		labels(map[string]string{
			BackupVeleroLabel:          "aa",
			BackupScheduleClusterLabel: "abcd",
		}).
		phase(veleroapi.BackupPhaseCompleted).
		errors(0).object

	veleroRestore := veleroapi.Restore{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "velero/v1",
			Kind:       "Restore",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      restoreName,
			Namespace: veleroNamespaceName,
		},
		Spec: veleroapi.RestoreSpec{
			BackupName: backupName,
		},
		Status: veleroapi.RestoreStatus{
			Phase: "Completed",
		},
	}

	restoreCreds := *createACMRestore(passiveStr, veleroNamespaceName).
		syncRestoreWithNewBackups(true).
		restoreSyncInterval(metav1.Duration{Duration: time.Minute * 20}).
		cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
		veleroManagedClustersBackupName(skipRestore).
		veleroCredentialsBackupName(latestBackup).
		veleroResourcesBackupName(latestBackup).object

	restoreCredSameBackup := *createACMRestore(passiveStr, veleroNamespaceName).
		syncRestoreWithNewBackups(true).
		restoreSyncInterval(metav1.Duration{Duration: time.Minute * 20}).
		cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
		veleroManagedClustersBackupName(skipRestore).
		veleroCredentialsBackupName(latestBackup).
		veleroResourcesBackupName(latestBackup).
		veleroCredentialsBackupName(veleroRestore.Name).object

	restoreCredNewBackup := *createACMRestore(passiveStr, veleroNamespaceName).
		syncRestoreWithNewBackups(true).
		cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
		restoreSyncInterval(metav1.Duration{Duration: time.Minute * 20}).
		veleroManagedClustersBackupName(skipRestore).
		veleroCredentialsBackupName(latestBackup).
		veleroResourcesBackupName(latestBackup).
		veleroCredentialsRestoreName(veleroRestore.Name + "11").object

	// Create the corresponding Velero restore that matches the ACM restore's expected name
	veleroRestoreForNewBackup := veleroapi.Restore{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "velero/v1",
			Kind:       "Restore",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      veleroRestore.Name + "11",
			Namespace: veleroNamespaceName,
		},
		Spec: veleroapi.RestoreSpec{
			BackupName: backupName,
		},
		Status: veleroapi.RestoreStatus{
			Phase: "Completed",
		},
	}

	type args struct {
		ctx          context.Context
		c            client.Client
		restore      *v1beta1.Restore
		resourceType ResourceType
	}
	tests := []struct {
		name         string
		args         args
		want         bool
		setupObjects []client.Object
		setupScheme  bool
	}{
		{
			name: "NOT found restore item ",
			args: args{
				ctx:          context.Background(),
				resourceType: CredentialsActive,
				restore:      &restoreCreds,
			},
			want:        false,
			setupScheme: true,
			setupObjects: []client.Object{
				&veleroNamespace,
				&backup,
				&veleroRestore,
			},
		},
		{
			name: "found restore item but not the latest backup",
			args: args{
				ctx:          context.Background(),
				resourceType: Credentials,
				restore:      &restoreCredSameBackup,
			},
			want:        false,
			setupScheme: true,
			setupObjects: []client.Object{
				&veleroNamespace,
				&backup,
				&veleroRestore,
			},
		},
		{
			name: "found restore item AND new backup",
			args: args{
				ctx:          context.Background(),
				resourceType: Credentials,
				restore:      &restoreCredNewBackup,
			},
			want:        true,
			setupScheme: true,
			setupObjects: []client.Object{
				&veleroNamespace,
				&backup,
				&veleroRestore,
			},
		},
		{
			name: "found restore item AND new backup, with restore found",
			args: args{
				ctx:          context.Background(),
				resourceType: Credentials,
				restore:      &restoreCredNewBackup,
			},
			want:        false,
			setupScheme: true,
			setupObjects: []client.Object{
				&veleroNamespace,
				&backup,
				&veleroRestore,
				&veleroRestoreForNewBackup,
				&restoreCredNewBackup,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup scheme
			testScheme := runtime.NewScheme()
			if tt.setupScheme {
				if err := corev1.AddToScheme(testScheme); err != nil {
					t.Fatalf("Error adding corev1 api to scheme: %s", err.Error())
				}
				if err := v1beta1.AddToScheme(testScheme); err != nil {
					t.Fatalf("Error adding v1beta1 api to scheme: %s", err.Error())
				}
				if err := veleroapi.AddToScheme(testScheme); err != nil {
					t.Fatalf("Error adding velero api to scheme: %s", err.Error())
				}
			}

			// Setup fake client
			fakeClient := fake.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(tt.setupObjects...).
				Build()

			tt.args.c = fakeClient

			// Call function under test
			if got := isNewBackupAvailable(tt.args.ctx, tt.args.c,
				tt.args.restore, tt.args.resourceType); got != tt.want {
				t.Errorf("isNewBackupAvailable() returns = %v, want %v, %v", got, tt.want, tt.args.resourceType)
			}
		})
	}
}

// Test_isBackupScheduleRunning tests detection of active backup schedule operations.
//
// This test validates the logic that determines whether any backup schedules
// are currently running, which is important for restore coordination.
//
// Test Coverage:
// - Empty backup schedule list handling
// - Single running backup schedule detection
// - Multiple backup schedules with different states
// - Various backup schedule phases and conditions
//
// Business Logic:
// This function prevents restore conflicts by ensuring backup schedules
// are not actively running during restore operations, maintaining data
// consistency and preventing interference between backup and restore processes.
func Test_isBackupScheduleRunning(t *testing.T) {
	type args struct {
		backupSchedules []v1beta1.BackupSchedule
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "backup list is empty",
			args: args{
				backupSchedules: []v1beta1.BackupSchedule{},
			},
			want: "",
		},
		{
			name: "backup without backupcollision running",
			args: args{
				backupSchedules: []v1beta1.BackupSchedule{
					{
						TypeMeta: metav1.TypeMeta{
							APIVersion: "cluster.open-cluster-management.io/v1beta1",
							Kind:       "BackupSchedule",
						},
						ObjectMeta: metav1.ObjectMeta{
							Name:      "backup-name",
							Namespace: "ns",
						},
						Status: v1beta1.BackupScheduleStatus{
							Phase: v1beta1.SchedulePhaseEnabled,
						},
					},
				},
			},
			want: "backup-name",
		},
		{
			name: "backup WITH backupcollision",
			args: args{
				backupSchedules: []v1beta1.BackupSchedule{
					*createBackupSchedule("backup-name", "ns").
						phase(v1beta1.SchedulePhaseBackupCollision).
						object,
				},
			},
			want: "",
		},
		{
			name: "backup WITH paused schedule",
			args: args{
				backupSchedules: []v1beta1.BackupSchedule{
					*createBackupSchedule("backup-name", "ns").
						phase(v1beta1.SchedulePhasePaused).
						object,
				},
			},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isBackupScheduleRunning(tt.args.backupSchedules); got != tt.want {
				t.Errorf("isBackupScheduleRunning() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Test_isOtherRestoresRunning tests detection of concurrent restore operations.
//
// This test validates the logic that determines whether other restore operations
// are currently running, preventing restore conflicts and ensuring serialized execution.
//
// Test Coverage:
// - Empty restore list handling
// - Single restore operation detection
// - Multiple restore operations with different states
// - Current restore exclusion from running check
// - Various restore phases and states
//
// Business Logic:
// This function ensures only one restore operation runs at a time by detecting
// other active restores, preventing resource conflicts and maintaining restore
// operation integrity in multi-restore environments.
func Test_isOtherRestoresRunning(t *testing.T) {
	type args struct {
		restores    []v1beta1.Restore
		restoreName string
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "restore list is empty",
			args: args{
				restores: []v1beta1.Restore{},
			},
			want: "",
		},
		{
			name: "restore list has one running item ",
			args: args{
				restoreName: "some-name",
				restores: []v1beta1.Restore{
					*createACMRestore("some-name", "ns").object,
					*createACMRestore("some-other-name", "ns").
						phase(v1beta1.RestorePhaseEnabled).object,
				},
			},
			want: "some-other-name",
		},
		{
			name: "restore list has one completed item ",
			args: args{
				restoreName: "some-name",
				restores: []v1beta1.Restore{
					*createACMRestore("some-name", "ns").object,
					*createACMRestore("some-other-name", "ns").
						phase(v1beta1.RestorePhaseFinishedWithErrors).object,
				},
			},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isOtherRestoresRunning(tt.args.restores, tt.args.restoreName); got != tt.want {
				t.Errorf("isOtherRestoresRunning() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Test_setOptionalProperties tests setting of optional properties on Velero restore objects.
//
// This test validates the logic that configures optional properties on Velero
// restore objects based on resource type and ACM restore configuration.
//
// Test Coverage:
// - Different resource types (credentials, resources, clusters)
// - Optional property mapping from ACM to Velero restore
// - Resource-specific configuration handling
// - Property inheritance and override logic
//
// Business Logic:
// This function ensures Velero restore objects are properly configured with
// ACM-specific properties, enabling proper restore behavior and integration
// between ACM restore operations and underlying Velero functionality.
func Test_setOptionalProperties(t *testing.T) {
	type args struct {
		restype       ResourceType
		acmRestore    *v1beta1.Restore
		veleroRestore *veleroapi.Restore
	}

	tests := []struct {
		name string
		args args
	}{
		{
			name: "verify that CRDs are excluded from restore",
			args: args{
				restype: Credentials,
				acmRestore: createACMRestore("acm-restore", "ns").
					syncRestoreWithNewBackups(true).
					restoreSyncInterval(metav1.Duration{Duration: time.Minute * 20}).
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName("skip").
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).object,
				veleroRestore: createRestore("credentials-restore", "ns").object,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setOptionalProperties(tt.args.restype, tt.args.acmRestore, tt.args.veleroRestore)
			if !findValue(tt.args.veleroRestore.Spec.ExcludedResources, "CustomResourceDefinition") {
				t.Errorf("CustomResourceDefinition should be excluded from restore and be part of " +
					"veleroRestore.Spec.ExcludedResources")
			}
			for _, excluded := range restoreExcludedClusterResources {
				if !findValue(tt.args.veleroRestore.Spec.ExcludedResources, excluded) {
					t.Errorf("%q should always be excluded from restore and be part of "+
						"veleroRestore.Spec.ExcludedResources", excluded)
				}
			}
			if !findValue(tt.args.veleroRestore.Spec.ExcludedResources,
				"clusterrolebindings.rbac.authorization.k8s.io") {
				t.Errorf("clusterrolebindings.rbac.authorization.k8s.io must be excluded from restore " +
					"regardless of backup tarball contents")
			}
		})
	}
}

// Test_setOptionalProperties_HooksNotPropagated verifies that
// Restore.spec.hooks is never copied onto the emitted Velero Restore.
// Velero RestoreResourceHookSpec carries PostHooks[].Exec.Command which
// Velero executes inside restored pods; propagating it would give an ACM
// Restore author a pods/exec-equivalent primitive they were not granted.
func Test_setOptionalProperties_HooksNotPropagated(t *testing.T) {
	acmRestore := createACMRestore("acm-restore", "ns").
		veleroManagedClustersBackupName("skip").
		veleroCredentialsBackupName(latestBackupStr).
		veleroResourcesBackupName(latestBackupStr).
		hookResources([]veleroapi.RestoreResourceHookSpec{{Name: "pwn"}}).object
	veleroRestore := createRestore("resources-restore", "ns").object

	setOptionalProperties(Resources, acmRestore, veleroRestore)

	if len(veleroRestore.Spec.Hooks.Resources) != 0 {
		t.Errorf("Restore.spec.hooks must not be propagated to the Velero Restore, "+
			"got %d hook resource(s)", len(veleroRestore.Spec.Hooks.Resources))
	}
}

// Test_retrieveRestoreDetails tests comprehensive restore information gathering and validation.
//
// This test validates the logic that retrieves and processes detailed information
// about restore operations, including backup validation and restore configuration.
//
// Test Coverage:
// - Restore details retrieval and processing
// - Backup validation and correlation
// - Managed cluster only restore scenarios
// - Error handling for missing or invalid restores
// - Restore key ordering and priority handling
//
// Business Logic:
// This function gathers comprehensive restore information needed for
// restore orchestration, ensuring all necessary details are available
// for proper restore execution and validation, with credentials restored
// first and managed clusters restored last.
func Test_retrieveRestoreDetails(t *testing.T) {
	skipRestore := "skip"
	veleroNamespaceName := "default"
	invalidBackupName := ""
	backupName := "backup-name"
	latestBackupStr := "latest"

	backup := *createBackup(backupName, veleroNamespaceName).
		phase(veleroapi.BackupPhaseCompleted).
		errors(0).object

	restoreCredsNoError := *createACMRestore("restore1", veleroNamespaceName).
		syncRestoreWithNewBackups(true).
		restoreSyncInterval(metav1.Duration{Duration: time.Minute * 20}).
		cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
		veleroManagedClustersBackupName(skipRestore).
		veleroCredentialsBackupName(skipRestore).
		veleroResourcesBackupName(backupName).object

	restoreCredsInvalidBackupName := *createACMRestore("restore1", veleroNamespaceName).
		syncRestoreWithNewBackups(true).
		restoreSyncInterval(metav1.Duration{Duration: time.Minute * 20}).
		cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
		veleroManagedClustersBackupName(latestBackupStr).
		veleroCredentialsBackupName(skipRestore).
		veleroResourcesBackupName(invalidBackupName).object

	restoreSyncSkipMC := *createACMRestore("restore-sync-skip-mc", veleroNamespaceName).
		syncRestoreWithNewBackups(true).
		restoreSyncInterval(metav1.Duration{Duration: time.Minute * 20}).
		cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
		veleroManagedClustersBackupName(skipRestore).
		veleroCredentialsBackupName(latestBackupStr).
		veleroResourcesBackupName(latestBackupStr).object

	restoreNoSyncSkipMC := *createACMRestore("restore-nosync-skip-mc", veleroNamespaceName).
		syncRestoreWithNewBackups(false).
		cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
		veleroManagedClustersBackupName(skipRestore).
		veleroCredentialsBackupName(latestBackupStr).
		veleroResourcesBackupName(latestBackupStr).object

	restoreNoSyncWithMC := *createACMRestore("restore-nosync-with-mc", veleroNamespaceName).
		syncRestoreWithNewBackups(false).
		cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
		veleroManagedClustersBackupName(latestBackupStr).
		veleroCredentialsBackupName(latestBackupStr).
		veleroResourcesBackupName(latestBackupStr).object

	type args struct {
		ctx                        context.Context
		c                          client.Client
		s                          *runtime.Scheme
		restore                    *v1beta1.Restore
		restoreOnlyManagedClusters bool
		setupObjects               []client.Object
	}
	tests := []struct {
		name             string
		args             args
		want             bool
		wantNoActiveKeys bool
		wantActiveKeys   bool
	}{
		{
			name: "retrieveRestoreDetails has error, no backups found",
			args: args{
				ctx:                        context.Background(),
				s:                          runtime.NewScheme(),
				restore:                    &restoreCredsNoError,
				restoreOnlyManagedClusters: false,
				setupObjects:               []client.Object{},
			},
			want: false,
		},
		{
			name: "retrieveRestoreDetails has error, no backup name",
			args: args{
				ctx:                        context.Background(),
				s:                          runtime.NewScheme(),
				restore:                    &restoreCredsInvalidBackupName,
				restoreOnlyManagedClusters: false,
				setupObjects:               []client.Object{&backup},
			},
			want: false,
		},
		{
			name: "sync=true MC=skip excludes CredentialsActive and ResourcesGenericActive from keys",
			args: args{
				ctx:                        context.Background(),
				s:                          runtime.NewScheme(),
				restore:                    &restoreSyncSkipMC,
				restoreOnlyManagedClusters: false,
				setupObjects:               []client.Object{},
			},
			want:             false,
			wantNoActiveKeys: true,
		},
		{
			name: "sync=false MC=skip excludes CredentialsActive and ResourcesGenericActive from keys",
			args: args{
				ctx:                        context.Background(),
				s:                          runtime.NewScheme(),
				restore:                    &restoreNoSyncSkipMC,
				restoreOnlyManagedClusters: false,
				setupObjects:               []client.Object{},
			},
			want:             false,
			wantNoActiveKeys: true,
		},
		{
			name: "sync=false MC=latest includes CredentialsActive and ResourcesGenericActive in keys",
			args: args{
				ctx:                        context.Background(),
				s:                          runtime.NewScheme(),
				restore:                    &restoreNoSyncWithMC,
				restoreOnlyManagedClusters: false,
				setupObjects:               []client.Object{},
			},
			want:           false,
			wantActiveKeys: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup scheme
			testScheme := runtime.NewScheme()
			if err := veleroapi.AddToScheme(testScheme); err != nil {
				t.Fatalf("Error adding velero api to scheme: %s", err.Error())
			}

			// Setup fake client
			fakeClient := fake.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(tt.args.setupObjects...).
				Build()

			tt.args.c = fakeClient
			tt.args.s = testScheme

			keys, _, got := retrieveRestoreDetails(tt.args.ctx, tt.args.c,
				tt.args.s, tt.args.restore, tt.args.restoreOnlyManagedClusters)
			if (got == nil) != tt.want {
				t.Errorf("retrieveRestoreDetails() returns = %v, want %v", got == nil, tt.want)
			}
			if len(keys) > 0 {
				if keys[0] != Credentials {
					t.Errorf("retrieveRestoreDetails() error, Credentials should be first key to restore ")
				}
				if keys[len(keys)-1] != ManagedClusters {
					t.Errorf("retrieveRestoreDetails() error, ManagedClusters should be last key for restore ")
				}
			}

			hasCredsActive := false
			hasGenericActive := false
			for _, k := range keys {
				if k == CredentialsActive {
					hasCredsActive = true
				}
				if k == ResourcesGenericActive {
					hasGenericActive = true
				}
			}

			if tt.wantNoActiveKeys {
				if hasCredsActive {
					t.Errorf("keys should NOT contain CredentialsActive for sync+skip MC, got keys=%v", keys)
				}
				if hasGenericActive {
					t.Errorf("keys should NOT contain ResourcesGenericActive for sync+skip MC, got keys=%v", keys)
				}
			}
			if tt.wantActiveKeys {
				if !hasCredsActive {
					t.Errorf("keys should contain CredentialsActive, got keys=%v", keys)
				}
				if !hasGenericActive {
					t.Errorf("keys should contain ResourcesGenericActive, got keys=%v", keys)
				}
			}
		})
	}
}

// Test_getVeleroBackupName_nameTimestampMatch validates the name-timestamp
// based fallback matching in getVeleroBackupName.
//
// The schedule controller names all sibling Velero Backup CRs (e.g.
// acm-resources-schedule-*, acm-resources-generic-schedule-*) using
// nearly-identical (sub-second) timestamps embedded at creation, even
// though Status.StartTimestamp — when the Velero backup controller
// actually begins executing — can lag minutes behind for the wildcard
// resources-generic backup on large hubs.
//
// The fix switches the fallback window from comparing
// Status.StartTimestamp to comparing each candidate's own name-embedded
// timestamp (parsed via getBackupTimestamp, same as the target's) so
// sibling backups from the same schedule cycle match reliably regardless
// of Velero controller queue depth. Unlike ObjectMeta.CreationTimestamp,
// the name is preserved byte-for-byte by Velero's backup-sync controller
// when a backup discovered in object storage is re-created as a local
// Backup CR (e.g. after a DR failover onto a new/passive hub), so this
// also keeps working correctly for synced backups, whose
// CreationTimestamp would otherwise reflect sync time, not the original
// backup cycle.
func Test_getVeleroBackupName_nameTimestampMatch(
	t *testing.T,
) {
	ns := "backup-ns"

	tests := []struct {
		name    string
		backups []veleroapi.Backup
		want    string
		wantErr bool
	}{
		buildCustomerScenarioCase(ns),
		buildTrueNegativeCase(ns),
		buildNoCandidateBackupsCase(ns),
		buildIncompleteCandidateCase(ns),
		buildDelayedScheduleSubmissionCase(ns),
		buildAdjacentCycleCandidatesCase(ns),
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runGetBackupNameTestCase(
				t, ns, tc.backups, tc.want, tc.wantErr,
			)
		})
	}
}

func buildCustomerScenarioCase(ns string) struct {
	name    string
	backups []veleroapi.Backup
	want    string
	wantErr bool
} {
	nameTs := "20261024130016"
	genericNameTs := "20261024130017"

	createdAt := time.Date(
		2026, 10, 24, 13, 0, 16, 0, time.UTC,
	)
	genericCreatedAt := time.Date(
		2026, 10, 24, 13, 0, 17, 0, time.UTC,
	)
	genericStartedAt := time.Date(
		2026, 10, 24, 13, 4, 35, 0, time.UTC,
	)

	genericName := "acm-resources-generic-schedule-" +
		genericNameTs
	backups := []veleroapi.Backup{
		*createBackup(
			"acm-resources-schedule-"+nameTs, ns,
		).phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			creationTimestamp(metav1.NewTime(createdAt)).
			startTimestamp(
				metav1.NewTime(createdAt.Add(26 * time.Second)),
			).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
		*createBackup(genericName, ns).
			phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			creationTimestamp(
				metav1.NewTime(genericCreatedAt),
			).
			startTimestamp(
				metav1.NewTime(genericStartedAt),
			).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
		*createBackup(
			"acm-credentials-schedule-"+nameTs, ns,
		).phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			creationTimestamp(metav1.NewTime(createdAt)).
			startTimestamp(metav1.NewTime(createdAt)).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
	}
	return struct {
		name    string
		backups []veleroapi.Backup
		want    string
		wantErr bool
	}{
		name:    "customer scenario: creation ~1s apart, start ~4m19s apart",
		backups: backups,
		want:    genericName,
		wantErr: false,
	}
}

func buildTrueNegativeCase(ns string) struct {
	name    string
	backups []veleroapi.Backup
	want    string
	wantErr bool
} {
	nameTs := "20261024130016"
	oldCreatedAt := time.Date(
		2026, 10, 24, 12, 0, 5, 0, time.UTC,
	)
	oldStartedAt := time.Date(
		2026, 10, 24, 12, 4, 20, 0, time.UTC,
	)

	createdAt := time.Date(
		2026, 10, 24, 13, 0, 16, 0, time.UTC,
	)

	backups := []veleroapi.Backup{
		*createBackup(
			"acm-resources-schedule-"+nameTs, ns,
		).phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			creationTimestamp(metav1.NewTime(createdAt)).
			startTimestamp(metav1.NewTime(createdAt)).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
		*createBackup(
			"acm-resources-generic-schedule-20261024120005",
			ns,
		).phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			creationTimestamp(
				metav1.NewTime(oldCreatedAt),
			).
			startTimestamp(
				metav1.NewTime(oldStartedAt),
			).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
		*createBackup(
			"acm-credentials-schedule-"+nameTs, ns,
		).phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			creationTimestamp(metav1.NewTime(createdAt)).
			startTimestamp(metav1.NewTime(createdAt)).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
	}
	return struct {
		name    string
		backups []veleroapi.Backup
		want    string
		wantErr bool
	}{
		name:    "true negative: generic from prior cycle (1h apart)",
		backups: backups,
		want:    "",
		wantErr: true,
	}
}

func buildNoCandidateBackupsCase(ns string) struct {
	name    string
	backups []veleroapi.Backup
	want    string
	wantErr bool
} {
	nameTs := "20261024130016"
	createdAt := time.Date(
		2026, 10, 24, 13, 0, 16, 0, time.UTC,
	)

	backups := []veleroapi.Backup{
		*createBackup(
			"acm-resources-schedule-"+nameTs, ns,
		).phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			creationTimestamp(metav1.NewTime(createdAt)).
			startTimestamp(metav1.NewTime(createdAt)).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
		*createBackup(
			"acm-credentials-schedule-"+nameTs, ns,
		).phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			creationTimestamp(metav1.NewTime(createdAt)).
			startTimestamp(metav1.NewTime(createdAt)).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
	}
	return struct {
		name    string
		backups []veleroapi.Backup
		want    string
		wantErr bool
	}{
		name:    "no generic backup candidates at all",
		backups: backups,
		want:    "",
		wantErr: true,
	}
}

// buildIncompleteCandidateCase covers a resources-generic backup that is
// from the same cycle (well within the name-timestamp matching window) as
// the backup being restored, but is still InProgress. It is not yet a valid
// Velero restore source and must not be matched - selecting it would
// create a Velero Restore pointing at a backup with no usable data yet.
func buildIncompleteCandidateCase(ns string) struct {
	name    string
	backups []veleroapi.Backup
	want    string
	wantErr bool
} {
	nameTs := "20261024130016"
	genericNameTs := "20261024130017" // 1s later by name - same cycle

	backups := []veleroapi.Backup{
		*createBackup(
			"acm-resources-schedule-"+nameTs, ns,
		).phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
		*createBackup(
			"acm-resources-generic-schedule-"+genericNameTs, ns,
		).phase(veleroapi.BackupPhaseInProgress).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
		*createBackup(
			"acm-credentials-schedule-"+nameTs, ns,
		).phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
	}
	return struct {
		name    string
		backups []veleroapi.Backup
		want    string
		wantErr bool
	}{
		name:    "same-cycle candidate still InProgress is not a valid match",
		backups: backups,
		want:    "",
		wantErr: true,
	}
}

// buildDelayedScheduleSubmissionCase reproduces a sibling-schedule
// reconcile delay rather than a backup-execution delay: Velero's own
// schedule controller reconciles each Schedule independently and names
// each Backup using the reconcile-time clock, not a shared cron tick (see
// siblingBackupNameWindow). Under a busy hub, that reconcile can be
// delayed by more than the old 30s window - here the resources-generic
// Schedule's cron tick is only actually submitted ~90s after its sibling
// resources Schedule's - while still being well within the current
// window and nowhere near the next hourly cycle.
func buildDelayedScheduleSubmissionCase(ns string) struct {
	name    string
	backups []veleroapi.Backup
	want    string
	wantErr bool
} {
	nameTs := "20261024130016"
	// 90s later by name - would have missed the old 30s window, but is
	// still the same logical cycle, not a different hourly tick.
	genericNameTs := "20261024130146"

	genericName := "acm-resources-generic-schedule-" + genericNameTs
	backups := []veleroapi.Backup{
		*createBackup(
			"acm-resources-schedule-"+nameTs, ns,
		).phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
		*createBackup(genericName, ns).
			phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
		*createBackup(
			"acm-credentials-schedule-"+nameTs, ns,
		).phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
	}
	return struct {
		name    string
		backups []veleroapi.Backup
		want    string
		wantErr bool
	}{
		name:    "delayed sibling schedule submission (~90s, same cycle)",
		backups: backups,
		want:    genericName,
		wantErr: false,
	}
}

// buildAdjacentCycleCandidatesCase covers a short veleroSchedule interval
// (nothing today enforces a minimum - see siblingBackupNameWindow) placing
// two resources-generic candidates inside the matching window: one from
// the same cycle (a few seconds after the target) and one from an
// adjacent, later cycle (still within the window, but clearly the wrong
// backup). getVeleroBackupName must pick the nearest candidate, not
// whichever happens to come first in list order.
func buildAdjacentCycleCandidatesCase(ns string) struct {
	name    string
	backups []veleroapi.Backup
	want    string
	wantErr bool
} {
	nameTs := "20261024130016"
	nearGenericTs := "20261024130020" // 4s later - the real sibling
	farGenericTs := "20261024130500"  // 4m44s later - adjacent cycle, still inside the 5m window

	nearGenericName := "acm-resources-generic-schedule-" + nearGenericTs

	backups := []veleroapi.Backup{
		*createBackup(
			"acm-resources-schedule-"+nameTs, ns,
		).phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
		// Listed first deliberately, so a naive "first match wins" would
		// pick this wrong, adjacent-cycle candidate instead of the
		// nearer one below.
		*createBackup(
			"acm-resources-generic-schedule-"+farGenericTs, ns,
		).phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
		*createBackup(nearGenericName, ns).
			phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
		*createBackup(
			"acm-credentials-schedule-"+nameTs, ns,
		).phase(veleroapi.BackupPhaseCompleted).
			errors(0).
			labels(map[string]string{
				BackupScheduleClusterLabel: "hub1",
			}).object,
	}
	return struct {
		name    string
		backups []veleroapi.Backup
		want    string
		wantErr bool
	}{
		name:    "two in-window candidates from adjacent cycles: nearest wins",
		backups: backups,
		want:    nearGenericName,
		wantErr: false,
	}
}

func runGetBackupNameTestCase(
	t *testing.T,
	ns string,
	backups []veleroapi.Backup,
	wantName string,
	wantErr bool,
) {
	t.Helper()
	pinnedName := "acm-resources-schedule-20261024130016"

	testScheme := runtime.NewScheme()
	if err := veleroapi.AddToScheme(testScheme); err != nil {
		t.Fatalf("velero scheme: %s", err)
	}
	if err := corev1.AddToScheme(testScheme); err != nil {
		t.Fatalf("corev1 scheme: %s", err)
	}

	objs := make([]client.Object, 0, len(backups)+1)
	objs = append(objs, createNamespace(ns))
	for i := range backups {
		objs = append(objs, &backups[i])
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(objs...).
		Build()

	veleroBackups := &veleroapi.BackupList{}
	if err := fakeClient.List(
		context.Background(), veleroBackups,
		client.InNamespace(ns),
	); err != nil {
		t.Fatalf("list backups: %s", err)
	}

	gotName, _, err := getVeleroBackupName(
		context.Background(), fakeClient, ns,
		ResourcesGeneric, pinnedName, veleroBackups,
	)
	if wantErr && err == nil {
		t.Errorf("expected error but got nil")
	}
	if !wantErr && err != nil {
		t.Errorf("expected no error but got: %v", err)
	}
	if gotName != wantName {
		t.Errorf("name = %q, want %q", gotName, wantName)
	}
}

// Test_isOtherResourcesRunning tests detection of other running resource operations.
//
// This test validates the logic that determines whether other resource operations
// (backup schedules, restores) are currently running, ensuring proper coordination.
//
// Test Coverage:
// - Other restore operations detection
// - Backup schedule collision detection
// - Failed backup schedule handling
// - Resource operation conflict prevention
//
// Business Logic:
// This function prevents resource conflicts by detecting other running operations,
// ensuring proper serialization and avoiding interference between different
// backup and restore processes.
func Test_isOtherResourcesRunning(t *testing.T) {
	veleroNamespaceName := "default"
	restoreName := "restore-backup-name"
	backupName := "backup-name"

	restore := *createACMRestore(restoreName, veleroNamespaceName).
		syncRestoreWithNewBackups(true).
		restoreSyncInterval(metav1.Duration{Duration: time.Minute * 20}).
		cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
		veleroManagedClustersBackupName(latestBackupStr).
		veleroCredentialsBackupName(skipRestoreStr).
		veleroResourcesBackupName(backupName).object

	restoreOther := *createACMRestore("other-"+restoreName, veleroNamespaceName).
		syncRestoreWithNewBackups(true).
		restoreSyncInterval(metav1.Duration{Duration: time.Minute * 20}).
		cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
		veleroManagedClustersBackupName(latestBackupStr).
		veleroCredentialsBackupName(skipRestoreStr).
		veleroResourcesBackupName(backupName).object

	backupCollision := *createBackupSchedule(backupName+"-collision", veleroNamespaceName).
		phase(v1beta1.SchedulePhaseBackupCollision).
		object
	backupFailed := *createBackupSchedule(backupName+"-failed", veleroNamespaceName).
		object

	type args struct {
		ctx          context.Context
		c            client.Client
		restore      *v1beta1.Restore
		setupObjects []client.Object
		setupScheme  bool
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "isOtherResourcesRunning has error, CRD not installed",
			args: args{
				ctx:          context.Background(),
				restore:      &restore,
				setupObjects: []client.Object{},
				setupScheme:  false, // no scheme setup to simulate CRD not installed
			},
			want: "",
		},
		{
			name: "isOtherResourcesRunning has no errors, no backups found",
			args: args{
				ctx:          context.Background(),
				restore:      &restore,
				setupObjects: []client.Object{&restore},
				setupScheme:  true,
			},
			want: "",
		},
		{
			name: "isOtherResourcesRunning has no errors, backup found but in collision state",
			args: args{
				ctx:     context.Background(),
				restore: &restore,
				setupObjects: []client.Object{
					&restore,
					&backupCollision,
				},
				setupScheme: true,
			},
			want: "",
		},
		{
			name: "isOtherResourcesRunning has errors, backup found and not in collision state",
			args: args{
				ctx:     context.Background(),
				restore: &restore,
				setupObjects: []client.Object{
					&restore,
					&backupFailed,
				},
				setupScheme: true,
			},
			want: "This resource is ignored because BackupSchedule resource backup-name-failed is currently active, " +
				"before creating another resource verify that any active resources are removed.",
		},
		{
			name: "isOtherResourcesRunning has no errors, no another restore is running",
			args: args{
				ctx:     context.Background(),
				restore: &restore,
				setupObjects: []client.Object{
					&restore,
				},
				setupScheme: true,
			},
			want: "",
		},
		{
			name: "isOtherResourcesRunning has errors, another restore is running",
			args: args{
				ctx:     context.Background(),
				restore: &restore,
				setupObjects: []client.Object{
					&restore,
					&restoreOther,
				},
				setupScheme: true,
			},
			want: "This resource is ignored because Restore resource other-restore-backup-name is currently active, " +
				"before creating another resource verify that any active resources are removed.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup scheme
			testScheme := runtime.NewScheme()
			if tt.args.setupScheme {
				if err := v1beta1.AddToScheme(testScheme); err != nil {
					t.Fatalf("Error adding v1beta1 api to scheme: %s", err.Error())
				}
			}

			// Setup fake client
			fakeClient := fake.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(tt.args.setupObjects...).
				Build()

			tt.args.c = fakeClient

			got, _ := isOtherResourcesRunning(tt.args.ctx, tt.args.c, tt.args.restore)
			if got != tt.want {
				t.Errorf("isOtherResourcesRunning() returns = %v, want %v", got, tt.want)
			}
		})
	}
}

// Test_updateLabelsForActiveResources tests label management for active restore operations.
//
// This test validates the logic that updates labels on Velero restore resources
// to track active restore operations and enable proper resource correlation.
//
// Test Coverage:
// - Label updates for different resource types
// - Active resource tracking and identification
// - Velero restore resource labeling
// - Resource type specific label management
//
// Business Logic:
// This function maintains proper labeling of active restore resources,
// enabling tracking, monitoring, and correlation of restore operations
// across different resource types and components.
func Test_updateLabelsForActiveResources(t *testing.T) {
	type args struct {
		acmRestore             *v1beta1.Restore
		restype                ResourceType
		veleroRestoresToCreate map[ResourceType]*veleroapi.Restore
	}

	tests := []struct {
		name        string
		args        args
		want        bool
		wantResName string // the name of the restore after parsing the current state;
		// could have suffix -active if on the activation step
	}{
		{
			name: "Credentials (passive) restore - no changes, no activation label",
			args: args{
				restype: Credentials,
				acmRestore: createACMRestore("acm-restore", "ns").
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(latestBackupStr).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).object,
				veleroRestoresToCreate: map[ResourceType]*veleroapi.Restore{
					Credentials: createRestore("credentials-restore", "ns").object,
				},
			},
			want:        false,
			wantResName: "credentials-restore",
		},
		{
			name: "CredentialsActive with no ManagedCluster, should return false with -active suffix",
			args: args{
				restype: CredentialsActive,
				acmRestore: createACMRestore("acm-restore", "ns").
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(skipRestoreStr).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).object,
				veleroRestoresToCreate: map[ResourceType]*veleroapi.Restore{
					CredentialsActive: createRestore("credentials-restore", "ns").object,
				},
			},
			want:        false,
			wantResName: "credentials-restore-active",
		},
		{
			name: "CredentialsActive with ManagedCluster, should return true with -active suffix",
			args: args{
				restype: CredentialsActive,
				acmRestore: createACMRestore("acm-restore", "ns").
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(latestBackupStr).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).object,
				veleroRestoresToCreate: map[ResourceType]*veleroapi.Restore{
					CredentialsActive: createRestore("credentials-restore", "ns").object,
					ManagedClusters:   createRestore("clusters-restore", "ns").object,
				},
			},
			want:        true,
			wantResName: "credentials-restore-active",
		},
		{
			name: "CredentialsActive with backup name skip, no -active suffix",
			args: args{
				restype: CredentialsActive,
				acmRestore: createACMRestore("acm-restore", "ns").
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(latestBackupStr).
					veleroCredentialsBackupName(skipRestoreStr).
					veleroResourcesBackupName(latestBackupStr).object,
				veleroRestoresToCreate: map[ResourceType]*veleroapi.Restore{
					CredentialsActive: createRestore("credentials-restore", "ns").object,
					ManagedClusters:   createRestore("clusters-restore", "ns").object,
				},
			},
			want:        true,
			wantResName: "credentials-restore",
		},
		{
			name: "ResourcesGeneric (passive) restore - no changes, no activation label",
			args: args{
				restype: ResourcesGeneric,
				acmRestore: createACMRestore("acm-restore", "ns").
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(latestBackupStr).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).object,
				veleroRestoresToCreate: map[ResourceType]*veleroapi.Restore{
					ResourcesGeneric: createRestore("generic-restore", "ns").object,
				},
			},
			want:        false,
			wantResName: "generic-restore",
		},
		{
			name: "ResourcesGenericActive with ManagedCluster, should return false with -active suffix",
			args: args{
				restype: ResourcesGenericActive,
				acmRestore: createACMRestore("acm-restore", "ns").
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(latestBackupStr).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).object,
				veleroRestoresToCreate: map[ResourceType]*veleroapi.Restore{
					ResourcesGenericActive: createRestore("generic-restore", "ns").object,
					ManagedClusters:        createRestore("clusters-restore", "ns").object,
				},
			},
			want:        false,
			wantResName: "generic-restore-active",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a fake client for the test
			got := updateLabelsForActiveResources(
				tt.args.acmRestore, tt.args.restype, tt.args.veleroRestoresToCreate,
			)
			if got != tt.want {
				t.Errorf("error updating labels for: %s", tt.name)
			}
			if tt.wantResName != tt.args.veleroRestoresToCreate[tt.args.restype].Name {
				t.Errorf("The restore resource name should be  %v, but got %v",
					tt.wantResName, tt.args.veleroRestoresToCreate[tt.args.restype].Name)
			}
		})
	}
}

// Test_credentialsRestoreWithSpecificBackupName tests the bug fix for credentials restore
// when using specific backup names with managed clusters (non-sync mode).
//
// This test validates that when restoring credentials with:
// - Specific backup names (not "latest")
// - Managed clusters being restored
// - Sync mode disabled
//
// The credentials restore should:
// - NOT add activation label selector (should restore ALL credentials)
// - NOT add -active suffix to the restore name
// - Return true for isCredsClsOnActiveStep (PVC wait required)
func Test_credentialsRestoreWithSpecificBackupName(t *testing.T) {
	acmRestore := createACMRestore("acm-restore", "ns").
		cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
		veleroManagedClustersBackupName("acm-managed-clusters-schedule-20251029181055").
		veleroCredentialsBackupName("acm-credentials-schedule-20251029181055").
		veleroResourcesBackupName("acm-resources-schedule-20251029181055").object

	veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
		Credentials:     createRestore("credentials-restore", "ns").object,
		ManagedClusters: createRestore("clusters-restore", "ns").object,
	}

	// Call the function
	isCredsClsOnActiveStep := updateLabelsForActiveResources(
		acmRestore, Credentials, veleroRestoresToCreate,
	)

	// Verify return value (regular Credentials doesn't trigger PVC wait - only CredentialsActive does)
	if isCredsClsOnActiveStep {
		t.Errorf("Expected isCredsClsOnActiveStep to be false, got true")
	}

	// Verify restore name (should NOT have -active suffix)
	expectedName := "credentials-restore"
	actualName := veleroRestoresToCreate[Credentials].Name
	if actualName != expectedName {
		t.Errorf("Expected restore name %s, got %s", expectedName, actualName)
	}

	// Verify NO activation label selector is added
	credsRestore := veleroRestoresToCreate[Credentials]
	if hasActivationLabel(*credsRestore) {
		t.Errorf("Credentials restore should NOT have activation label selector in non-sync mode with specific backup names")
	}
}

// Test_credentialsPassiveRestore tests regular Credentials restore (passive resources).
//
// This test validates that when restoring with regular Credentials type:
// - Managed clusters set to "skip"
// - Specific credentials backup name
//
// The Credentials restore should:
// - NOT get labels/name changes from updateLabelsForActiveResources (handled elsewhere)
// - NOT add -active suffix to the restore name
// - Return false for isCredsClsOnActiveStep (no PVC wait needed)
//
// Note: The "NotIn cluster-activation" label is added in initVeleroRestores at line 709-718,
// not in updateLabelsForActiveResources which only handles CredentialsActive/ResourcesGenericActive.
func Test_credentialsPassiveRestore(t *testing.T) {
	acmRestore := createACMRestore("acm-restore", "ns").
		cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
		veleroManagedClustersBackupName("skip").
		veleroCredentialsBackupName("acm-credentials-schedule-20251029181055").
		veleroResourcesBackupName("skip").object

	veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
		Credentials: createRestore("credentials-restore", "ns").object,
	}

	// Call the function
	isCredsClsOnActiveStep := updateLabelsForActiveResources(
		acmRestore, Credentials, veleroRestoresToCreate,
	)

	// Verify return value (should be false - updateLabelsForActiveResources doesn't process regular Credentials)
	if isCredsClsOnActiveStep {
		t.Errorf("Expected isCredsClsOnActiveStep to be false, got true")
	}

	// Verify restore name (should NOT have -active suffix)
	expectedName := "credentials-restore"
	actualName := veleroRestoresToCreate[Credentials].Name
	if actualName != expectedName {
		t.Errorf("Expected restore name %s, got %s", expectedName, actualName)
	}

	// Verify that updateLabelsForActiveResources doesn't modify regular Credentials
	// (the "NotIn cluster-activation" label is added in initVeleroRestores, not here)
	credsRestore := veleroRestoresToCreate[Credentials]
	if hasActivationLabel(*credsRestore) {
		t.Errorf("Regular Credentials restore should NOT have activation label added by updateLabelsForActiveResources")
	}
}

// Test_restoreCase1_SkipClustersLatestCredsSync tests Case 1:
// ManagedClusters=skip, Credentials=latest, Resources=latest, Sync=true
//
// Expected: Credentials and ResourcesGeneric with NO label selector, no -active suffix
func Test_restoreCase1_SkipClustersLatestCredsSync(t *testing.T) {
	skipRestoreStr := "skip"
	latestBackupStr := "latest"

	// Test Credentials
	t.Run("Credentials", func(t *testing.T) {
		acmRestore := createACMRestore("acm-restore", "ns").
			cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
			veleroManagedClustersBackupName(skipRestoreStr).
			veleroCredentialsBackupName(latestBackupStr).
			veleroResourcesBackupName(latestBackupStr).
			syncRestoreWithNewBackups(true).
			restoreSyncInterval(metav1.Duration{Duration: time.Minute * 20}).object

		veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
			Credentials: createRestore("credentials-restore", "ns").object,
		}

		isCredsClsOnActiveStep := updateLabelsForActiveResources(
			acmRestore, Credentials, veleroRestoresToCreate,
		)

		if isCredsClsOnActiveStep {
			t.Errorf("Expected isCredsClsOnActiveStep=false, got true")
		}

		restoreObj := veleroRestoresToCreate[Credentials]
		if hasActivationLabel(*restoreObj) {
			t.Errorf("Expected NO label selector")
		}

		if strings.HasSuffix(restoreObj.Name, "-active") {
			t.Errorf("Expected no -active suffix")
		}
	})

	// Test ResourcesGeneric
	t.Run("ResourcesGeneric", func(t *testing.T) {
		acmRestore := createACMRestore("acm-restore", "ns").
			cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
			veleroManagedClustersBackupName(skipRestoreStr).
			veleroCredentialsBackupName(latestBackupStr).
			veleroResourcesBackupName(latestBackupStr).
			syncRestoreWithNewBackups(true).
			restoreSyncInterval(metav1.Duration{Duration: time.Minute * 20}).object

		veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
			ResourcesGeneric: createRestore("generic-restore", "ns").object,
		}

		isCredsClsOnActiveStep := updateLabelsForActiveResources(
			acmRestore, ResourcesGeneric, veleroRestoresToCreate,
		)

		if isCredsClsOnActiveStep {
			t.Errorf("Expected isCredsClsOnActiveStep=false, got true")
		}

		restoreObj := veleroRestoresToCreate[ResourcesGeneric]
		if hasActivationLabel(*restoreObj) {
			t.Errorf("Expected NO label selector")
		}

		if strings.HasSuffix(restoreObj.Name, "-active") {
			t.Errorf("Expected no -active suffix")
		}
	})
}

// Test_restoreCase2_SkipClustersLatestCredsNoSync tests Case 2:
// ManagedClusters=skip, Credentials=latest, Resources=latest, Sync=false
//
// Expected: Credentials and ResourcesGeneric with NO label selector, no -active suffix
func Test_restoreCase2_SkipClustersLatestCredsNoSync(t *testing.T) {
	skipRestoreStr := "skip"
	latestBackupStr := "latest"

	// Test Credentials
	t.Run("Credentials", func(t *testing.T) {
		acmRestore := createACMRestore("acm-restore", "ns").
			cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
			veleroManagedClustersBackupName(skipRestoreStr).
			veleroCredentialsBackupName(latestBackupStr).
			veleroResourcesBackupName(latestBackupStr).object

		veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
			Credentials: createRestore("credentials-restore", "ns").object,
		}

		isCredsClsOnActiveStep := updateLabelsForActiveResources(
			acmRestore, Credentials, veleroRestoresToCreate,
		)

		if isCredsClsOnActiveStep {
			t.Errorf("Expected isCredsClsOnActiveStep=false, got true")
		}

		restoreObj := veleroRestoresToCreate[Credentials]
		if hasActivationLabel(*restoreObj) {
			t.Errorf("Expected NO label selector")
		}

		if strings.HasSuffix(restoreObj.Name, "-active") {
			t.Errorf("Expected no -active suffix")
		}
	})

	// Test ResourcesGeneric
	t.Run("ResourcesGeneric", func(t *testing.T) {
		acmRestore := createACMRestore("acm-restore", "ns").
			cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
			veleroManagedClustersBackupName(skipRestoreStr).
			veleroCredentialsBackupName(latestBackupStr).
			veleroResourcesBackupName(latestBackupStr).object

		veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
			ResourcesGeneric: createRestore("generic-restore", "ns").object,
		}

		isCredsClsOnActiveStep := updateLabelsForActiveResources(
			acmRestore, ResourcesGeneric, veleroRestoresToCreate,
		)

		if isCredsClsOnActiveStep {
			t.Errorf("Expected isCredsClsOnActiveStep=false, got true")
		}

		restoreObj := veleroRestoresToCreate[ResourcesGeneric]
		if hasActivationLabel(*restoreObj) {
			t.Errorf("Expected NO label selector")
		}

		if strings.HasSuffix(restoreObj.Name, "-active") {
			t.Errorf("Expected no -active suffix")
		}
	})
}

// Test_restoreCase3_LatestClustersLatestCredsNoSync tests Case 3:
// ManagedClusters=latest, Credentials=latest, Resources=latest, Sync=false
//
// Expected: NO label selector for both Credentials and ResourcesGeneric
func Test_restoreCase3_LatestClustersLatestCredsNoSync(t *testing.T) {
	latestBackupStr := "latest"

	// Test Credentials (passive)
	t.Run("Credentials", func(t *testing.T) {
		acmRestore := createACMRestore("acm-restore", "ns").
			cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
			veleroManagedClustersBackupName(latestBackupStr).
			veleroCredentialsBackupName(latestBackupStr).
			veleroResourcesBackupName(latestBackupStr).object

		veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
			Credentials:     createRestore("credentials-restore", "ns").object,
			ManagedClusters: createRestore("clusters-restore", "ns").object,
		}

		isCredsClsOnActiveStep := updateLabelsForActiveResources(
			acmRestore, Credentials, veleroRestoresToCreate,
		)

		// Regular Credentials doesn't trigger PVC wait - only CredentialsActive does
		if isCredsClsOnActiveStep {
			t.Errorf("Expected isCredsClsOnActiveStep=false, got true")
		}

		restoreObj := veleroRestoresToCreate[Credentials]
		if hasActivationLabel(*restoreObj) {
			t.Errorf("Expected NO label selector from updateLabelsForActiveResources")
		}

		if strings.HasSuffix(restoreObj.Name, "-active") {
			t.Errorf("Expected no -active suffix")
		}
	})

	// Test ResourcesGeneric
	t.Run("ResourcesGeneric", func(t *testing.T) {
		acmRestore := createACMRestore("acm-restore", "ns").
			cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
			veleroManagedClustersBackupName(latestBackupStr).
			veleroCredentialsBackupName(latestBackupStr).
			veleroResourcesBackupName(latestBackupStr).object

		veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
			ResourcesGeneric: createRestore("generic-restore", "ns").object,
			Resources:        createRestore("resources-restore", "ns").object,
			ManagedClusters:  createRestore("clusters-restore", "ns").object,
		}

		isCredsClsOnActiveStep := updateLabelsForActiveResources(
			acmRestore, ResourcesGeneric, veleroRestoresToCreate,
		)

		if isCredsClsOnActiveStep {
			t.Errorf("Expected isCredsClsOnActiveStep=false, got true")
		}

		restoreObj := veleroRestoresToCreate[ResourcesGeneric]
		if hasActivationLabel(*restoreObj) {
			t.Errorf("Expected NO label selector")
		}

		if strings.HasSuffix(restoreObj.Name, "-active") {
			t.Errorf("Expected no -active suffix")
		}
	})
}

// Test_restoreCase4_CredentialsActiveWithManagedClusters tests Case 4:
// ManagedClusters=latest, CredentialsActive (for active secrets)
//
// Expected: CredentialsActive with In cluster-activation label and -active suffix
func Test_restoreCase4_CredentialsActiveWithManagedClusters(t *testing.T) {
	skipRestoreStr := "skip"
	latestBackupStr := "latest"

	// Test CredentialsActive
	t.Run("CredentialsActive", func(t *testing.T) {
		acmRestore := createACMRestore("acm-restore", "ns").
			cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
			veleroManagedClustersBackupName(latestBackupStr).
			veleroCredentialsBackupName(latestBackupStr).
			veleroResourcesBackupName(latestBackupStr).object

		veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
			CredentialsActive: createRestore("credentials-restore", "ns").object,
			ManagedClusters:   createRestore("clusters-restore", "ns").object,
		}

		isCredsClsOnActiveStep := updateLabelsForActiveResources(
			acmRestore, CredentialsActive, veleroRestoresToCreate,
		)

		if !isCredsClsOnActiveStep {
			t.Errorf("Expected isCredsClsOnActiveStep=true, got false")
		}

		restoreObj := veleroRestoresToCreate[CredentialsActive]
		if !hasActivationLabel(*restoreObj) {
			t.Errorf("Expected In cluster-activation label selector")
		}

		// Verify it's In
		if restoreObj.Spec.LabelSelector != nil {
			for _, req := range restoreObj.Spec.LabelSelector.MatchExpressions {
				if req.Key == backupCredsClusterLabel && req.Operator != "In" {
					t.Errorf("Expected operator In, got %s", req.Operator)
				}
			}
		}

		if !strings.HasSuffix(restoreObj.Name, "-active") {
			t.Errorf("Expected -active suffix, got %s", restoreObj.Name)
		}
	})

	// Test ResourcesGeneric
	t.Run("ResourcesGeneric", func(t *testing.T) {
		acmRestore := createACMRestore("acm-restore", "ns").
			cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
			veleroManagedClustersBackupName(latestBackupStr).
			veleroCredentialsBackupName(skipRestoreStr).
			veleroResourcesBackupName(latestBackupStr).object

		veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
			ResourcesGeneric: createRestore("generic-restore", "ns").object,
			Resources:        createRestore("resources-restore", "ns").object,
			ManagedClusters:  createRestore("clusters-restore", "ns").object,
		}

		isCredsClsOnActiveStep := updateLabelsForActiveResources(
			acmRestore, ResourcesGeneric, veleroRestoresToCreate,
		)

		if isCredsClsOnActiveStep {
			t.Errorf("Expected isCredsClsOnActiveStep=false, got true")
		}

		restoreObj := veleroRestoresToCreate[ResourcesGeneric]
		if hasActivationLabel(*restoreObj) {
			t.Errorf("Expected NO label selector")
		}

		if strings.HasSuffix(restoreObj.Name, "-active") {
			t.Errorf("Expected no -active suffix")
		}
	})
}

// Test_restoreCase5_ActiveResourcesWithManagedClusters tests Case 5:
// ManagedClusters=latest, using CredentialsActive and ResourcesGenericActive types
//
// Expected: Both CredentialsActive and ResourcesGenericActive with In cluster-activation and -active suffix
func Test_restoreCase5_ActiveResourcesWithManagedClusters(t *testing.T) {
	latestBackupStr := "latest"

	// Test CredentialsActive
	t.Run("CredentialsActive", func(t *testing.T) {
		acmRestore := createACMRestore("acm-restore", "ns").
			cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
			veleroManagedClustersBackupName(latestBackupStr).
			veleroCredentialsBackupName(latestBackupStr).
			veleroResourcesBackupName(latestBackupStr).object

		veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
			CredentialsActive: createRestore("credentials-restore", "ns").object,
			ManagedClusters:   createRestore("clusters-restore", "ns").object,
		}

		isCredsClsOnActiveStep := updateLabelsForActiveResources(
			acmRestore, CredentialsActive, veleroRestoresToCreate,
		)

		if !isCredsClsOnActiveStep {
			t.Errorf("Expected isCredsClsOnActiveStep=true, got false")
		}

		restoreObj := veleroRestoresToCreate[CredentialsActive]
		if !hasActivationLabel(*restoreObj) {
			t.Errorf("Expected In cluster-activation label selector")
		}

		// Verify it's In
		if restoreObj.Spec.LabelSelector != nil {
			for _, req := range restoreObj.Spec.LabelSelector.MatchExpressions {
				if req.Key == backupCredsClusterLabel && req.Operator != "In" {
					t.Errorf("Expected operator In, got %s", req.Operator)
				}
			}
		}

		if !strings.HasSuffix(restoreObj.Name, "-active") {
			t.Errorf("Expected -active suffix, got %s", restoreObj.Name)
		}
	})

	// Test ResourcesGenericActive
	t.Run("ResourcesGenericActive", func(t *testing.T) {
		acmRestore := createACMRestore("acm-restore", "ns").
			cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
			veleroManagedClustersBackupName(latestBackupStr).
			veleroCredentialsBackupName(latestBackupStr).
			veleroResourcesBackupName(latestBackupStr).object

		veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
			ResourcesGenericActive: createRestore("generic-restore", "ns").object,
			ManagedClusters:        createRestore("clusters-restore", "ns").object,
		}

		isCredsClsOnActiveStep := updateLabelsForActiveResources(
			acmRestore, ResourcesGenericActive, veleroRestoresToCreate,
		)

		if isCredsClsOnActiveStep {
			t.Errorf("Expected isCredsClsOnActiveStep=false, got true")
		}

		restoreObj := veleroRestoresToCreate[ResourcesGenericActive]
		if !hasActivationLabel(*restoreObj) {
			t.Errorf("Expected In cluster-activation label selector")
		}

		// Verify it's In
		if restoreObj.Spec.LabelSelector != nil {
			for _, req := range restoreObj.Spec.LabelSelector.MatchExpressions {
				if req.Key == backupCredsClusterLabel && req.Operator != "In" {
					t.Errorf("Expected operator In, got %s", req.Operator)
				}
			}
		}

		if !strings.HasSuffix(restoreObj.Name, "-active") {
			t.Errorf("Expected -active suffix, got %s", restoreObj.Name)
		}
	})
}

// Test_restoreCase6_SkipClustersLatestCredsLatestResourcesNoSync tests Case 6:
// ManagedClusters=skip, Credentials=latest, Resources=latest, Sync=false
//
// Expected: Both Credentials and ResourcesGeneric with NO label selector, no -active suffix
func Test_restoreCase6_SkipClustersLatestCredsLatestResourcesNoSync(t *testing.T) {
	skipRestoreStr := "skip"
	latestBackupStr := "latest"

	// Test Credentials
	t.Run("Credentials", func(t *testing.T) {
		acmRestore := createACMRestore("acm-restore", "ns").
			cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
			veleroManagedClustersBackupName(skipRestoreStr).
			veleroCredentialsBackupName(latestBackupStr).
			veleroResourcesBackupName(latestBackupStr).object

		veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
			Credentials: createRestore("credentials-restore", "ns").object,
		}

		isCredsClsOnActiveStep := updateLabelsForActiveResources(
			acmRestore, Credentials, veleroRestoresToCreate,
		)

		if isCredsClsOnActiveStep {
			t.Errorf("Expected isCredsClsOnActiveStep=false, got true")
		}

		restoreObj := veleroRestoresToCreate[Credentials]
		if hasActivationLabel(*restoreObj) {
			t.Errorf("Expected NO label selector")
		}

		if strings.HasSuffix(restoreObj.Name, "-active") {
			t.Errorf("Expected no -active suffix")
		}
	})

	// Test ResourcesGeneric
	t.Run("ResourcesGeneric", func(t *testing.T) {
		acmRestore := createACMRestore("acm-restore", "ns").
			cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
			veleroManagedClustersBackupName(skipRestoreStr).
			veleroCredentialsBackupName(latestBackupStr).
			veleroResourcesBackupName(latestBackupStr).object

		veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
			ResourcesGeneric: createRestore("generic-restore", "ns").object,
		}

		isCredsClsOnActiveStep := updateLabelsForActiveResources(
			acmRestore, ResourcesGeneric, veleroRestoresToCreate,
		)

		if isCredsClsOnActiveStep {
			t.Errorf("Expected isCredsClsOnActiveStep=false, got true")
		}

		restoreObj := veleroRestoresToCreate[ResourcesGeneric]
		if hasActivationLabel(*restoreObj) {
			t.Errorf("Expected NO label selector")
		}

		if strings.HasSuffix(restoreObj.Name, "-active") {
			t.Errorf("Expected no -active suffix")
		}
	})
}

// Test_restoreCase7_SpecificBackupNamesNoSync tests Case 7:
// ManagedClusters=name, Credentials=name, Resources=name, Sync=false
//
// Expected: NO label selector for both Credentials and ResourcesGeneric
func Test_restoreCase7_SpecificBackupNamesNoSync(t *testing.T) {
	specificBackupName := "acm-credentials-schedule-20251029181055"

	// Test Credentials (passive)
	t.Run("Credentials", func(t *testing.T) {
		acmRestore := createACMRestore("acm-restore", "ns").
			cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
			veleroManagedClustersBackupName(specificBackupName).
			veleroCredentialsBackupName(specificBackupName).
			veleroResourcesBackupName(specificBackupName).object

		veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
			Credentials:     createRestore("credentials-restore", "ns").object,
			ManagedClusters: createRestore("clusters-restore", "ns").object,
		}

		isCredsClsOnActiveStep := updateLabelsForActiveResources(
			acmRestore, Credentials, veleroRestoresToCreate,
		)

		// Regular Credentials doesn't trigger PVC wait - only CredentialsActive does
		if isCredsClsOnActiveStep {
			t.Errorf("Expected isCredsClsOnActiveStep=false, got true")
		}

		restoreObj := veleroRestoresToCreate[Credentials]
		if hasActivationLabel(*restoreObj) {
			t.Errorf("Expected NO label selector from updateLabelsForActiveResources")
		}

		if strings.HasSuffix(restoreObj.Name, "-active") {
			t.Errorf("Expected no -active suffix")
		}
	})

	// Test ResourcesGeneric
	t.Run("ResourcesGeneric", func(t *testing.T) {
		acmRestore := createACMRestore("acm-restore", "ns").
			cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
			veleroManagedClustersBackupName(specificBackupName).
			veleroCredentialsBackupName(specificBackupName).
			veleroResourcesBackupName(specificBackupName).object

		veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
			ResourcesGeneric: createRestore("generic-restore", "ns").object,
			Resources:        createRestore("resources-restore", "ns").object,
			ManagedClusters:  createRestore("clusters-restore", "ns").object,
		}

		isCredsClsOnActiveStep := updateLabelsForActiveResources(
			acmRestore, ResourcesGeneric, veleroRestoresToCreate,
		)

		if isCredsClsOnActiveStep {
			t.Errorf("Expected isCredsClsOnActiveStep=false, got true")
		}

		restoreObj := veleroRestoresToCreate[ResourcesGeneric]
		if hasActivationLabel(*restoreObj) {
			t.Errorf("Expected NO label selector")
		}

		if strings.HasSuffix(restoreObj.Name, "-active") {
			t.Errorf("Expected no -active suffix")
		}
	})
}

// Test_restoreCase8_SkipClustersSpecificBackupNamesNoSync tests Case 8:
// ManagedClusters=skip, Credentials=name, Resources=name, Sync=false
//
// Expected: Both Credentials and ResourcesGeneric with NO label selector, no -active suffix
func Test_restoreCase8_SkipClustersSpecificBackupNamesNoSync(t *testing.T) {
	skipRestoreStr := "skip"
	specificBackupName := "acm-credentials-schedule-20251029181055"

	// Test Credentials
	t.Run("Credentials", func(t *testing.T) {
		acmRestore := createACMRestore("acm-restore", "ns").
			cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
			veleroManagedClustersBackupName(skipRestoreStr).
			veleroCredentialsBackupName(specificBackupName).
			veleroResourcesBackupName(specificBackupName).object

		veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
			Credentials: createRestore("credentials-restore", "ns").object,
		}

		isCredsClsOnActiveStep := updateLabelsForActiveResources(
			acmRestore, Credentials, veleroRestoresToCreate,
		)

		if isCredsClsOnActiveStep {
			t.Errorf("Expected isCredsClsOnActiveStep=false, got true")
		}

		restoreObj := veleroRestoresToCreate[Credentials]
		if hasActivationLabel(*restoreObj) {
			t.Errorf("Expected NO label selector")
		}

		if strings.HasSuffix(restoreObj.Name, "-active") {
			t.Errorf("Expected no -active suffix")
		}
	})

	// Test ResourcesGeneric
	t.Run("ResourcesGeneric", func(t *testing.T) {
		acmRestore := createACMRestore("acm-restore", "ns").
			cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
			veleroManagedClustersBackupName(skipRestoreStr).
			veleroCredentialsBackupName(specificBackupName).
			veleroResourcesBackupName(specificBackupName).object

		veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
			ResourcesGeneric: createRestore("generic-restore", "ns").object,
		}

		isCredsClsOnActiveStep := updateLabelsForActiveResources(
			acmRestore, ResourcesGeneric, veleroRestoresToCreate,
		)

		if isCredsClsOnActiveStep {
			t.Errorf("Expected isCredsClsOnActiveStep=false, got true")
		}

		restoreObj := veleroRestoresToCreate[ResourcesGeneric]
		if hasActivationLabel(*restoreObj) {
			t.Errorf("Expected NO label selector")
		}

		if strings.HasSuffix(restoreObj.Name, "-active") {
			t.Errorf("Expected no -active suffix")
		}
	})
}

// Test_restoreLabelSelectorScenarios tests all 8 restore scenarios for correct label selector behavior.
//
// This comprehensive test validates that label selectors are correctly applied based on:
// - Whether managed clusters are being restored (latest/name vs skip)
// - Whether sync mode is enabled
// - Whether credentials/resources were originally set to skip
func Test_restoreLabelSelectorScenarios(t *testing.T) {
	skipRestoreStr := "skip"
	latestBackupStr := "latest"
	specificBackupName := "acm-credentials-schedule-20251029181055"

	tests := []struct {
		name                  string
		managedClusters       string
		credentials           string
		resources             string
		sync                  bool
		resourceType          ResourceType
		wantLabelSelector     string // "In", "NotIn", or "none"
		wantActiveSuffix      bool
		wantIsCredsActiveStep bool
	}{
		// Case 1: ManagedClusters=skip, Credentials=latest, Resources=latest, Sync=true
		{
			name:                  "Case1-Credentials: skip clusters, latest creds, sync=true",
			managedClusters:       skipRestoreStr,
			credentials:           latestBackupStr,
			resources:             latestBackupStr,
			sync:                  true,
			resourceType:          Credentials,
			wantLabelSelector:     "none",
			wantActiveSuffix:      false,
			wantIsCredsActiveStep: false,
		},
		{
			name:                  "Case1-ResourcesGeneric: skip clusters, latest resources, sync=true",
			managedClusters:       skipRestoreStr,
			credentials:           latestBackupStr,
			resources:             latestBackupStr,
			sync:                  true,
			resourceType:          ResourcesGeneric,
			wantLabelSelector:     "none",
			wantActiveSuffix:      false,
			wantIsCredsActiveStep: false,
		},
		// Case 2: ManagedClusters=skip, Credentials=latest, Resources=latest, Sync=false
		{
			name:                  "Case2-Credentials: skip clusters, latest creds, sync=false",
			managedClusters:       skipRestoreStr,
			credentials:           latestBackupStr,
			resources:             latestBackupStr,
			sync:                  false,
			resourceType:          Credentials,
			wantLabelSelector:     "none",
			wantActiveSuffix:      false,
			wantIsCredsActiveStep: false,
		},
		{
			name:                  "Case2-ResourcesGeneric: skip clusters, latest resources, sync=false",
			managedClusters:       skipRestoreStr,
			credentials:           latestBackupStr,
			resources:             latestBackupStr,
			sync:                  false,
			resourceType:          ResourcesGeneric,
			wantLabelSelector:     "none",
			wantActiveSuffix:      false,
			wantIsCredsActiveStep: false,
		},
		// Case 3: ManagedClusters=latest, Credentials=latest, Resources=latest, Sync=false
		{
			name:                  "Case3-Credentials: latest clusters, latest creds, sync=false",
			managedClusters:       latestBackupStr,
			credentials:           latestBackupStr,
			resources:             latestBackupStr,
			sync:                  false,
			resourceType:          Credentials,
			wantLabelSelector:     "none",
			wantActiveSuffix:      false,
			wantIsCredsActiveStep: false, // Regular Credentials doesn't trigger PVC wait
		},
		{
			name:                  "Case3-ResourcesGeneric: latest clusters, latest resources, sync=false",
			managedClusters:       latestBackupStr,
			credentials:           latestBackupStr,
			resources:             latestBackupStr,
			sync:                  false,
			resourceType:          ResourcesGeneric,
			wantLabelSelector:     "none",
			wantActiveSuffix:      false,
			wantIsCredsActiveStep: false,
		},
		// Case 4: ManagedClusters=latest, Credentials=skip, Resources=latest, Sync=false
		{
			name:                  "Case4-CredentialsActive: latest clusters, latest creds, sync=false",
			managedClusters:       latestBackupStr,
			credentials:           latestBackupStr,
			resources:             latestBackupStr,
			sync:                  false,
			resourceType:          CredentialsActive,
			wantLabelSelector:     "In",
			wantActiveSuffix:      true,
			wantIsCredsActiveStep: true,
		},
		{
			name:                  "Case4-ResourcesGeneric: latest clusters, skip creds, latest resources, sync=false",
			managedClusters:       latestBackupStr,
			credentials:           skipRestoreStr,
			resources:             latestBackupStr,
			sync:                  false,
			resourceType:          ResourcesGeneric,
			wantLabelSelector:     "none",
			wantActiveSuffix:      false,
			wantIsCredsActiveStep: false,
		},
		// Case 5: ManagedClusters=latest, Credentials=skip, Resources=skip, Sync=false
		{
			name:                  "Case5-CredentialsActive: latest clusters, latest creds, sync=false",
			managedClusters:       latestBackupStr,
			credentials:           latestBackupStr,
			resources:             latestBackupStr,
			sync:                  false,
			resourceType:          CredentialsActive,
			wantLabelSelector:     "In",
			wantActiveSuffix:      true,
			wantIsCredsActiveStep: true,
		},
		{
			name:                  "Case5-ResourcesGenericActive: latest clusters, latest resources, sync=false",
			managedClusters:       latestBackupStr,
			credentials:           latestBackupStr,
			resources:             latestBackupStr,
			sync:                  false,
			resourceType:          ResourcesGenericActive,
			wantLabelSelector:     "In",
			wantActiveSuffix:      true,
			wantIsCredsActiveStep: false,
		},
		// Case 7: ManagedClusters=name, Credentials=name, Resources=name, Sync=false
		{
			name:                  "Case7-Credentials: specific backup names, sync=false",
			managedClusters:       specificBackupName,
			credentials:           specificBackupName,
			resources:             specificBackupName,
			sync:                  false,
			resourceType:          Credentials,
			wantLabelSelector:     "none",
			wantActiveSuffix:      false,
			wantIsCredsActiveStep: false, // Regular Credentials doesn't trigger PVC wait
		},
		{
			name:                  "Case7-ResourcesGeneric: specific backup names, sync=false",
			managedClusters:       specificBackupName,
			credentials:           specificBackupName,
			resources:             specificBackupName,
			sync:                  false,
			resourceType:          ResourcesGeneric,
			wantLabelSelector:     "none",
			wantActiveSuffix:      false,
			wantIsCredsActiveStep: false,
		},
		// Case 8: ManagedClusters=skip, Credentials=name, Resources=name, Sync=false
		{
			name:                  "Case8-Credentials: skip clusters, specific backup names, sync=false",
			managedClusters:       skipRestoreStr,
			credentials:           specificBackupName,
			resources:             specificBackupName,
			sync:                  false,
			resourceType:          Credentials,
			wantLabelSelector:     "none",
			wantActiveSuffix:      false,
			wantIsCredsActiveStep: false,
		},
		{
			name:                  "Case8-ResourcesGeneric: skip clusters, specific backup names, sync=false",
			managedClusters:       skipRestoreStr,
			credentials:           specificBackupName,
			resources:             specificBackupName,
			sync:                  false,
			resourceType:          ResourcesGeneric,
			wantLabelSelector:     "none",
			wantActiveSuffix:      false,
			wantIsCredsActiveStep: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create ACM restore
			restoreBuilder := createACMRestore("acm-restore", "ns").
				cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
				veleroManagedClustersBackupName(tt.managedClusters).
				veleroCredentialsBackupName(tt.credentials).
				veleroResourcesBackupName(tt.resources)

			if tt.sync {
				restoreBuilder = restoreBuilder.syncRestoreWithNewBackups(true).
					restoreSyncInterval(metav1.Duration{Duration: time.Minute * 20})
			}

			acmRestore := restoreBuilder.object

			// Create velero restores map
			veleroRestoresToCreate := make(map[ResourceType]*veleroapi.Restore)

			if tt.managedClusters != skipRestoreStr {
				veleroRestoresToCreate[ManagedClusters] = createRestore("clusters-restore", "ns").object
			}

			switch tt.resourceType {
			case Credentials:
				veleroRestoresToCreate[Credentials] = createRestore("credentials-restore", "ns").object
			case CredentialsActive:
				veleroRestoresToCreate[CredentialsActive] = createRestore("credentials-active-restore", "ns").object
			case ResourcesGeneric:
				veleroRestoresToCreate[ResourcesGeneric] = createRestore("generic-restore", "ns").object
				if tt.resources != skipRestoreStr {
					veleroRestoresToCreate[Resources] = createRestore("resources-restore", "ns").object
				}
			case ResourcesGenericActive:
				veleroRestoresToCreate[ResourcesGenericActive] = createRestore("generic-active-restore", "ns").object
				if tt.resources != skipRestoreStr {
					veleroRestoresToCreate[Resources] = createRestore("resources-restore", "ns").object
				}
			}

			// Call the function
			isCredsClsOnActiveStep := updateLabelsForActiveResources(
				acmRestore, tt.resourceType, veleroRestoresToCreate,
			)

			// Verify isCredsClsOnActiveStep
			if isCredsClsOnActiveStep != tt.wantIsCredsActiveStep {
				t.Errorf("Expected isCredsClsOnActiveStep=%v, got %v", tt.wantIsCredsActiveStep, isCredsClsOnActiveStep)
			}

			// Verify label selector
			restoreObj := veleroRestoresToCreate[tt.resourceType]
			hasLabel := hasActivationLabel(*restoreObj)

			switch tt.wantLabelSelector {
			case "In":
				if !hasLabel {
					t.Errorf("Expected 'In cluster-activation' label selector, but not found")
				}
				// Verify it's "In" not "NotIn"
				if restoreObj.Spec.LabelSelector != nil {
					for _, req := range restoreObj.Spec.LabelSelector.MatchExpressions {
						if req.Key == backupCredsClusterLabel && req.Operator != "In" {
							t.Errorf("Expected operator 'In', got '%s'", req.Operator)
						}
					}
				}
			case "NotIn":
				if !hasLabel {
					t.Errorf("Expected 'NotIn cluster-activation' label selector, but not found")
				}
				// Verify it's "NotIn" not "In"
				if restoreObj.Spec.LabelSelector != nil {
					for _, req := range restoreObj.Spec.LabelSelector.MatchExpressions {
						if req.Key == backupCredsClusterLabel && req.Operator != "NotIn" {
							t.Errorf("Expected operator 'NotIn', got '%s'", req.Operator)
						}
					}
				}
			case "none":
				if hasLabel {
					t.Errorf("Expected NO label selector, but found one")
				}
			}

			// Verify -active suffix
			hasActiveSuffix := strings.HasSuffix(restoreObj.Name, "-active")
			if hasActiveSuffix != tt.wantActiveSuffix {
				t.Errorf("Expected -active suffix=%v, got %v (name: %s)", tt.wantActiveSuffix, hasActiveSuffix, restoreObj.Name)
			}
		})
	}
}

// Test_isPVCInitializationStep tests detection of PVC initialization requirements.
//
// This test validates the logic that determines whether PVC (Persistent Volume Claim)
// initialization is required as part of the restore process.
//
// Test Coverage:
// - PVC initialization requirement detection
// - Velero restore list analysis for PVC needs
// - Different restore configurations and PVC scenarios
// - Storage-related restore step identification
//
// Business Logic:
// This function determines when PVC initialization is needed during restore
// operations, ensuring proper storage setup and volume handling for restored
// applications that require persistent storage.
func Test_isPVCInitializationStep(t *testing.T) {
	type args struct {
		acmRestore        *v1beta1.Restore
		veleroRestoreList veleroapi.RestoreList
	}

	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			name: "sync restore with ManagedCluster skip, should return false",
			args: args{
				acmRestore: createACMRestore("acm-restore", "ns").
					syncRestoreWithNewBackups(true).
					restoreSyncInterval(metav1.Duration{Duration: time.Minute * 20}).
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(skipRestoreStr).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).object,
				veleroRestoreList: veleroapi.RestoreList{},
			},
			want: false,
		},
		{
			name: "no sync and ManagedCluster is skipped, should return false",
			args: args{
				acmRestore: createACMRestore("acm-restore", "ns").
					syncRestoreWithNewBackups(false).
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(skipRestoreStr).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).object,
				veleroRestoreList: veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						*createRestore("credentials-restore", "ns").
							scheduleName(veleroScheduleNames[Credentials]).
							object,
					},
				},
			},
			want: false,
		},
		{
			name: "sync restore with ManagedCluster, and only credentials restore, should return true",
			args: args{
				acmRestore: createACMRestore("acm-restore", "ns").
					syncRestoreWithNewBackups(true).
					restoreSyncInterval(metav1.Duration{Duration: time.Minute * 20}).
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(latestBackupStr).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).object,
				veleroRestoreList: veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						*createRestore("credentials-restore", "ns").
							scheduleName(veleroScheduleNames[Credentials]).
							object,
					},
				},
			},
			want: true,
		},
		{
			name: "sync restore with ManagedCluster, and credentials plus generic restored, should return true",
			args: args{
				acmRestore: createACMRestore("acm-restore", "ns").
					syncRestoreWithNewBackups(true).
					restoreSyncInterval(metav1.Duration{Duration: time.Minute * 20}).
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(latestBackupStr).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).object,
				veleroRestoreList: veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						*createRestore("credentials-restore", "ns").
							scheduleName(veleroScheduleNames[Credentials]).
							object,
						*createRestore("generic-restore", "ns").
							scheduleName(veleroScheduleNames[ResourcesGeneric]).
							object,
					},
				},
			},
			want: true,
		},
		{
			name: "no sync restore with ManagedCluster, and credentials plus generic restored, should return true",
			args: args{
				acmRestore: createACMRestore("acm-restore", "ns").
					syncRestoreWithNewBackups(false).
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(latestBackupStr).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).object,
				veleroRestoreList: veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						*createRestore("credentials-restore", "ns").
							scheduleName(veleroScheduleNames[Credentials]).
							object,
						*createRestore("generic-restore", "ns").
							scheduleName(veleroScheduleNames[ResourcesGeneric]).
							object,
					},
				},
			},
			want: true,
		},
		{
			name: "no sync restore with ManagedCluster, and credentials plus generic and managedcls restored, " +
				"should return false",
			args: args{
				acmRestore: createACMRestore("acm-restore", "ns").
					syncRestoreWithNewBackups(false).
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(latestBackupStr).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).object,
				veleroRestoreList: veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						*createRestore("credentials-restore", "ns").
							scheduleName(veleroScheduleNames[Credentials]).
							object,
						*createRestore("generic-restore", "ns").
							scheduleName(veleroScheduleNames[ResourcesGeneric]).
							object,
						*createRestore("clusters-restore", "ns").
							scheduleName(veleroScheduleNames[ManagedClusters]).
							object,
					},
				},
			},
			want: false,
		},
		{
			name: "sync restore with ManagedCluster, and credentials plus generic and managedcls restored, should return false",
			args: args{
				acmRestore: createACMRestore("acm-restore", "ns").
					syncRestoreWithNewBackups(true).
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroManagedClustersBackupName(latestBackupStr).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).object,
				veleroRestoreList: veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						*createRestore("credentials-restore", "ns").
							scheduleName(veleroScheduleNames[Credentials]).
							object,
						*createRestore("generic-restore", "ns").
							scheduleName(veleroScheduleNames[ResourcesGeneric]).
							object,
						*createRestore("clusters-restore", "ns").
							scheduleName(veleroScheduleNames[ManagedClusters]).
							object,
					},
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isPVCInitializationStep(tt.args.acmRestore, tt.args.veleroRestoreList)
			if got != tt.want {
				t.Errorf("error with isPVCInitializationStep for: %s", tt.name)
			}
		})
	}
}

// Test_processRestoreWait tests the restore waiting and processing logic.
//
// This test validates the logic that handles waiting periods during restore
// operations and processes restore state changes and completions.
//
// Test Coverage:
// - Restore waiting period management
// - PV (Persistent Volume) and PVC processing
// - ConfigMap handling during restore wait
// - Restore state monitoring and transitions
// - Storage restoration and PVC availability checking
//
// Business Logic:
// This function manages the waiting aspects of restore operations,
// ensuring proper timing and state management while restore operations
// complete, particularly for storage-related components and PVC initialization.
func Test_processRestoreWait(t *testing.T) {
	type args struct {
		ctx              context.Context
		c                client.Client
		restoreName      string
		restoreNamespace string
		veleroRestore    veleroapi.Restore
		pvMap            corev1.ConfigMap
		pvc              corev1.PersistentVolumeClaim
		setupObjects     []client.Object
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			name: "no velero restore found for restoreName, wait",
			args: args{
				ctx:              context.Background(),
				restoreName:      "creds-restore-name",
				restoreNamespace: "default",
				veleroRestore:    *createRestore("creds-restore-name-1", "default").object,
				pvMap:            *createConfigMap("some-other-map-1", "default", nil),
				pvc:              *createPVC("mongo-storage-1", "default"),
			},
			want: true,
		},
		{
			name: "velero restore found but status is not completed, so wait",
			args: args{
				ctx:              context.Background(),
				restoreName:      "creds-restore-name-2",
				restoreNamespace: "default",
				veleroRestore:    *createRestore("creds-restore-name-2", "default").object,
				pvMap:            *createConfigMap("some-other-map-2", "default", nil),
				pvc:              *createPVC("mongo-storage-2", "default"),
			},
			want: true,
		},
		{
			name: "velero restore found and status is completed, no wait bc no config map",
			args: args{
				ctx:              context.Background(),
				restoreName:      "creds-restore-name-3",
				restoreNamespace: "default",
				veleroRestore:    *createRestore("creds-restore-name-3", "default").phase("Completed").object,
				pvMap:            *createConfigMap("some-other-map-3", "default", nil),
				pvc:              *createPVC("mongo-storage-3", "default"),
			},
			want: false,
		},
		{
			name: "velero restore found and status is completed, have config map so wait!",
			args: args{
				ctx:              context.Background(),
				restoreName:      "creds-restore-name-4",
				restoreNamespace: "default",
				veleroRestore:    *createRestore("creds-restore-name-4", "default").phase("Completed").object,
				pvMap: *createConfigMap("hub-pvc-backup-mongo-storage-4", "default", map[string]string{
					"cluster.open-cluster-management.io/backup-pvc": "mongo-storage",
				}),
				pvc: *createPVC("mongo-storage-4", "default"), // this is NOT the expected PVC, not matching the map label !
			},
			want: true,
		},
		{
			name: "velero restore found and status is completed, have config map but the PVC exists so NO wait!",
			args: args{
				ctx:              context.Background(),
				restoreName:      "creds-restore-name-5",
				restoreNamespace: "default",
				veleroRestore:    *createRestore("creds-restore-name-5", "default").phase("Completed").object,
				pvMap: *createConfigMap("hub-pvc-backup-mongo-storage-5", "default", map[string]string{
					"cluster.open-cluster-management.io/backup-pvc": "mongo-storage",
				}),
				pvc: *createPVC("mongo-storage", "default"), // this is the expected PVC, matching the map label !
			},
			want: false,
		},
	}

	for _, tt := range tests {
		// Setup objects for each test case
		tt.args.setupObjects = []client.Object{
			&tt.args.veleroRestore,
			&tt.args.pvMap,
			&tt.args.pvc,
		}

		t.Run(tt.name, func(t *testing.T) {
			// Setup scheme
			testScheme := runtime.NewScheme()
			if err := scheme.AddToScheme(testScheme); err != nil {
				t.Fatalf("Error adding scheme: %s", err.Error())
			}
			if err := veleroapi.AddToScheme(testScheme); err != nil {
				t.Fatalf("Error adding velero api to scheme: %s", err.Error())
			}

			// Setup fake client
			fakeClient := fake.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(tt.args.setupObjects...).
				Build()

			tt.args.c = fakeClient

			shouldWait, msg := processRestoreWait(tt.args.ctx, tt.args.c,
				tt.args.restoreName, tt.args.restoreNamespace)
			if shouldWait != tt.want {
				t.Errorf("processRestoreWait() returns = %v, want %v, msg=%v", shouldWait, tt.want, msg)
			}
		})
	}
}

func hasOrActivationLabel(
	restore veleroapi.Restore,
) bool {
	hasActivationOrSelector := false
	if len(restore.Spec.OrLabelSelectors) > 0 {
		for i := range restore.Spec.OrLabelSelectors {
			requirements := restore.Spec.OrLabelSelectors[i].MatchExpressions
			for idx := range requirements {
				if requirements[idx].Key == backupCredsClusterLabel {
					hasActivationOrSelector = true
					break
				}
			}
		}
	}
	return hasActivationOrSelector
}

func hasActivationLabel(
	restore veleroapi.Restore,
) bool {
	hasActivationSelector := false
	if restore.Spec.LabelSelector != nil {
		requirements := restore.Spec.LabelSelector.MatchExpressions
		for idx := range requirements {
			if requirements[idx].Key == backupCredsClusterLabel {
				hasActivationSelector = true
				break
			}
		}
	}
	return hasActivationSelector
}

// Test_actLabelNotOnManagedClsRestore tests activation label handling for managed cluster restores.
//
// This test validates the logic that ensures activation labels are not incorrectly
// applied to managed cluster restore operations when they should only be on credential restores.
//
// Test Coverage:
// - Activation label presence validation
// - Managed cluster restore label filtering
// - Credential restore vs cluster restore differentiation
// - OR label selector vs regular label selector handling
//
// Business Logic:
// This function ensures that activation labels are properly segregated between
// different restore types, preventing activation logic from being applied to
// managed cluster restores when it should only affect credential restores.
func Test_actLabelNotOnManagedClsRestore(t *testing.T) {
	orLabelSelector := []*metav1.LabelSelector{
		{
			MatchLabels: map[string]string{
				"restore-test-1": "restore-test-1-value",
			},
		},
	}

	activationLabel := &metav1.LabelSelectorRequirement{}
	activationLabel.Key = backupCredsClusterLabel
	activationLabel.Operator = "In"
	activationLabel.Values = []string{ClusterActivationLabel}

	type args struct {
		ctx               context.Context
		c                 client.Client
		acmRestore        *v1beta1.Restore
		credsRestore      *veleroapi.Restore
		managedClsRestore *veleroapi.Restore
		setupObjects      []client.Object
	}
	tests := []struct {
		name string
		args args
		// true if the label activation must be part of the orLabelSelector - for creds and generic restore only!
		wantActivationOrSelector bool
		// true if the label activation must be part of the LabelSelector - for creds and generic restore only!
		wantActivationSelector bool
	}{
		{
			name: "restore passive with OR label",
			args: args{
				ctx: context.Background(),
				acmRestore: createACMRestore("acm-restore-1", "default").
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).
					veleroManagedClustersBackupName(skipRestoreStr).
					restoreORLabelSelector(orLabelSelector).
					object,
				credsRestore:      createRestore(veleroScheduleNames[Credentials]+"-1", "default").object,
				managedClsRestore: createRestore(veleroScheduleNames[ManagedClusters]+"-1", "default").object,
			},
			wantActivationOrSelector: true,  // restore passive data, no managed clusters
			wantActivationSelector:   false, // activation label is on the OR path
		},
		{
			name: "restore passive with label",
			args: args{
				ctx: context.Background(),
				acmRestore: createACMRestore("acm-restore-2", "default").
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).
					veleroManagedClustersBackupName(skipRestoreStr).
					restoreLabelSelector(&metav1.LabelSelector{
						MatchLabels: map[string]string{
							"restorelabel": "value",
						},
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "foo",
								Operator: metav1.LabelSelectorOperator("In"),
								Values:   []string{"bar"},
							},
						},
					}).
					object,
				credsRestore:      createRestore(veleroScheduleNames[Credentials]+"-2", "default").object,
				managedClsRestore: createRestore(veleroScheduleNames[ManagedClusters]+"-2", "default").object,
			},
			wantActivationOrSelector: false, // restore passive data, no managed clusters
			wantActivationSelector:   true,  // activation label set here
		},
		{
			name: "restore passive with label",
			args: args{
				ctx: context.Background(),
				acmRestore: createACMRestore("acm-restore-3", "default").
					cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
					veleroCredentialsBackupName(latestBackupStr).
					veleroResourcesBackupName(latestBackupStr).
					veleroManagedClustersBackupName(skipRestoreStr).
					object,
				credsRestore:      createRestore(veleroScheduleNames[Credentials]+"-3", "default").object,
				managedClsRestore: createRestore(veleroScheduleNames[ManagedClusters]+"-3", "default").object,
			},
			wantActivationOrSelector: false, // restore passive data, no managed clusters
			wantActivationSelector:   true,  // activation label set here
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup objects for each test case
			tt.args.setupObjects = []client.Object{
				tt.args.acmRestore,
				tt.args.credsRestore,
				tt.args.managedClsRestore,
			}

			// Setup scheme
			testScheme := runtime.NewScheme()
			if err := veleroapi.AddToScheme(testScheme); err != nil {
				t.Fatalf("Error adding velero api to scheme: %s", err.Error())
			}
			if err := v1beta1.AddToScheme(testScheme); err != nil {
				t.Fatalf("Error adding v1beta1 api to scheme: %s", err.Error())
			}

			// Setup fake client
			fakeClient := fake.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(tt.args.setupObjects...).
				Build()

			tt.args.c = fakeClient

			// set user filters on both restores, using the acm restore
			setUserRestoreFilters(tt.args.acmRestore, tt.args.credsRestore)
			setUserRestoreFilters(tt.args.acmRestore, tt.args.managedClsRestore)

			// add activation label to creds restore
			addRestoreLabelSelector(tt.args.credsRestore, *activationLabel)

			if hasOrActivationLabel(*tt.args.managedClsRestore) {
				t.Errorf("managed cluster restore should not have the activation label on OR path ")
			}
			if hasActivationLabel(*tt.args.managedClsRestore) {
				t.Errorf("managed cluster restore should not have the activation label ")
			}
			credsOrActLabel := hasOrActivationLabel(*tt.args.credsRestore)
			if credsOrActLabel != tt.wantActivationOrSelector {
				t.Errorf("creds restore OR activation label should be %v, got %v", tt.wantActivationOrSelector, credsOrActLabel)
			}

			credsActLabel := hasActivationLabel(*tt.args.credsRestore)
			if credsActLabel != tt.wantActivationSelector {
				t.Errorf("creds restore activation label should be %v, got %v", tt.wantActivationSelector, credsActLabel)
			}
		})
	}
}

// TestRestoreReconciler_finalizeRestore tests the restore finalization process in the reconciler.
//
// This test validates the complete finalization logic for restore operations,
// including cleanup, finalizer management, and proper resource termination.
//
// Test Coverage:
// - Restore finalization process
// - Finalizer management and cleanup
// - Resource cleanup and termination
// - Velero restore finalizer handling
// - Error handling during finalization
//
// Business Logic:
// This function ensures proper cleanup and finalization of restore operations,
// managing finalizers, cleaning up resources, and ensuring graceful termination
// of restore processes without leaving orphaned resources.
//
//nolint:funlen
func TestRestoreReconciler_finalizeRestore(t *testing.T) {
	ns1 := *createNamespace("backup-ns")
	acmRestore1 := *createACMRestore("acm-restore", "backup-ns").
		cleanupBeforeRestore(v1beta1.CleanupTypeNone).syncRestoreWithNewBackups(true).
		veleroManagedClustersBackupName(latestBackupStr).
		veleroCredentialsBackupName(latestBackupStr).
		veleroResourcesBackupName(latestBackupStr).object

	veleroRestoreFinalizer := *createRestore("velero-res", ns1.Name).
		backupName("backup").
		object
	veleroRestoreFinalizerDel := *createRestore("velero-res-terminate", ns1.Name).
		backupName("backup").
		setDeleteTimestamp(metav1.NewTime(time.Now())).
		setFinalizer([]string{"test-finalizer"}).
		object

	type fields struct {
		Client     client.Client
		KubeClient kubernetes.Interface
		Scheme     *runtime.Scheme
		Recorder   events.EventRecorder
	}
	type args struct {
		ctx               context.Context
		c                 client.Client
		acmRestore        *v1beta1.Restore
		veleroRestoreList veleroapi.RestoreList
		setupObjects      []client.Object
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		wantErr bool
		errMsg  string
	}{
		{
			name: "no restores, return nil",
			args: args{
				ctx:               context.Background(),
				acmRestore:        &acmRestore1,
				veleroRestoreList: veleroapi.RestoreList{},
				setupObjects: []client.Object{
					&ns1,
					&acmRestore1,
				},
			},
			wantErr: false,
			errMsg:  "",
		},
		{
			name: "has velero restores, but not marked for deletion, finalizer should NOT be removed",
			args: args{
				ctx:        context.Background(),
				acmRestore: &acmRestore1,
				veleroRestoreList: veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						veleroRestoreFinalizer,
					},
				},
				setupObjects: []client.Object{
					&ns1,
					&acmRestore1,
					&veleroRestoreFinalizer,
				},
			},
			wantErr: true,
			errMsg:  "waiting for velero restores to be terminated",
		},
		{
			name: "has velero restores, marked for deletion, finalizer should be removed",
			args: args{
				ctx:        context.Background(),
				acmRestore: &acmRestore1,
				veleroRestoreList: veleroapi.RestoreList{
					Items: []veleroapi.Restore{
						veleroRestoreFinalizerDel,
					},
				},
				setupObjects: []client.Object{
					&ns1,
					&acmRestore1,
					&veleroRestoreFinalizerDel,
				},
			},
			wantErr: true,
			errMsg:  "waiting for velero restores to be terminated",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup scheme
			testScheme := runtime.NewScheme()
			e1 := corev1.AddToScheme(testScheme)
			e2 := veleroapi.AddToScheme(testScheme)
			e3 := v1beta1.AddToScheme(testScheme)
			if err := errors.Join(e1, e2, e3); err != nil {
				t.Fatalf("Error adding apis to scheme: %s", err.Error())
			}

			// Setup fake client
			fakeClient := fake.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(tt.args.setupObjects...).
				Build()

			tt.args.c = fakeClient

			err := finalizeRestore(tt.args.ctx, tt.args.c, tt.args.acmRestore, tt.args.veleroRestoreList)

			if err != nil && err.Error() != tt.errMsg {
				t.Errorf("got an error but not the one expected error = %v, wantErr %v", err.Error(), tt.errMsg)
			}

			if (err != nil) != tt.wantErr {
				t.Errorf("RestoreReconciler.finalizeRestore() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// Test_addOrRemoveResourcesFinalizer tests finalizer management for internal hub resources.
//
// This test validates the logic that adds or removes finalizers on internal hub
// resources during restore operations, ensuring proper resource lifecycle management.
//
// Test Coverage:
// - Finalizer addition for internal hub resources
// - Finalizer removal based on restore state
// - Unstructured resource finalizer management
// - Complex finalizer scenarios with multiple ACM restores
//
// Business Logic:
// This function manages finalizers on internal hub resources to ensure proper
// cleanup order and prevent resource deletion before restoration is complete,
// maintaining data integrity during restore operations.
func Test_addOrRemoveResourcesFinalizer(t *testing.T) {
	mchObjAdd := newUnstructured("operator.open-cluster-management.io/v1", "InternalHubComponent",
		"ns1", "cluster-backup")

	mchObjDel := newUnstructured("operator.open-cluster-management.io/v1", "InternalHubComponent",
		"default", "cluster-backup")

	mchObjDel2 := newUnstructured("operator.open-cluster-management.io/v1", "InternalHubComponent",
		"ns2", "cluster-backup")

	// Add finalizer to objects that need it
	controllerutil.AddFinalizer(mchObjDel, acmRestoreFinalizer)
	controllerutil.AddFinalizer(mchObjDel2, acmRestoreFinalizer)

	ns1 := *createNamespace("backup-ns")
	acmRestore1 := *createACMRestore("acm-restore", "backup-ns").
		cleanupBeforeRestore(v1beta1.CleanupTypeNone).syncRestoreWithNewBackups(true).
		veleroManagedClustersBackupName(latestBackupStr).
		veleroCredentialsBackupName(latestBackupStr).
		veleroResourcesBackupName(latestBackupStr).object

	acmRestoreWFin := *createACMRestore("acm-restore-w-fin", "backup-ns").
		cleanupBeforeRestore(v1beta1.CleanupTypeNone).syncRestoreWithNewBackups(true).
		veleroManagedClustersBackupName(latestBackupStr).
		veleroCredentialsBackupName(latestBackupStr).
		veleroResourcesBackupName(latestBackupStr).
		setFinalizer([]string{acmRestoreFinalizer}).object

	acmRestoreWFin1 := *createACMRestore("acm-restore-w-fin-1", "backup-ns").
		cleanupBeforeRestore(v1beta1.CleanupTypeNone).syncRestoreWithNewBackups(true).
		veleroManagedClustersBackupName(latestBackupStr).
		veleroCredentialsBackupName(latestBackupStr).
		veleroResourcesBackupName(latestBackupStr).
		setFinalizer([]string{acmRestoreFinalizer}).object

	type args struct {
		ctx                 context.Context
		c                   client.Client
		internalHubResource *unstructured.Unstructured
		acmRestore          *v1beta1.Restore
		setupObjects        []client.Object
	}

	remove_tests := []struct {
		name             string
		args             args
		wantErr          bool
		wantMCHFinalizer bool
		wantACMFinalizer bool
		acmRestoreList   []*v1beta1.Restore
	}{
		{
			name: "remove test - acm has finalizers, remove them",
			args: args{
				ctx:                 context.Background(),
				internalHubResource: mchObjDel,
				acmRestore:          &acmRestoreWFin,
				setupObjects: []client.Object{
					&ns1,
					&acmRestoreWFin,
					mchObjDel,
				},
			},
			wantErr:          false,
			wantMCHFinalizer: false,
			wantACMFinalizer: false,
			acmRestoreList: []*v1beta1.Restore{
				&acmRestoreWFin,
			},
		},
		{
			name: "remove test - mch finalizers not removed",
			args: args{
				ctx:                 context.Background(),
				internalHubResource: mchObjDel2,
				acmRestore:          &acmRestore1,
				setupObjects: []client.Object{
					&ns1,
					&acmRestore1,
					&acmRestoreWFin1,
					mchObjDel2,
				},
			},
			wantErr:          false,
			wantMCHFinalizer: true,
			wantACMFinalizer: false,
			acmRestoreList: []*v1beta1.Restore{
				&acmRestore1,
				&acmRestoreWFin1,
			},
		},
	}

	for _, tt := range remove_tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup scheme
			testScheme := runtime.NewScheme()
			e1 := corev1.AddToScheme(testScheme)
			e2 := veleroapi.AddToScheme(testScheme)
			e3 := v1beta1.AddToScheme(testScheme)
			if err := errors.Join(e1, e2, e3); err != nil {
				t.Fatalf("Error adding apis to scheme: %s", err.Error())
			}

			// Setup fake client
			fakeClient := fake.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(tt.args.setupObjects...).
				Build()

			tt.args.c = fakeClient

			if err := removeResourcesFinalizer(tt.args.ctx, tt.args.c,
				tt.args.internalHubResource, tt.args.acmRestore); (err != nil) != tt.wantErr {
				t.Errorf("removeResourcesFinalizer() error = %v, wantErr: %v", err, tt.wantErr)
			} else {
				// check finalizers were removed
				if controllerutil.ContainsFinalizer(tt.args.internalHubResource, acmRestoreFinalizer) != tt.wantMCHFinalizer {
					t.Errorf("internalHubResource wantMCHFinalizer: %v but got %v",
						tt.wantMCHFinalizer, controllerutil.ContainsFinalizer(tt.args.internalHubResource, acmRestoreFinalizer))
				}
				if controllerutil.ContainsFinalizer(tt.args.acmRestore, acmRestoreFinalizer) != tt.wantACMFinalizer {
					t.Errorf("acmRestore should have a finalizer , wantACMFinalizer: %v but got %v",
						tt.wantACMFinalizer,
						controllerutil.ContainsFinalizer(tt.args.acmRestore, acmRestoreFinalizer))
				}
			}
		})
	}

	add_tests := []struct {
		name             string
		args             args
		wantErr          bool
		wantMCHFinalizer bool
		wantACMFinalizer bool
	}{
		{
			name: "add test - finalizers must be not be added, acm restore already has them",
			args: args{
				ctx:                 context.Background(),
				internalHubResource: mchObjAdd,
				acmRestore:          &acmRestoreWFin1,
				setupObjects: []client.Object{
					&ns1,
					&acmRestoreWFin1,
					mchObjAdd,
				},
			},
			wantErr:          false,
			wantMCHFinalizer: true,
			wantACMFinalizer: true,
		},
		{
			name: "add test - finalizers must be added",
			args: args{
				ctx:                 context.Background(),
				internalHubResource: mchObjAdd,
				acmRestore:          &acmRestore1,
				setupObjects: []client.Object{
					&ns1,
					&acmRestore1,
					mchObjAdd,
				},
			},
			wantErr:          false,
			wantMCHFinalizer: true,
			wantACMFinalizer: true,
		},
	}

	for _, tt := range add_tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup scheme
			testScheme := runtime.NewScheme()
			e1 := corev1.AddToScheme(testScheme)
			e2 := veleroapi.AddToScheme(testScheme)
			e3 := v1beta1.AddToScheme(testScheme)
			if err := errors.Join(e1, e2, e3); err != nil {
				t.Fatalf("Error adding apis to scheme: %s", err.Error())
			}

			// Setup fake client
			fakeClient := fake.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(tt.args.setupObjects...).
				Build()

			tt.args.c = fakeClient

			if err := addResourcesFinalizer(tt.args.ctx, tt.args.c, tt.args.internalHubResource,
				tt.args.acmRestore); (err != nil) != tt.wantErr {
				t.Errorf("addResourcesFinalizer() error = %v, wantErr %v", err, tt.wantErr)
			} else {
				// check finalizers were added
				if (tt.args.internalHubResource.GetFinalizers() != nil) != tt.wantMCHFinalizer {
					t.Errorf("internalHubResource should have a finalizer wantMCHFinalizer %v", tt.wantMCHFinalizer)
				}
				if (tt.args.acmRestore.GetFinalizers() != nil) != tt.wantACMFinalizer {
					t.Errorf("acmRestore should have a finalizer , wantACMFinalizer %v", tt.wantACMFinalizer)
				}
			}
		})
	}
}

// Test_mapFuncTriggerFinalizers tests the mapFuncTriggerFinalizers function
// which is used in the controller's watch setup to handle InternalHubComponent deletions
func Test_mapFuncTriggerFinalizers(t *testing.T) {
	ctx := context.Background()

	// Test case 1: Non cluster-backup resource should return empty requests
	t.Run("non cluster-backup resource", func(t *testing.T) {
		mockObj := &unstructured.Unstructured{}
		mockObj.SetAPIVersion("operator.open-cluster-management.io/v1")
		mockObj.SetKind("InternalHubComponent")
		mockObj.SetName("other-component")
		mockObj.SetNamespace("test-namespace")

		// Use a nil client since we expect early return
		requests := mapFuncTriggerFinalizers(ctx, nil, mockObj)

		if len(requests) != 0 {
			t.Errorf("Expected empty requests for non cluster-backup resource, got %d", len(requests))
		}
	})

	// Test case 2: cluster-backup resource without deletion timestamp should return empty requests
	t.Run("cluster-backup without deletion timestamp", func(t *testing.T) {
		mockObj := &unstructured.Unstructured{}
		mockObj.SetAPIVersion("operator.open-cluster-management.io/v1")
		mockObj.SetKind("InternalHubComponent")
		mockObj.SetName("cluster-backup")
		mockObj.SetNamespace("test-namespace")
		// No deletion timestamp set

		// Use a nil client since we expect early return
		requests := mapFuncTriggerFinalizers(ctx, nil, mockObj)

		if len(requests) != 0 {
			t.Errorf("Expected empty requests for cluster-backup without deletion timestamp, got %d", len(requests))
		}
	})

	// Test case 3: cluster-backup with deletion timestamp but client error should return empty requests
	t.Run("cluster-backup with deletion timestamp and client error", func(t *testing.T) {
		// Create a fake client with no scheme to cause List() to fail
		fakeClient := fake.NewClientBuilder().Build()

		mockObj := &unstructured.Unstructured{}
		mockObj.SetAPIVersion("operator.open-cluster-management.io/v1")
		mockObj.SetKind("InternalHubComponent")
		mockObj.SetName("cluster-backup")
		mockObj.SetNamespace("test-namespace")
		// Set deletion timestamp to simulate deletion
		now := metav1.Now()
		mockObj.SetDeletionTimestamp(&now)

		// Use a client without the proper scheme to cause List() to fail
		requests := mapFuncTriggerFinalizers(ctx, fakeClient, mockObj)

		if len(requests) != 0 {
			t.Errorf("Expected empty requests on client error, got %d", len(requests))
		}
	})

	// Test case 4: cluster-backup with deletion timestamp and working client
	t.Run("cluster-backup with deletion timestamp and working client", func(t *testing.T) {
		// Create a fake client with some test restore resources
		scheme := runtime.NewScheme()
		_ = v1beta1.AddToScheme(scheme)

		restore1 := &v1beta1.Restore{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-restore-1",
				Namespace: "test-ns-1",
			},
		}
		restore2 := &v1beta1.Restore{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-restore-2",
				Namespace: "test-ns-2",
			},
		}

		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(restore1, restore2).
			Build()

		mockObj := &unstructured.Unstructured{}
		mockObj.SetAPIVersion("operator.open-cluster-management.io/v1")
		mockObj.SetKind("InternalHubComponent")
		mockObj.SetName("cluster-backup")
		mockObj.SetNamespace("test-namespace")
		// Set deletion timestamp to simulate deletion
		now := metav1.Now()
		mockObj.SetDeletionTimestamp(&now)

		requests := mapFuncTriggerFinalizers(ctx, fakeClient, mockObj)

		if len(requests) != 2 {
			t.Errorf("Expected 2 reconcile requests, got %d", len(requests))
		}

		// Check that we got requests for both restore resources
		requestNames := make([]string, len(requests))
		for i, req := range requests {
			requestNames[i] = req.Name
		}

		expectedNames := []string{"test-restore-1", "test-restore-2"}
		for _, expected := range expectedNames {
			found := false
			for _, actual := range requestNames {
				if actual == expected {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("Expected to find request for %s, but didn't", expected)
			}
		}
	})
}

// Test_processFinalizersPredicate tests the processFinalizersPredicate function
// which returns a predicate used to filter events in the controller's watch setup
func Test_processFinalizersPredicate(t *testing.T) {
	predicate := processFinalizersPredicate()

	// Test case 1: Create events should return false
	t.Run("create event should return false", func(t *testing.T) {
		createEvent := event.CreateEvent{
			Object: &unstructured.Unstructured{},
		}

		result := predicate.Create(createEvent)

		if result != false {
			t.Errorf("Expected false for Create event, got %v", result)
		}
	})

	// Test case 2: Delete events should return true
	t.Run("delete event should return true", func(t *testing.T) {
		deleteEvent := event.DeleteEvent{
			Object: &unstructured.Unstructured{},
		}

		result := predicate.Delete(deleteEvent)

		if result != true {
			t.Errorf("Expected true for Delete event, got %v", result)
		}
	})

	// Test case 3: Update events should return true
	t.Run("update event should return true", func(t *testing.T) {
		updateEvent := event.UpdateEvent{
			ObjectOld: &unstructured.Unstructured{},
			ObjectNew: &unstructured.Unstructured{},
		}

		result := predicate.Update(updateEvent)

		if result != true {
			t.Errorf("Expected true for Update event, got %v", result)
		}
	})

	// Test case 4: Generic events should return false
	t.Run("generic event should return false", func(t *testing.T) {
		genericEvent := event.GenericEvent{
			Object: &unstructured.Unstructured{},
		}

		result := predicate.Generic(genericEvent)

		if result != false {
			t.Errorf("Expected false for Generic event, got %v", result)
		}
	})
}

// =============================================================================
// RESTORE SCENARIOS FROM restore_scenarios.txt
// =============================================================================
//
// These tests cover the scenarios documented in hack/restore_scenarios.txt
// to ensure comprehensive test coverage of all restore use cases.

// Test_RestoreScenario_SyncIgnoredMessage tests sync validation scenarios from restore_scenarios.txt:
//
// NOTE: There are TWO levels of sync validation:
//
// 1. WEBHOOK VALIDATION (api/v1beta1/restore_webhook.go - validateSyncMode):
//   - On INITIAL CREATE: ManagedClusters must be "skip" (not "latest")
//   - On UPDATE (when Phase=Enabled): ManagedClusters can be changed to "latest" (activation)
//   - This enforces the proper workflow: passive sync first, then activate
//
// 2. CONTROLLER VALIDATION (controllers/restore.go - isValidSyncOptions):
//   - ManagedClusters can be "skip" OR "latest" (both valid)
//   - Credentials must be "latest"
//   - Resources must be "latest"
//   - This is more lenient because webhook already validated the initial creation
//
// This test validates the CONTROLLER behavior (isValidSyncOptions).
// Webhook tests are in api/v1beta1/restore_webhook_test.go.
//
// Case 1 from restore_scenarios.txt: sync=true with ManagedClusters=latest
// - Controller: VALID (allows latest)
// - Webhook on create: INVALID (must be skip initially)
// - Webhook on update (Phase=Enabled): VALID (activation allowed)
//
// Case 2 from restore_scenarios.txt: sync=true with specific backup names
// - Both controller and webhook: INVALID
//
// Case 3: Valid sync scenario with ManagedClusters=skip, Credentials=latest, Resources=latest
// - Both controller and webhook: VALID
func Test_RestoreScenario_SyncIgnoredMessage(t *testing.T) {
	latestBackupStr := "latest"
	specificBackupName := "acm-managed-clusters-schedule-20251103183521"

	tests := []struct {
		name                   string
		managedClustersBackup  string
		credentialsBackup      string
		resourcesBackup        string
		syncEnabled            bool
		wantValidSync          bool
		wantIgnoredMsgContains string
	}{
		{
			// Case 1 from restore_scenarios.txt - ManagedClusters=latest is VALID for sync
			// The sync will proceed normally but restore will finish (not stay in Enabled state)
			// because managed clusters are being restored
			name:                  "Case1: sync=true with ManagedClusters=latest is valid sync config",
			managedClustersBackup: latestBackupStr,
			credentialsBackup:     latestBackupStr,
			resourcesBackup:       latestBackupStr,
			syncEnabled:           true,
			wantValidSync:         true, // latest is valid for ManagedClusters in sync
		},
		{
			// Case 2 from restore_scenarios.txt - specific backup name is INVALID for sync
			name:                   "Case2: sync=true with ManagedClusters=specific backup name is invalid sync",
			managedClustersBackup:  specificBackupName,
			credentialsBackup:      "acm-credentials-schedule-20251103183520",
			resourcesBackup:        "acm-resources-schedule-20251103183521",
			syncEnabled:            true,
			wantValidSync:          false,
			wantIgnoredMsgContains: "VeleroManagedClustersBackupName should be set to skip or latest",
		},
		{
			// Case 2 variant - specific backup name for credentials is also invalid
			name:                   "Case2-variant: sync=true with specific Credentials backup name is invalid sync",
			managedClustersBackup:  skipRestoreStr,
			credentialsBackup:      "acm-credentials-schedule-20251103183520",
			resourcesBackup:        latestBackupStr,
			syncEnabled:            true,
			wantValidSync:          false,
			wantIgnoredMsgContains: "VeleroCredentialsBackupName should be set to latest",
		},
		{
			// Case 2 variant - specific backup name for resources is also invalid
			name:                   "Case2-variant: sync=true with specific Resources backup name is invalid sync",
			managedClustersBackup:  skipRestoreStr,
			credentialsBackup:      latestBackupStr,
			resourcesBackup:        "acm-resources-schedule-20251103183521",
			syncEnabled:            true,
			wantValidSync:          false,
			wantIgnoredMsgContains: "VeleroResourcesBackupName should be set to latest",
		},
		{
			// Case 3 from restore_scenarios.txt - valid sync scenario
			name:                  "Case3: sync=true with ManagedClusters=skip should be valid sync",
			managedClustersBackup: skipRestoreStr,
			credentialsBackup:     latestBackupStr,
			resourcesBackup:       latestBackupStr,
			syncEnabled:           true,
			wantValidSync:         true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			restore := createACMRestore("restore-acm-all-sync", "open-cluster-management-backup").
				cleanupBeforeRestore(v1beta1.CleanupTypeNone).
				syncRestoreWithNewBackups(tt.syncEnabled).
				restoreSyncInterval(metav1.Duration{Duration: time.Minute * 10}).
				veleroManagedClustersBackupName(tt.managedClustersBackup).
				veleroCredentialsBackupName(tt.credentialsBackup).
				veleroResourcesBackupName(tt.resourcesBackup).object

			isValid, msg := isValidSyncOptions(restore)

			if isValid != tt.wantValidSync {
				t.Errorf("isValidSyncOptions() = %v, want %v", isValid, tt.wantValidSync)
			}

			if !tt.wantValidSync && tt.wantIgnoredMsgContains != "" {
				if !strings.Contains(msg, tt.wantIgnoredMsgContains) {
					t.Errorf("Expected message to contain %q, got %q", tt.wantIgnoredMsgContains, msg)
				}
			}
		})
	}
}

// Test_RestoreScenario_PassiveSyncToActivation tests activation with the new resource type architecture.
//
// With the new architecture:
// - Regular Credentials/ResourcesGeneric ALWAYS restore passive resources (NotIn cluster-activation)
// - CredentialsActive/ResourcesGenericActive ALWAYS restore active resources (In cluster-activation)
//
// This tests that when activating (restoring managed clusters):
// - CredentialsActive and ResourcesGenericActive are used for active resources
// - They get the "In cluster-activation" label and -active suffix
func Test_RestoreScenario_PassiveSyncToActivation(t *testing.T) {
	latestBackupStr := "latest"

	tests := []struct {
		name                  string
		resourceType          ResourceType
		wantActivationLabel   bool
		wantIsCredsActiveStep bool
		wantActiveSuffix      bool
		description           string
	}{
		{
			name:                  "CredentialsActive for activation - should have activation label",
			resourceType:          CredentialsActive,
			wantActivationLabel:   true, // CredentialsActive always gets activation label
			wantIsCredsActiveStep: true,
			wantActiveSuffix:      true, // -active suffix added
			description:           "When activating (restoring managed clusters), CredentialsActive gets activation label",
		},
		{
			name:                  "ResourcesGenericActive for activation - should have activation label",
			resourceType:          ResourcesGenericActive,
			wantActivationLabel:   true, // ResourcesGenericActive always gets activation label
			wantIsCredsActiveStep: false,
			wantActiveSuffix:      true, // -active suffix added
			description:           "ResourcesGenericActive during activation gets activation label",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create ACM restore that was in sync mode and now activating
			// (ManagedClusters changed from skip to latest)
			// Key: phase is RestorePhaseEnabled which triggers "real sync mode"
			acmRestore := createACMRestore("restore-acm-passive-sync", "open-cluster-management-backup").
				cleanupBeforeRestore(v1beta1.CleanupTypeNone).
				syncRestoreWithNewBackups(true).
				restoreSyncInterval(metav1.Duration{Duration: time.Minute * 10}).
				phase(v1beta1.RestorePhaseEnabled).               // Was in Enabled state (passive sync) - triggers real sync mode
				veleroManagedClustersBackupName(latestBackupStr). // Now activating
				veleroCredentialsBackupName(latestBackupStr).
				veleroResourcesBackupName(latestBackupStr).object

			// Create velero restores map
			veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
				ManagedClusters: createRestore("clusters-restore", "open-cluster-management-backup").object,
			}

			switch tt.resourceType {
			case Credentials:
				veleroRestoresToCreate[Credentials] = createRestore("credentials-restore", "open-cluster-management-backup").object
			case CredentialsActive:
				veleroRestoresToCreate[CredentialsActive] = createRestore(
					"credentials-active-restore", "open-cluster-management-backup").object
			case ResourcesGeneric:
				veleroRestoresToCreate[ResourcesGeneric] = createRestore("generic-restore", "open-cluster-management-backup").object
				veleroRestoresToCreate[Resources] = createRestore("resources-restore", "open-cluster-management-backup").object
			case ResourcesGenericActive:
				veleroRestoresToCreate[ResourcesGenericActive] = createRestore(
					"generic-active-restore", "open-cluster-management-backup").object
				veleroRestoresToCreate[Resources] = createRestore("resources-restore", "open-cluster-management-backup").object
			}

			isCredsClsOnActiveStep := updateLabelsForActiveResources(
				acmRestore, tt.resourceType, veleroRestoresToCreate,
			)

			// Verify isCredsClsOnActiveStep
			if isCredsClsOnActiveStep != tt.wantIsCredsActiveStep {
				t.Errorf("%s: Expected isCredsClsOnActiveStep=%v, got %v",
					tt.description, tt.wantIsCredsActiveStep, isCredsClsOnActiveStep)
			}

			// Verify label selector
			restoreObj := veleroRestoresToCreate[tt.resourceType]
			hasLabel := hasActivationLabel(*restoreObj)

			if hasLabel != tt.wantActivationLabel {
				t.Errorf("%s: Expected activation label=%v, got %v",
					tt.description, tt.wantActivationLabel, hasLabel)
			}

			// Verify -active suffix
			hasActiveSuffix := strings.HasSuffix(restoreObj.Name, "-active")
			if hasActiveSuffix != tt.wantActiveSuffix {
				t.Errorf("%s: Expected -active suffix=%v, got %v (name: %s)",
					tt.description, tt.wantActiveSuffix, hasActiveSuffix, restoreObj.Name)
			}
		})
	}
}

// Test_RestoreScenario_PVCWaitingWithSync tests Cases 1.1, 2.2, 3.1.2 from restore_scenarios.txt:
// When a PVC is required (tracked via ConfigMap with backup-pvc label) and doesn't exist,
// the restore should wait for the PVC to be created before proceeding.
//
// This test validates the isPVCInitializationStep function behavior for different
// sync and activation scenarios.
func Test_RestoreScenario_PVCWaitingWithSync(t *testing.T) {
	latestBackupStr := "latest"
	specificBackupName := "acm-credentials-schedule-20251103183520"

	tests := []struct {
		name                  string
		managedClustersBackup string
		credentialsBackup     string
		resourcesBackup       string
		syncEnabled           bool
		veleroRestores        []veleroapi.Restore
		wantIsPVCStep         bool
		description           string
	}{
		{
			// Case 1.1: sync=true, ManagedClusters=latest, no velero restores yet
			// Per isPVCInitializationStep(): when isActiveDataBeingRestored=true and no restores exist,
			// it still checks for PVC step because we're about to restore active data
			name:                  "Case1.1: sync=true, ManagedClusters=latest, no restores - at PVC step",
			managedClustersBackup: latestBackupStr,
			credentialsBackup:     latestBackupStr,
			resourcesBackup:       latestBackupStr,
			syncEnabled:           true,
			veleroRestores:        []veleroapi.Restore{},
			wantIsPVCStep:         true, // Active data being restored, so at PVC step
			description:           "With ManagedClusters=latest and no restores, we're at PVC initialization step",
		},
		{
			// Case 1.1 continued: sync=true, ManagedClusters=latest, credentials restore exists
			name:                  "Case1.1: sync=true, ManagedClusters=latest, creds restored - should be at PVC step",
			managedClustersBackup: latestBackupStr,
			credentialsBackup:     latestBackupStr,
			resourcesBackup:       latestBackupStr,
			syncEnabled:           true,
			veleroRestores: []veleroapi.Restore{
				*createRestore("creds-restore", "ns").
					scheduleName(veleroScheduleNames[Credentials]).object,
			},
			wantIsPVCStep: true,
			description:   "With credentials restored and ManagedClusters=latest, should be at PVC step",
		},
		{
			// Case 2.2: sync=true, ManagedClusters=specific backup, credentials restore exists
			name:                  "Case2.2: sync=true, ManagedClusters=specific, creds restored - should be at PVC step",
			managedClustersBackup: specificBackupName,
			credentialsBackup:     specificBackupName,
			resourcesBackup:       specificBackupName,
			syncEnabled:           true,
			veleroRestores: []veleroapi.Restore{
				*createRestore("creds-restore", "ns").
					scheduleName(veleroScheduleNames[Credentials]).object,
			},
			wantIsPVCStep: true,
			description:   "With credentials restored and specific backup name, should be at PVC step",
		},
		{
			// Case 3: Valid sync with ManagedClusters=skip - should NOT wait for PVC
			name:                  "Case3: sync=true, ManagedClusters=skip - should NOT be at PVC step",
			managedClustersBackup: skipRestoreStr,
			credentialsBackup:     latestBackupStr,
			resourcesBackup:       latestBackupStr,
			syncEnabled:           true,
			veleroRestores: []veleroapi.Restore{
				*createRestore("creds-restore", "ns").
					scheduleName(veleroScheduleNames[Credentials]).object,
			},
			wantIsPVCStep: false,
			description:   "With ManagedClusters=skip (passive sync), no PVC waiting needed",
		},
		{
			// Case 3.1.2: Activation from sync with credentials restored
			name:                  "Case3.1.2: activation from sync, creds+generic restored - should be at PVC step",
			managedClustersBackup: latestBackupStr, // Changed from skip to latest
			credentialsBackup:     latestBackupStr,
			resourcesBackup:       latestBackupStr,
			syncEnabled:           true,
			veleroRestores: []veleroapi.Restore{
				*createRestore("creds-restore", "ns").
					scheduleName(veleroScheduleNames[Credentials]).object,
				*createRestore("generic-restore", "ns").
					scheduleName(veleroScheduleNames[ResourcesGeneric]).object,
			},
			wantIsPVCStep: true,
			description:   "Activating from sync with creds+generic, should be at PVC step",
		},
		{
			// Case 4/5: No sync, ManagedClusters=specific, all restores done - NOT at PVC step
			name:                  "Case4/5: no sync, all restores complete - should NOT be at PVC step",
			managedClustersBackup: specificBackupName,
			credentialsBackup:     specificBackupName,
			resourcesBackup:       specificBackupName,
			syncEnabled:           false,
			veleroRestores: []veleroapi.Restore{
				*createRestore("creds-restore", "ns").
					scheduleName(veleroScheduleNames[Credentials]).object,
				*createRestore("generic-restore", "ns").
					scheduleName(veleroScheduleNames[ResourcesGeneric]).object,
				*createRestore("clusters-restore", "ns").
					scheduleName(veleroScheduleNames[ManagedClusters]).object,
			},
			wantIsPVCStep: false,
			description:   "With all restores done, not at PVC step anymore",
		},
		{
			// Case 6: Skip ManagedClusters, no sync - should NOT wait for PVC
			name:                  "Case6: no sync, ManagedClusters=skip - should NOT be at PVC step",
			managedClustersBackup: skipRestoreStr,
			credentialsBackup:     latestBackupStr,
			resourcesBackup:       latestBackupStr,
			syncEnabled:           false,
			veleroRestores: []veleroapi.Restore{
				*createRestore("creds-restore", "ns").
					scheduleName(veleroScheduleNames[Credentials]).object,
			},
			wantIsPVCStep: false,
			description:   "With ManagedClusters=skip and no sync, no PVC waiting needed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			restoreBuilder := createACMRestore("restore-acm-all-sync", "open-cluster-management-backup").
				cleanupBeforeRestore(v1beta1.CleanupTypeNone).
				veleroManagedClustersBackupName(tt.managedClustersBackup).
				veleroCredentialsBackupName(tt.credentialsBackup).
				veleroResourcesBackupName(tt.resourcesBackup)

			if tt.syncEnabled {
				restoreBuilder = restoreBuilder.syncRestoreWithNewBackups(true).
					restoreSyncInterval(metav1.Duration{Duration: time.Minute * 10})
			}

			acmRestore := restoreBuilder.object

			veleroRestoreList := veleroapi.RestoreList{
				Items: tt.veleroRestores,
			}

			isPVCStep := isPVCInitializationStep(acmRestore, veleroRestoreList)

			if isPVCStep != tt.wantIsPVCStep {
				t.Errorf("%s: isPVCInitializationStep() = %v, want %v",
					tt.description, isPVCStep, tt.wantIsPVCStep)
			}
		})
	}
}

// Test_RestoreScenario_LabelSelectorForSkipClusters tests Case 6 from restore_scenarios.txt:
// When veleroManagedClustersBackupName=skip, activation resources should NOT be restored.
// The credentials and generic restores should have "NotIn cluster-activation" label selector
// when using the passive data restoration path.
//
// This validates that skipping managed clusters properly excludes activation resources.
func Test_RestoreScenario_LabelSelectorForSkipClusters(t *testing.T) {
	latestBackupStr := "latest"
	specificBackupName := "acm-credentials-schedule-20251103183520"

	tests := []struct {
		name                  string
		managedClustersBackup string
		credentialsBackup     string
		resourcesBackup       string
		syncEnabled           bool
		resourceType          ResourceType
		wantNoLabelSelector   bool // True means NO label selector should be added
		description           string
	}{
		{
			// Case 6 first variant: skip + latest
			name:                  "Case6: skip clusters + latest creds - Credentials should have NO label selector",
			managedClustersBackup: skipRestoreStr,
			credentialsBackup:     latestBackupStr,
			resourcesBackup:       latestBackupStr,
			syncEnabled:           false,
			resourceType:          Credentials,
			wantNoLabelSelector:   true,
			description:           "Skip clusters with latest creds - no label selector for credentials",
		},
		{
			// Case 6 first variant: skip + latest
			name:                  "Case6: skip clusters + latest resources - ResourcesGeneric should have NO label selector",
			managedClustersBackup: skipRestoreStr,
			credentialsBackup:     latestBackupStr,
			resourcesBackup:       latestBackupStr,
			syncEnabled:           false,
			resourceType:          ResourcesGeneric,
			wantNoLabelSelector:   true,
			description:           "Skip clusters with latest resources - no label selector for generic",
		},
		{
			// Case 6 second variant: skip + specific backup name
			name:                  "Case6: skip clusters + specific creds - Credentials should have NO label selector",
			managedClustersBackup: skipRestoreStr,
			credentialsBackup:     specificBackupName,
			resourcesBackup:       "acm-resources-schedule-20251103183521",
			syncEnabled:           false,
			resourceType:          Credentials,
			wantNoLabelSelector:   true,
			description:           "Skip clusters with specific backup - no label selector for credentials",
		},
		{
			// Case 6 second variant: skip + specific backup name
			name:                  "Case6: skip clusters + specific resources - ResourcesGeneric should have NO label selector",
			managedClustersBackup: skipRestoreStr,
			credentialsBackup:     specificBackupName,
			resourcesBackup:       "acm-resources-schedule-20251103183521",
			syncEnabled:           false,
			resourceType:          ResourcesGeneric,
			wantNoLabelSelector:   true,
			description:           "Skip clusters with specific backup - no label selector for generic",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			restoreBuilder := createACMRestore("restore-acm-all-sync", "open-cluster-management-backup").
				cleanupBeforeRestore(v1beta1.CleanupTypeNone).
				veleroManagedClustersBackupName(tt.managedClustersBackup).
				veleroCredentialsBackupName(tt.credentialsBackup).
				veleroResourcesBackupName(tt.resourcesBackup)

			if tt.syncEnabled {
				restoreBuilder = restoreBuilder.syncRestoreWithNewBackups(true).
					restoreSyncInterval(metav1.Duration{Duration: time.Minute * 10})
			}

			acmRestore := restoreBuilder.object

			// Create velero restores map - no ManagedClusters since it's skipped
			veleroRestoresToCreate := make(map[ResourceType]*veleroapi.Restore)

			if tt.resourceType == Credentials {
				veleroRestoresToCreate[Credentials] = createRestore("credentials-restore", "ns").object
			} else {
				veleroRestoresToCreate[ResourcesGeneric] = createRestore("generic-restore", "ns").object
				veleroRestoresToCreate[Resources] = createRestore("resources-restore", "ns").object
			}

			updateLabelsForActiveResources(
				acmRestore, tt.resourceType, veleroRestoresToCreate,
			)

			// Verify label selector
			restoreObj := veleroRestoresToCreate[tt.resourceType]
			hasLabel := hasActivationLabel(*restoreObj)

			if tt.wantNoLabelSelector && hasLabel {
				t.Errorf("%s: Expected NO label selector, but found one", tt.description)
			}
			if !tt.wantNoLabelSelector && !hasLabel {
				t.Errorf("%s: Expected label selector, but none found", tt.description)
			}
		})
	}
}

// Test_RestoreScenario_FullRestoreWithBackupNames tests Case 4 from restore_scenarios.txt:
// Valid restore all with specific backup names (no sync).
// All resources should be restored without label selectors (no -active suffix).
func Test_RestoreScenario_FullRestoreWithBackupNames(t *testing.T) {
	specificManagedClustersBackup := "acm-managed-clusters-schedule-20251103183521"
	specificCredentialsBackup := "acm-credentials-schedule-20251103183520"
	specificResourcesBackup := "acm-resources-schedule-20251103183521"

	tests := []struct {
		name                string
		resourceType        ResourceType
		wantNoLabelSelector bool
		wantNoActiveSuffix  bool
		description         string
	}{
		{
			name:                "Case4: Credentials with specific backup names - no label selector",
			resourceType:        Credentials,
			wantNoLabelSelector: true,
			wantNoActiveSuffix:  true,
			description:         "Full restore with specific backup names - credentials should have no label selector",
		},
		{
			name:                "Case4: ResourcesGeneric with specific backup names - no label selector",
			resourceType:        ResourcesGeneric,
			wantNoLabelSelector: true,
			wantNoActiveSuffix:  true,
			description:         "Full restore with specific backup names - generic should have no label selector",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			acmRestore := createACMRestore("restore-acm-all-sync", "open-cluster-management-backup").
				cleanupBeforeRestore(v1beta1.CleanupTypeNone).
				veleroManagedClustersBackupName(specificManagedClustersBackup).
				veleroCredentialsBackupName(specificCredentialsBackup).
				veleroResourcesBackupName(specificResourcesBackup).object

			// Create velero restores map with ManagedClusters
			veleroRestoresToCreate := map[ResourceType]*veleroapi.Restore{
				ManagedClusters: createRestore("clusters-restore", "ns").object,
			}

			if tt.resourceType == Credentials {
				veleroRestoresToCreate[Credentials] = createRestore("credentials-restore", "ns").object
			} else {
				veleroRestoresToCreate[ResourcesGeneric] = createRestore("generic-restore", "ns").object
				veleroRestoresToCreate[Resources] = createRestore("resources-restore", "ns").object
			}

			updateLabelsForActiveResources(
				acmRestore, tt.resourceType, veleroRestoresToCreate,
			)

			// Verify label selector
			restoreObj := veleroRestoresToCreate[tt.resourceType]
			hasLabel := hasActivationLabel(*restoreObj)

			if tt.wantNoLabelSelector && hasLabel {
				t.Errorf("%s: Expected NO label selector, but found one", tt.description)
			}

			// Verify no -active suffix
			if tt.wantNoActiveSuffix && strings.HasSuffix(restoreObj.Name, "-active") {
				t.Errorf("%s: Expected no -active suffix, but found one", tt.description)
			}
		})
	}
}

// failVeleroRestoreCreateClient fails Create for velero.io.Restore objects and counts attempts.
// Used to exercise initVeleroRestores when r.Create returns a non-AlreadyExists error (restore_controller.go).
type failVeleroRestoreCreateClient struct {
	client.Client
	veleroRestoreCreateCalls int
}

func (f *failVeleroRestoreCreateClient) Create(
	ctx context.Context,
	obj client.Object,
	opts ...client.CreateOption,
) error {
	if _, ok := obj.(*veleroapi.Restore); ok {
		f.veleroRestoreCreateCalls++
		return errors.New("simulated Velero Restore Create failure")
	}
	return f.Client.Create(ctx, obj, opts...)
}

var veleroRestoresGroupResource = schema.GroupResource{Group: "velero.io", Resource: "restores"}

// alreadyExistsVeleroRestoreCreateClient returns AlreadyExists for velero.io.Restore Create calls.
type alreadyExistsVeleroRestoreCreateClient struct {
	client.Client
	veleroRestoreCreateCalls int
}

func (a *alreadyExistsVeleroRestoreCreateClient) Create(
	ctx context.Context,
	obj client.Object,
	opts ...client.CreateOption,
) error {
	if _, ok := obj.(*veleroapi.Restore); ok {
		a.veleroRestoreCreateCalls++
		return apierrors.NewAlreadyExists(veleroRestoresGroupResource, obj.GetName())
	}
	return a.Client.Create(ctx, obj, opts...)
}

// Test_initVeleroRestores_nonAlreadyExistsCreateFailure_returnsNil verifies that when every
// Velero Restore Create fails with a non-AlreadyExists error, initVeleroRestores still returns
// (nil, nil, nil) and attempts Create once per restore to create (here: credentials, resources,
// resources-generic — managed clusters and active restores skipped for this spec).
func Test_initVeleroRestores_nonAlreadyExistsCreateFailure_returnsNil(t *testing.T) {
	ctx := context.Background()
	ns := "default"
	ts := "20240101120000"
	clusterLbl := map[string]string{
		BackupVeleroLabel:          "aa",
		BackupScheduleClusterLabel: "cls",
	}
	cred := *createBackup("acm-credentials-schedule-"+ts, ns).labels(clusterLbl).object
	res := *createBackup("acm-resources-schedule-"+ts, ns).labels(clusterLbl).object
	gen := *createBackup("acm-resources-generic-schedule-"+ts, ns).labels(clusterLbl).object

	acm := createACMRestore("restore-init-create-err", ns).
		syncRestoreWithNewBackups(false).
		cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
		veleroManagedClustersBackupName(skipRestoreStr).
		veleroCredentialsBackupName(latestBackupStr).
		veleroResourcesBackupName(latestBackupStr).
		phase(v1beta1.RestorePhaseStarted).
		object

	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := veleroapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	base := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(acm, &cred, &res, &gen).
		Build()

	c := &failVeleroRestoreCreateClient{Client: base}

	r := &RestoreReconciler{
		Client:   c,
		Scheme:   scheme,
		Recorder: events.NewFakeRecorder(100),
	}

	emptyVelero := veleroapi.RestoreList{}
	_, _, err, noNewVeleroRestore := r.initVeleroRestores(ctx, acm, false, &emptyVelero)
	if err != nil {
		t.Fatalf("initVeleroRestores: %v", err)
	}
	if noNewVeleroRestore {
		t.Fatalf("want noNewVeleroRestore false when any Create fails with non-AlreadyExists, got true")
	}
	// Init must not mark ACM Restore Finished when no Velero Restore was created (Create failed);
	// terminal phase and message are set after cleanup / post-restore / setRestorePhase.
	if acm.Status.Phase == v1beta1.RestorePhaseFinished {
		t.Fatalf("initVeleroRestores set Finished with no successful Create; got LastMessage=%q",
			acm.Status.LastMessage)
	}
	const wantVeleroRestoreCreates = 3
	if c.veleroRestoreCreateCalls != wantVeleroRestoreCreates {
		t.Fatalf("Velero Restore Create calls = %d, want %d (each planned restore should attempt Create)",
			c.veleroRestoreCreateCalls, wantVeleroRestoreCreates)
	}
}

// Test_initVeleroRestores_allVeleroCreateAlreadyExists_returnsFourthTrue verifies the fourth return
// (noNewVeleroRestore) is true when every Velero Restore Create returns AlreadyExists and no
// non-AlreadyExists failure occurred — Reconcile uses this to run cleanup/setRestorePhase.
func Test_initVeleroRestores_allVeleroCreateAlreadyExists_returnsFourthTrue(t *testing.T) {
	ctx := context.Background()
	ns := "default"
	ts := "20240101120000"
	clusterLbl := map[string]string{
		BackupVeleroLabel:          "aa",
		BackupScheduleClusterLabel: "cls",
	}
	cred := *createBackup("acm-credentials-schedule-"+ts, ns).labels(clusterLbl).object
	res := *createBackup("acm-resources-schedule-"+ts, ns).labels(clusterLbl).object
	gen := *createBackup("acm-resources-generic-schedule-"+ts, ns).labels(clusterLbl).object

	acm := createACMRestore("restore-init-already-exists", ns).
		syncRestoreWithNewBackups(false).
		cleanupBeforeRestore(v1beta1.CleanupTypeRestored).
		veleroManagedClustersBackupName(skipRestoreStr).
		veleroCredentialsBackupName(latestBackupStr).
		veleroResourcesBackupName(latestBackupStr).
		phase(v1beta1.RestorePhaseStarted).
		object

	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := veleroapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	base := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(acm, &cred, &res, &gen).
		Build()

	c := &alreadyExistsVeleroRestoreCreateClient{Client: base}

	r := &RestoreReconciler{
		Client:   c,
		Scheme:   scheme,
		Recorder: events.NewFakeRecorder(100),
	}

	emptyVelero := veleroapi.RestoreList{}
	mustWait, waitMsg, err, noNewVeleroRestore := r.initVeleroRestores(ctx, acm, false, &emptyVelero)
	if err != nil {
		t.Fatalf("initVeleroRestores: %v", err)
	}
	if mustWait {
		t.Fatalf("unexpected mustWait: %s", waitMsg)
	}
	if !noNewVeleroRestore {
		t.Fatalf("want noNewVeleroRestore true when all Creates are AlreadyExists, got false")
	}
	const wantCreates = 3
	if c.veleroRestoreCreateCalls != wantCreates {
		t.Fatalf("Velero Restore Create calls = %d, want %d", c.veleroRestoreCreateCalls, wantCreates)
	}
}

// Test_initVeleroRestores_sync_trackedRestoresNotMissing_returnsFourthTrue covers the sync path that
// returns early when no new backups are available, managed clusters are not in the "latest-only"
// activation sub-path, and no tracked Velero restore name is missing from the cluster. A prior restore
// cycle must actually have happened (tracked restore names set) for this early exit to apply: see
// Test_initVeleroRestores_sync_noPriorRestoreCycle_fallsThroughToFullRestore for the fresh-restore case.
func Test_initVeleroRestores_sync_trackedRestoresNotMissing_returnsFourthTrue(t *testing.T) {
	ctx := context.Background()
	ns := "default"
	acm := createACMRestore("restore-sync-early-exit", ns).
		syncRestoreWithNewBackups(true).
		veleroManagedClustersBackupName(skipRestoreStr).
		veleroCredentialsBackupName(latestBackupStr).
		veleroResourcesBackupName(latestBackupStr).
		veleroCredentialsRestoreName("creds-restore").
		veleroResourcesRestoreName("resources-restore").
		phase(v1beta1.RestorePhaseStarted).
		object

	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := veleroapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	base := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(acm).
		Build()

	r := &RestoreReconciler{
		Client:   base,
		Scheme:   scheme,
		Recorder: events.NewFakeRecorder(10),
	}

	trackedVelero := veleroapi.RestoreList{
		Items: []veleroapi.Restore{
			{ObjectMeta: metav1.ObjectMeta{Name: "creds-restore"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "resources-restore"}},
		},
	}
	mustWait, waitMsg, err, noNewVeleroRestore := r.initVeleroRestores(ctx, acm, true, &trackedVelero)
	if err != nil {
		t.Fatalf("initVeleroRestores: %v", err)
	}
	if mustWait {
		t.Fatalf("unexpected mustWait: %s", waitMsg)
	}
	if !noNewVeleroRestore {
		t.Fatalf("want noNewVeleroRestore true for sync early exit (tracked not missing), got false")
	}
}

// Test_initVeleroRestores_sync_noPriorRestoreCycle_fallsThroughToFullRestore covers the fix for a bug where
// a restore that had never actually completed a restore cycle - but whose phase was already
// Enabled/EnabledWithErrors because failOperatorValidation sets that phase on the very first validation
// failure, before any data is restored - was treated as an ongoing sync and could silently no-op via
// areTrackedRestoresMissing's vacuous "nothing tracked, so nothing is missing" result. With no tracked
// restore name set, this must fall through to the normal restore-creation path instead of early-exiting.
func Test_initVeleroRestores_sync_noPriorRestoreCycle_fallsThroughToFullRestore(t *testing.T) {
	ctx := context.Background()
	ns := "default"
	ts := "20240101120000"
	clusterLbl := map[string]string{
		BackupVeleroLabel:          "aa",
		BackupScheduleClusterLabel: "cls",
	}
	cred := *createBackup("acm-credentials-schedule-"+ts, ns).labels(clusterLbl).object
	res := *createBackup("acm-resources-schedule-"+ts, ns).labels(clusterLbl).object
	gen := *createBackup("acm-resources-generic-schedule-"+ts, ns).labels(clusterLbl).object

	acm := createACMRestore("restore-sync-no-prior-cycle", ns).
		syncRestoreWithNewBackups(true).
		veleroManagedClustersBackupName(skipRestoreStr).
		veleroCredentialsBackupName(latestBackupStr).
		veleroResourcesBackupName(latestBackupStr).
		phase(v1beta1.RestorePhaseEnabledError).
		object

	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := veleroapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	base := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(acm, &cred, &res, &gen).
		Build()

	r := &RestoreReconciler{
		Client:   base,
		Scheme:   scheme,
		Recorder: events.NewFakeRecorder(10),
	}

	emptyVelero := veleroapi.RestoreList{}
	_, _, err, noNewVeleroRestore := r.initVeleroRestores(ctx, acm, true, &emptyVelero)
	if err != nil {
		t.Fatalf("initVeleroRestores: %v", err)
	}
	if noNewVeleroRestore {
		t.Fatalf("want noNewVeleroRestore false: a restore with no prior restore cycle must not silently no-op")
	}
}
