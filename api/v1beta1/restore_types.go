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

package v1beta1

import (
	"strings"

	veleroapi "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RestorePhase contains the phase of the restore
type RestorePhase string

const (
	// RestorePhaseStarted means the restore has been initialized and started
	RestorePhaseStarted = "Started"
	// RestorePhaseRunning means the restore is running and not yet finished
	RestorePhaseRunning = "Running"
	// RestorePhaseFinished means the restore finsihed
	RestorePhaseFinished = "Finished"
	// RestorePhaseFinishedWithErrors means the restore finsihed with 1+ errors restoring individual items
	RestorePhaseFinishedWithErrors = "FinishedWithErrors"
	// RestorePhaseError means the restore is in error phase and was unable to execute
	RestorePhaseError = "Error"
	// RestorePhaseUnknown means the restore is in unknown phase
	RestorePhaseUnknown = "Unknown"
	// RestorePhaseEnabledError means the restore is in enabled phase
	// but encountered errors during sync (used in sync mode when errors occur)
	RestorePhaseEnabledError = "EnabledWithErrors"
	// RestorePhaseEnabled means the restore is enabled and will continue syncing with new backups
	RestorePhaseEnabled = "Enabled"
)

type CleanupType string

const (
	// clean up only resources created as a result of a previous restore operation
	CleanupTypeRestored = "CleanupRestored"
	// don't clean up any resources
	// this can be used on a new hub where there is no need to clean up any previously created data
	CleanupTypeNone = "None"
	// clean up all resources created by CRD in the acm backup included criteria,
	// even if these resources were not created by a previous restore
	// this option cleans up all resources not available with the current restored backup,
	// including user created resources
	// Use this option with caution as this could cleanup hub or user created resources
	CleanupTypeAll = "CleanupAll"
)

// RestoreCleanupAllAnnotation must be present on a Restore CR with value
// "true" for cleanupBeforeRestore=CleanupAll to be honored. CleanupAll drives
// the operator ServiceAccount to mass-delete ACM-scoped Secrets, ConfigMaps
// and discovered CRs that are not in the selected backup, so it is gated
// behind an explicit per-Restore acknowledgement rather than being reachable
// from spec alone.
const RestoreCleanupAllAnnotation = "cluster.open-cluster-management.io/restore-cleanup-all-confirmed"

// RestoreSpec defines the desired state of Restore
type RestoreSpec struct {
	// VeleroManagedClustersBackupName is the name of the velero back-up used to restore managed clusters.
	// Is required, valid values are latest, skip or backup_name
	// If value is set to latest, the latest backup is used, skip will not restore this type of backup
	// backup_name points to the name of the backup to be restored
	// +kubebuilder:validation:Required
	VeleroManagedClustersBackupName *string `json:"veleroManagedClustersBackupName"`
	// VeleroResourcesBackupName is the name of the velero back-up used to restore resources.
	// Is required, valid values are latest, skip or backup_name
	// If value is set to latest, the latest backup is used, skip will not restore this type of backup
	// backup_name points to the name of the backup to be restored
	// +kubebuilder:validation:Required
	VeleroResourcesBackupName *string `json:"veleroResourcesBackupName"`
	// VeleroCredentialsBackupName is the name of the velero back-up used to restore credentials.
	// Is required, valid values are latest, skip or backup_name
	// If value is set to latest, the latest backup is used, skip will not restore this type of backup
	// backup_name points to the name of the backup to be restored
	// +kubebuilder:validation:Required
	VeleroCredentialsBackupName *string `json:"veleroCredentialsBackupName"`
	// +kubebuilder:validation:Required
	// CleanupBeforeRestore selects how the operator performs post-restore cleanup on the hub after Velero restores
	// complete (delta resources not matching the current backup).
	// One of: CleanupRestored (remove resources from a prior restore that are not part of the current restored backup),
	// None (skip post-restore cleanup, typical for a fresh hub),
	// CleanupAll (broader cleanup of ACM-scoped resources not in the current backup, including user-created; use with
	// caution).
	CleanupBeforeRestore CleanupType `json:"cleanupBeforeRestore"`
	// +kubebuilder:validation:Optional
	// Set this to true if you want to keep checking for new backups and restore if updates are available.
	// If not defined, the value is set to false.
	// For this option to work, you need to set VeleroResourcesBackupName and VeleroCredentialsBackupName
	// to latest and VeleroManagedClustersBackupName to skip
	SyncRestoreWithNewBackups bool `json:"syncRestoreWithNewBackups,omitempty"`
	// +kubebuilder:validation:Optional
	// Used in combination with the SyncRestoreWithNewBackups property
	// When SyncRestoreWithNewBackups is set to true, defines the duration for checking on new backups
	// If not defined and SyncRestoreWithNewBackups is set to true, it defaults to 30minutes
	RestoreSyncInterval metav1.Duration `json:"restoreSyncInterval,omitempty"`

	// velero option -  RestorePVs specifies whether to restore all included
	// PVs from snapshot (via the cloudprovider).
	// +optional
	// +nullable
	RestorePVs *bool `json:"restorePVs,omitempty"`

	// velero option -  RestoreStatus specifies which resources we should restore the status
	// field. If nil, no objects are included. Optional.
	// +optional
	// +nullable
	RestoreStatus *veleroapi.RestoreStatusSpec `json:"restoreStatus,omitempty"`

	// velero option - PreserveNodePorts specifies whether to restore old nodePorts from backup.
	// +optional
	// +nullable
	PreserveNodePorts *bool `json:"preserveNodePorts,omitempty"`

	// Hooks is accepted for backward compatibility but is NOT propagated to the
	// underlying Velero Restore and has no effect: Velero restore hooks execute
	// commands inside restored pods using this operator's own permissions, which
	// would let a Restore author run arbitrary commands they are not otherwise
	// authorized to run. A Warning event is emitted on the Restore when this
	// field is set. Users who need Velero restore hooks must create a Velero
	// Restore directly and hold the RBAC to do so.
	// +optional
	Hooks veleroapi.RestoreHooks `json:"hooks,omitempty"`

	// velero option - IncludedNamespaces is a slice of namespace names to include objects
	// from. If empty, all namespaces are included.
	// +optional
	// +nullable
	IncludedNamespaces []string `json:"includedNamespaces,omitempty"`

	// velero option - ExcludedNamespaces contains a list of namespaces that are not
	// included in the restore.
	// +optional
	// +nullable
	ExcludedNamespaces []string `json:"excludedNamespaces,omitempty"`

	// velero option - IncludedResources is a slice of resource names to include
	// in the restore. If empty, all resources in the backup are included.
	// +optional
	// +nullable
	IncludedResources []string `json:"includedResources,omitempty"`

	// velero option - ExcludedResources is a slice of resource names that are not
	// included in the restore.
	// +optional
	// +nullable
	ExcludedResources []string `json:"excludedResources,omitempty"`

	// velero option - LabelSelector is a metav1.LabelSelector to filter with
	// when restoring individual objects from the backup. If empty
	// or nil, all objects are included. Optional.
	// +optional
	// +nullable
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`

	// velero option - OrLabelSelectors is list of metav1.LabelSelector to filter with
	// when restoring individual objects from the backup. If multiple provided
	// they will be joined by the OR operator. LabelSelector as well as
	// OrLabelSelectors cannot co-exist in restore request, only one of them
	// can be used
	// +optional
	// +nullable
	OrLabelSelectors []*metav1.LabelSelector `json:"orLabelSelectors,omitempty"`

	// velero option - NamespaceMapping is a map of source namespace names
	// to target namespace names to restore into. Any source
	// namespaces not included in the map will be restored into
	// namespaces of the same name.
	// +optional
	NamespaceMapping map[string]string `json:"namespaceMapping,omitempty"`

	// IgnoreOpValidation skips pre-restore validation that required operators
	// recorded on the primary hub are installed on this cluster. Use only when
	// you accept the risk of a partial restore (Velero skips CRs whose CRDs are
	// not served). Default false.
	// +optional
	IgnoreOpValidation bool `json:"ignoreOpValidation,omitempty"`
}

// HubRequiredOperatorsConfigMapName is the ConfigMap that lists OLM operators
// the primary hub had installed when the credentials backup was taken.
const HubRequiredOperatorsConfigMapName = "acm-dr-required-operators"

// HubRequiredOperatorsBackupLabelValue is the value for label
// cluster.open-cluster-management.io/backup on that ConfigMap so it is
// included in the credentials backup and not treated as cluster-activation data.
const HubRequiredOperatorsBackupLabelValue = "acm-dr-operators"

// OperatorValidationState summarizes operator preflight on the restore hub.
type OperatorValidationState string

const (
	OperatorValidationPending       OperatorValidationState = "Pending"
	OperatorValidationRestoringList OperatorValidationState = "RestoringList"
	OperatorValidationPassed        OperatorValidationState = "Passed"
	OperatorValidationSkipped       OperatorValidationState = "Skipped"
	OperatorValidationFailed        OperatorValidationState = "Failed"
	OperatorValidationBypassed      OperatorValidationState = "Bypassed"
)

// OperatorValidationStatus records operator preflight for this ACM Restore.
type OperatorValidationStatus struct {
	// State is the current outcome of operator validation.
	// +optional
	State OperatorValidationState `json:"state,omitempty"`
	// BackupName is the Velero credentials backup whose operator list was used.
	// +optional
	BackupName string `json:"backupName,omitempty"`
	// Message is a human-readable summary for operators and support.
	// +optional
	Message string `json:"message,omitempty"`
	// MissingOperators lists packages that were required but not satisfied.
	// +optional
	MissingOperators []string `json:"missingOperators,omitempty"`
}

// RestoreStatus defines the observed state of Restore
type RestoreStatus struct {
	// VeleroManagedClustersRestoreName is the name of the Velero Restore object created to restore managed-cluster
	// activation resources. Empty if veleroManagedClustersBackupName was set to "skip" or a restore was not created yet.
	// +kubebuilder:validation:Optional
	VeleroManagedClustersRestoreName string `json:"veleroManagedClustersRestoreName,omitempty"`
	// VeleroResourcesRestoreName is the name of the Velero Restore object created to restore ACM hub resources
	// (applications, policies, and related hub content). Empty if skipped or not yet created.
	// +kubebuilder:validation:Optional
	VeleroResourcesRestoreName string `json:"veleroResourcesRestoreName,omitempty"`
	// VeleroGenericResourcesRestoreName is the name of the Velero Restore object created to restore generic
	// (non-cluster, non-credential) resources. Empty if skipped or not yet created.
	// +kubebuilder:validation:Optional
	VeleroGenericResourcesRestoreName string `json:"veleroGenericResourcesRestoreName,omitempty"`
	// VeleroCredentialsRestoreName is the name of the Velero Restore object created to restore credential backups
	// (secrets, service accounts). Empty if veleroCredentialsBackupName was set to "skip" or a restore was not created
	// yet.
	// +kubebuilder:validation:Optional
	VeleroCredentialsRestoreName string `json:"veleroCredentialsRestoreName,omitempty"`
	// VeleroOperatorListRestoreName is the Velero Restore that recovers only the
	// acm-dr-required-operators ConfigMap before the main hub restore runs.
	// +kubebuilder:validation:Optional
	VeleroOperatorListRestoreName string `json:"veleroOperatorListRestoreName,omitempty"`
	// OperatorValidation records pre-restore checks against operators listed by
	// the primary hub. Empty until validation runs.
	// +optional
	OperatorValidation *OperatorValidationStatus `json:"operatorValidation,omitempty"`
	// Phase is the current lifecycle phase of the ACM Restore (aggregated from Velero restore progress and sync mode).
	// One of: Started, Running, Finished, FinishedWithErrors, Error, Unknown, Enabled, EnabledWithErrors.
	// +kubebuilder:validation:Optional
	Phase RestorePhase `json:"phase"`
	// LastMessage is a human-readable message describing the outcome of the most recent restore operation or the reason
	// for the current phase.
	// +kubebuilder:validation:Optional
	LastMessage string `json:"lastMessage"`
	// Messages contains any messages that were encountered during the restore process.
	// +optional
	// +nullable
	Messages []string `json:"messages,omitempty"`
	// CompletionTimestamp records the time the restore operation was completed.
	// +optional
	// +nullable
	CompletionTimestamp *metav1.Time `json:"completionTimestamp,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:validation:Optional
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName={"crst"}
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.lastMessage`

// Restore is an ACM resource that you can use to restore resources from a cluster backup to a target cluster.
// The restore resource has properties that you can use to restore only passive data or to restore managed cluster
// activation resources.
// Additionally, it has a property that you can use to periodically check for new backups and automatically restore
// them on the target cluster.
type Restore struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RestoreSpec   `json:"spec,omitempty"`
	Status RestoreStatus `json:"status,omitempty"`
}

// Restore condition type
const (
	// RestoreComplete means the restore runs to completion
	RestoreComplete = "Complete"
)

// Valid Restore Reason
const (
	RestoreReasonNotStarted = "RestoreNotStarted"
	RestoreReasonStarted    = "RestoreStarted"
	RestoreReasonRunning    = "RestoreRunning"
	RestoreReasonFinished   = "RestoreFinished"
)

//+kubebuilder:object:root=true

// RestoreList contains a list of Restore
type RestoreList struct {
	metav1.TypeMeta `          json:",inline"`
	metav1.ListMeta `          json:"metadata,omitempty"`
	Items           []Restore `json:"items"`
}

// IsPhaseEnabled returns true if the restore phase is Enabled or starts with Enabled
// (e.g., Enabled, EnabledWithErrors)
func (r *Restore) IsPhaseEnabled() bool {
	return strings.HasPrefix(string(r.Status.Phase), RestorePhaseEnabled)
}

func init() {
	SchemeBuilder.Register(&Restore{}, &RestoreList{})
}
