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

package controllers

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/pkg/errors"

	v1 "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1beta1 "github.com/stolostron/cluster-backup-operator/api/v1beta1"
	veleroapi "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
)

var (
	apiGVStr = v1beta1.GroupVersion.String()
	// PublicAPIServerURL the public URL for the APIServer
	PublicAPIServerURL = ""
)

const (
	restoreOwnerKey            = ".metadata.controller"
	skipRestoreStr      string = "skip"
	latestBackupStr     string = "latest"
	restoreSyncInterval        = time.Minute * 30
	noopMsg                    = "Nothing to do for restore %s"

	backupPVCLabel  = "cluster.open-cluster-management.io/backup-pvc"
	pvcWaitInterval = time.Second * 10

	acmRestoreFinalizer = "restores.cluster.open-cluster-management.io/finalizer"
	ihcGroup            = "operator.open-cluster-management.io"
)

type DynamicStruct struct {
	dc  discovery.DiscoveryInterface
	dyn dynamic.Interface
}

type RestoreOptions struct {
	dynamicArgs DynamicStruct
	cleanupType v1beta1.CleanupType
	mapper      *restmapper.DeferredDiscoveryRESTMapper
}

// RestoreReconciler reconciles a Restore object
type RestoreReconciler struct {
	client.Client
	KubeClient      kubernetes.Interface
	DiscoveryClient discovery.DiscoveryInterface
	DynamicClient   dynamic.Interface
	Scheme          *runtime.Scheme
	Recorder        events.EventRecorder
}

//nolint:lll
//+kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=restores,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=restores/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=restores/finalizers,verbs=update
//+kubebuilder:rbac:groups=velero.io,resources=backups,verbs=get;list
//+kubebuilder:rbac:groups=velero.io,resources=restores,verbs=get;list;watch;create;update;delete
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=velero.io,resources=backupstoragelocations,verbs=get;list;watch
//+kubebuilder:rbac:groups=velero.io,resources=deletebackuprequests,verbs=create;list;watch
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=delete,resourceNames=acm-dr-required-operators
//+kubebuilder:rbac:groups=operators.coreos.com,resources=subscriptions,verbs=get;list
//+kubebuilder:rbac:groups=operators.coreos.com,resources=clusterserviceversions,verbs=get;list
//+kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
//nolint:funlen
func (r *RestoreReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	restoreLogger := log.FromContext(ctx)
	restore := &v1beta1.Restore{}

	// velero doesn't delete expired backups if they are in FailedValidation
	// workaround and delete expired or invalid validation backups them now
	cleanupExpiredValidationBackups(ctx, req.Namespace, r.Client)

	if err := r.Get(ctx, req.NamespacedName, restore); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// retrieve the velero restore (if any)
	veleroRestoreList := veleroapi.RestoreList{}
	if err := r.List(
		ctx,
		&veleroRestoreList,
		client.InNamespace(req.Namespace),
		client.MatchingFields{restoreOwnerKey: req.Name},
	); err != nil {
		msg := "unable to list velero restores for restore" +
			"namespace:" + req.Namespace +
			"name:" + req.Name
		restoreLogger.Error(err, msg)

		return ctrl.Result{}, err
	}
	internalHubResource, err := getInternalHubResource(ctx, r.DynamicClient)
	if err != nil {
		return ctrl.Result{}, err
	}

	isMarkedForDeletion := restore.GetDeletionTimestamp() != nil
	if !isMarkedForDeletion {
		if err := addResourcesFinalizer(ctx, r.Client, internalHubResource, restore); err != nil {
			restoreLogger.Info(fmt.Sprintf("addResourcesFinalizer: %s", err.Error()))
		}
	} else {
		// Run finalization logic. If the finalization
		// logic fails, don't remove the finalizer so
		// that we can retry during the next reconciliation.
		if err := finalizeRestore(ctx, r.Client, restore, veleroRestoreList); err != nil {
			// Logging err and returning nil to ensure wait
			restoreLogger.Info(fmt.Sprintf("Finalizing: %s", err.Error()))
			return ctrl.Result{RequeueAfter: pvcWaitInterval}, nil
		}
		// Remove restore finalizer for acm restore and internalhub resource if this is the only restore
		// Once all finalizers have been removed, the object will be deleted.
		return ctrl.Result{}, removeResourcesFinalizer(ctx, r.Client, internalHubResource, restore)
	}
	// check if internalhubcomponent is marked for deletion
	// delete this resource if that's the case
	if internalHubResource.GetDeletionTimestamp() != nil {
		// delete this acm resource
		return ctrl.Result{}, r.Delete(ctx, restore)
	}

	if restore.Status.Phase == v1beta1.RestorePhaseFinished ||
		restore.Status.Phase == v1beta1.RestorePhaseFinishedWithErrors {
		// don't process a restore resource if it's completed
		// try to add the finalizer
		return ctrl.Result{}, nil
	}

	// spec.hooks is accepted by the CRD but intentionally not propagated to the
	// emitted Velero restore (see setOptionalProperties) since it would let a
	// Restore author execute arbitrary commands inside restored pods using the
	// operator's own permissions. Surface that as a Warning event rather than
	// silently ignoring it.
	if len(restore.Spec.Hooks.Resources) > 0 {
		r.Recorder.Eventf(
			restore,
			nil,
			v1.EventTypeWarning,
			"RestoreHooksNotSupported",
			"RestoreHooksNotSupported",
			"spec.hooks is specified but is not propagated to the underlying Velero restore for "+
				"security reasons (restore hooks execute commands inside restored pods using the "+
				"operator's own permissions, which is a privilege-escalation risk); hooks will not "+
				"run. If you require restore hooks, create a Velero Restore directly instead.",
		)
	}

	// don't create restores if there is any other active resource in this namespace
	activeResourceMsg, err := isOtherResourcesRunning(ctx, r.Client, restore)
	if err != nil {
		return ctrl.Result{}, err
	}
	if activeResourceMsg != "" {
		updateRestoreStatus(
			restoreLogger,
			v1beta1.RestorePhaseFinishedWithErrors,
			activeResourceMsg,
			restore,
		)
		return ctrl.Result{}, errors.Wrap(
			r.Client.Status().Update(ctx, restore),
			activeResourceMsg,
		)
	}

	// don't create restores if the cleanup option is not valid
	activeResourceMsg = isValidCleanupOption(restore)
	if activeResourceMsg != "" {
		updateRestoreStatus(
			restoreLogger,
			v1beta1.RestorePhaseFinishedWithErrors,
			activeResourceMsg,
			restore,
		)
		return ctrl.Result{}, errors.Wrap(
			r.Client.Status().Update(ctx, restore),
			activeResourceMsg,
		)
	}

	if msg, retry := validateStorageSettings(ctx, r.Client, req.Name, req.Namespace, restore); msg != "" {

		updateRestoreStatus(restoreLogger, v1beta1.RestorePhaseError, msg, restore)

		if err := r.Client.Status().Update(ctx, restore); err != nil {
			return ctrl.Result{}, errors.Wrap(err, msg)
		}

		if retry {
			return ctrl.Result{RequeueAfter: failureInterval}, nil
		}

		return ctrl.Result{}, nil

	} else if (restore.Status.Phase == v1beta1.RestorePhaseEnabledError ||
		restore.Status.Phase == v1beta1.RestorePhaseError) &&
		strings.Contains(restore.Status.LastMessage, "BackupStorageLocation") {
		// if the restore is in enabled error phase, and the storage location is available,
		// update status based on velero restore status
		// This allows recovery from BSL errors by reprocessing the restore
		// get the list of velero restore resources created by this acm restore
		veleroRestoreList := veleroapi.RestoreList{}
		if err := r.List(
			ctx,
			&veleroRestoreList,
			client.InNamespace(restore.Namespace),
			client.MatchingFields{restoreOwnerKey: restore.Name},
		); err == nil {

			setRestorePhase(&veleroRestoreList, restore)
		}
		return ctrl.Result{}, r.Client.Status().Update(ctx, restore)
	}

	if restore.Spec.IgnoreOpValidation {
		ensureOperatorValidationBypassed(restore)
	}

	if operatorValidationShouldRun(restore) {
		opResult, proceed, opErr := r.reconcileOperatorValidation(ctx, restore)
		if opErr != nil {
			return ctrl.Result{}, opErr
		}
		if statusErr := r.Client.Status().Update(ctx, restore); statusErr != nil {
			return ctrl.Result{}, errors.Wrap(statusErr, "unable to update restore operator validation status")
		}
		if !proceed {
			return opResult, nil
		}
	}

	if restore.Spec.CleanupBeforeRestore != v1beta1.CleanupTypeNone &&
		restore.Status.Phase == "" {
		// update state only at the very beginning
		restore.Status.Phase = v1beta1.RestorePhaseStarted
		restore.Status.LastMessage = "Prepare to restore, cleaning up resources"
		err = r.Client.Status().Update(ctx, restore)
		if err != nil {
			restoreLogger.Error(err, "Error updating restore status")
			return ctrl.Result{}, err
		}

	}

	isValidSync, msg := isValidSyncOptions(restore)
	sync := isValidSync && restore.IsPhaseEnabled()
	isPVCStep := isPVCInitializationStep(restore, veleroRestoreList)
	// Operator-validation probe restores are owned by this ACM Restore too (see
	// createOperatorListVeleroRestore), so they show up in veleroRestoreList once
	// validation has created one. They are not a data restore, so a restore whose
	// only owned Velero Restore is a probe must still be treated as not-yet-started.
	initRestoreCond := mainVeleroRestoreCount(veleroRestoreList) == 0 || sync

	initOrPVC := initRestoreCond || isPVCStep
	var noNewVeleroRestoreCreated bool
	if initOrPVC {
		var mustwait bool
		var waitmsg string
		mustwait, waitmsg, err, noNewVeleroRestoreCreated = r.initVeleroRestores(ctx, restore, sync, &veleroRestoreList)
		if err != nil {
			msg := fmt.Sprintf(
				"unable to initialize Velero restores for restore %s/%s: %v",
				req.Namespace,
				req.Name,
				err,
			)
			restoreLogger.Error(err, msg)

			// set error status for all errors from initVeleroRestores
			updateRestoreStatus(restoreLogger, v1beta1.RestorePhaseError, err.Error(), restore)
			if updErr := r.Client.Status().Update(ctx, restore); updErr != nil {
				return ctrl.Result{}, errors.Wrap(updErr, msg)
			}
			return ctrl.Result{RequeueAfter: failureInterval}, nil
		}

		if mustwait {
			restore.Status.Phase = phaseAfterWait(restore)
			restore.Status.LastMessage = waitmsg
			if updErr := r.Client.Status().Update(ctx, restore); updErr != nil {
				return ctrl.Result{}, errors.Wrap(updErr, waitmsg)
			}
			return ctrl.Result{RequeueAfter: pvcWaitInterval}, nil
		}
	}
	// Run cleanup when past init (classic path) or when init ran but every Velero Restore Create was
	// AlreadyExists (no new Velero objects this pass). In the latter case initOrPVC can stay true
	// (e.g. sync), so cleanup must not be skipped or setRestorePhase never runs and the restore stalls.
	cleanupEligible := (!initRestoreCond && !initOrPVC) || (initOrPVC && noNewVeleroRestoreCreated)
	if cleanupEligible {
		r.cleanupOnRestore(ctx, restore)
	}

	// Always check for orphaned Velero restores (whose backing backups are gone)
	// This handles cases where backups are deleted/expired from storage
	r.cleanupOrphanedVeleroRestores(ctx, restore)

	if restore.Spec.SyncRestoreWithNewBackups && !isValidSync {
		restore.Status.LastMessage = restore.Status.LastMessage +
			" ; SyncRestoreWithNewBackups option is ignored because " + msg
	}

	// Set CompletionTimestamp for terminal success phases when cleanupOnRestore was skipped.
	// Omit RestorePhaseError: restore still reconciles and can recover (e.g. BSL available again).
	restoreCompleted := restore.Status.Phase == v1beta1.RestorePhaseFinished ||
		restore.Status.Phase == v1beta1.RestorePhaseFinishedWithErrors
	if restoreCompleted && restore.Status.CompletionTimestamp == nil {
		rightNow := metav1.Now()
		restore.Status.CompletionTimestamp = &rightNow
	}

	err = r.Client.Status().Update(ctx, restore)
	return sendResult(restore, err)
}

// If any pvcs were created on the backup hub using the backup-pvc label,
// wait for the pvc to be created by the pvc configmap
// the config map is restored with the credentials backup, which is the first backup to be restored
// wait for the pvc when only the credentials backup was created and the restore is not set to sync backup data
func isPVCInitializationStep(
	acmRestore *v1beta1.Restore,
	veleroRestoreList veleroapi.RestoreList,
) bool {
	isSync := acmRestore.Spec.SyncRestoreWithNewBackups
	isActiveDataBeingRestored := *acmRestore.Spec.VeleroManagedClustersBackupName != skipRestoreStr

	if isSync && !isActiveDataBeingRestored {
		// don't have to wait, this is a sync op, and active data is not restored yet
		return false
	}

	if !isSync && !isActiveDataBeingRestored {
		// don't have to wait, this is not a sync op, but active data is not restored with this restore
		return false
	}

	// active data is requested to be restored
	// get out of wait if the ManagedClusters has been restored
	for i := range veleroRestoreList.Items {
		veleroRestore := &veleroRestoreList.Items[i]

		if veleroRestore.Spec.ScheduleName == veleroScheduleNames[ManagedClusters] {
			// at least one restore not created by the credentials schedule, seems to be passed the  creds restore
			return false
		}
	}

	// should wait
	return true
}

// call clean up resources after the velero restore is completed
// execute any other post restore tasks
func (r *RestoreReconciler) cleanupOnRestore(
	ctx context.Context,
	acmRestore *v1beta1.Restore,
) {
	restoreLogger := log.FromContext(ctx)
	// get the list of velero restore resources created by this acm restore
	veleroRestoreList := veleroapi.RestoreList{}
	if err := r.List(
		ctx,
		&veleroRestoreList,
		client.InNamespace(acmRestore.Namespace),
		client.MatchingFields{restoreOwnerKey: acmRestore.Name},
	); err != nil {
		msg := "unable to list velero restores for acm restore" +
			"namespace:" + acmRestore.Namespace +
			"name:" + acmRestore.Name
		restoreLogger.Error(err, msg)
		return
	}

	_, cleanupOnRestore := setRestorePhase(&veleroRestoreList, acmRestore)

	reconcileArgs := DynamicStruct{
		dc:  r.DiscoveryClient,
		dyn: r.DynamicClient,
	}
	restoreOptions := RestoreOptions{
		dynamicArgs: reconcileArgs,
		cleanupType: acmRestore.Spec.CleanupBeforeRestore,
		mapper:      restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(r.DiscoveryClient)),
	}

	cleanupDeltaResources(ctx, r.Client, acmRestore, cleanupOnRestore, restoreOptions)
	executePostRestoreTasks(ctx, r.Client, acmRestore)

	// set CompletionTimestamp when cleanupOnRestore is true or restore is completed
	// the CompletionTimestamp must be set after cleanupDeltaResources and executePostRestoreTasks are completed
	restoreCompleted := (acmRestore.Status.Phase == v1beta1.RestorePhaseFinished ||
		acmRestore.Status.Phase == v1beta1.RestorePhaseFinishedWithErrors)
	if cleanupOnRestore || restoreCompleted {
		rightNow := metav1.Now()
		acmRestore.Status.CompletionTimestamp = &rightNow
	}
}

// cleanupOrphanedVeleroRestores deletes Velero restores whose backing Velero backups
// are missing, being deleted, or in FailedValidation state.
// It excludes "latest" restores (those currently tracked in ACM restore status) to avoid
// triggering unwanted new restores.
//
//nolint:funlen
func (r *RestoreReconciler) cleanupOrphanedVeleroRestores(
	ctx context.Context,
	acmRestore *v1beta1.Restore,
) {
	restoreLogger := log.FromContext(ctx)

	// Get all Velero restores owned by this ACM restore
	veleroRestoreList := veleroapi.RestoreList{}
	if err := r.List(
		ctx,
		&veleroRestoreList,
		client.InNamespace(acmRestore.Namespace),
		client.MatchingFields{restoreOwnerKey: acmRestore.Name},
	); err != nil {
		restoreLogger.Error(err, "Failed to list Velero restores for orphan cleanup")
		return
	}

	// Use getLatestVeleroRestores to identify which restores to KEEP
	// This includes both tracked restores and their -active variants
	latestRestores := getLatestVeleroRestores(&veleroRestoreList, acmRestore)
	latestRestoreNames := make(map[string]bool)
	for i := range latestRestores {
		latestRestoreNames[latestRestores[i].Name] = true
	}

	// Check each restore to see if its backing backup still exists
	for i := range veleroRestoreList.Items {
		restore := &veleroRestoreList.Items[i]

		// Skip if this is a current/latest restore - we don't want to delete it
		if latestRestoreNames[restore.Name] {
			continue
		}

		// Skip if restore is already being deleted
		if !restore.DeletionTimestamp.IsZero() {
			continue
		}

		// Skip if no backup name specified
		if restore.Spec.BackupName == "" {
			continue
		}

		// Check if the backup exists
		backup := &veleroapi.Backup{}
		backupKey := types.NamespacedName{
			Name:      restore.Spec.BackupName,
			Namespace: restore.Namespace,
		}

		err := r.Get(ctx, backupKey, backup)
		if err != nil {
			if k8serr.IsNotFound(err) {
				// Backup doesn't exist - delete the orphaned restore
				restoreLogger.Info(
					"Deleting orphaned Velero restore - backing backup not found",
					"restore", restore.Name,
					"backup", restore.Spec.BackupName,
				)
				if delErr := r.Delete(ctx, restore); delErr != nil && !k8serr.IsNotFound(delErr) {
					restoreLogger.Error(delErr, "Failed to delete orphaned restore", "restore", restore.Name)
				}
			}
			// Other errors are ignored - we'll check again on next reconcile
			continue
		}

		// Check if backup is being deleted or in an invalid state
		if !backup.DeletionTimestamp.IsZero() ||
			backup.Status.Phase == veleroapi.BackupPhaseDeleting ||
			backup.Status.Phase == veleroapi.BackupPhaseFailedValidation {
			restoreLogger.Info(
				"Deleting orphaned Velero restore - backing backup is being deleted or invalid",
				"restore", restore.Name,
				"backup", backup.Name,
				"backupPhase", backup.Status.Phase,
			)
			if delErr := r.Delete(ctx, restore); delErr != nil && !k8serr.IsNotFound(delErr) {
				restoreLogger.Error(delErr, "Failed to delete restore", "restore", restore.Name)
			}
		}
	}
}

func sendResult(restore *v1beta1.Restore, err error) (ctrl.Result, error) {
	wrapMsg := fmt.Sprintf("could not update status for restore %s/%s", restore.Namespace, restore.Name)
	if restore.Spec.SyncRestoreWithNewBackups &&
		restore.IsPhaseEnabled() {

		tryAgain := restoreSyncInterval
		if restore.Spec.RestoreSyncInterval.Duration != 0 {
			tryAgain = restore.Spec.RestoreSyncInterval.Duration
		}
		if err != nil {
			return ctrl.Result{}, errors.Wrap(err, wrapMsg)
		}
		return ctrl.Result{RequeueAfter: tryAgain}, nil
	}

	return ctrl.Result{}, errors.Wrap(err, wrapMsg)
}

// SetupWithManager sets up the controller with the Manager.
func (r *RestoreReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&veleroapi.Restore{},
		restoreOwnerKey,
		func(rawObj client.Object) []string {
			// grab the job object, extract the owner...
			job := rawObj.(*veleroapi.Restore)
			owner := metav1.GetControllerOf(job)
			if owner == nil || owner.APIVersion != apiGVStr || owner.Kind != "Restore" {
				return nil
			}

			return []string{owner.Name}
		}); err != nil {
		return err
	}

	// watch InternalHubComponent as an unstructured resource
	ihc := &unstructured.Unstructured{}
	ihc.SetGroupVersionKind(schema.GroupVersionKind{
		Kind:    "InternalHubComponent",
		Group:   ihcGroup,
		Version: "v1",
	})

	return ctrl.NewControllerManagedBy(mgr).
		For(&v1beta1.Restore{}).
		Owns(&veleroapi.Restore{}).
		Watches(ihc,
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
				return mapFuncTriggerFinalizers(ctx, mgr.GetClient(), o)
			}), builder.WithPredicates(processFinalizersPredicate())).
		Complete(r)
}

// process InternalHubComponent resources and watch for a delete action
func mapFuncTriggerFinalizers(ctx context.Context, k8sClient client.Client,
	o client.Object) []reconcile.Request {

	reqs := []reconcile.Request{}

	if o.GetName() != "cluster-backup" {
		return reqs
	}

	if o.GetDeletionTimestamp() != nil {
		// get all acm restore resources
		rsList := &v1beta1.RestoreList{}
		err := k8sClient.List(ctx, rsList)
		if err != nil {
			return []reconcile.Request{}
		}

		for i := range rsList.Items {
			rs := rsList.Items[i]
			reqs = append(reqs, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      rs.GetName(),
					Namespace: rs.GetNamespace(),
				},
			})
		}
	}

	return reqs
}

func processFinalizersPredicate() predicate.Predicate {
	// Only reconcile acm Restore resources when deleting the InternalHubComponent
	return predicate.Funcs{
		CreateFunc: func(_ event.CreateEvent) bool {
			return false
		},
		DeleteFunc: func(_ event.DeleteEvent) bool {
			return true
		},
		UpdateFunc: func(_ event.UpdateEvent) bool {
			return true
		},
		GenericFunc: func(_ event.GenericEvent) bool {
			return false
		},
	}
}

// mostRecent defines type and code to sort velero backups
// according to start timestamp
type mostRecent []veleroapi.Backup

func (backups mostRecent) Len() int { return len(backups) }

func (backups mostRecent) Swap(i, j int) {
	backups[i], backups[j] = backups[j], backups[i]
}

func (backups mostRecent) Less(i, j int) bool {
	return backups[j].Status.StartTimestamp.Before(backups[i].Status.StartTimestamp)
}

// mainVeleroRestoreCount counts the Velero restores owned by this ACM Restore,
// excluding operator-validation probe restores (see isOperatorValidationVeleroRestore),
// which exist to validate required operators and never carry hub data.
func mainVeleroRestoreCount(veleroRestoreList veleroapi.RestoreList) int {
	count := 0
	for i := range veleroRestoreList.Items {
		if !isOperatorValidationVeleroRestore(&veleroRestoreList.Items[i]) {
			count++
		}
	}
	return count
}

// phaseAfterWait returns the Restore phase to record when Reconcile must wait and retry
// (e.g. for a PVC, or for operator validation to catch up to a newer backup) before
// creating any Velero restores this cycle. An already-Enabled sync restore must stay
// Enabled: IsPhaseEnabled() gates whether the next reconcile still treats it as an
// ongoing sync, and downgrading it to Started would stall the restore for an extra
// cycle even once the wait condition clears.
func phaseAfterWait(restore *v1beta1.Restore) v1beta1.RestorePhase {
	if restore.IsPhaseEnabled() {
		return restore.Status.Phase
	}
	return v1beta1.RestorePhaseStarted
}

// areTrackedRestoresMissing checks if any tracked Velero restore is missing from the cluster
func areTrackedRestoresMissing(
	restore *v1beta1.Restore,
	veleroRestoreList *veleroapi.RestoreList,
) bool {
	if veleroRestoreList == nil {
		return true
	}

	existingRestores := make(map[string]bool)
	for i := range veleroRestoreList.Items {
		existingRestores[veleroRestoreList.Items[i].Name] = true
	}

	trackedNames := []string{
		restore.Status.VeleroManagedClustersRestoreName,
		restore.Status.VeleroResourcesRestoreName,
		restore.Status.VeleroGenericResourcesRestoreName,
		restore.Status.VeleroCredentialsRestoreName,
	}

	for _, name := range trackedNames {
		if name != "" && !existingRestores[name] {
			return true
		}
	}

	return false
}

// create velero.io.Restore resource for each resource type
//
//nolint:funlen
func (r *RestoreReconciler) initVeleroRestores(
	ctx context.Context,
	restore *v1beta1.Restore,
	sync bool,
	veleroRestoreList *veleroapi.RestoreList,
) (bool, string, error, bool) {
	restoreLogger := log.FromContext(ctx)

	restoreOnlyManagedClusters, noNewRestoreNeeded := r.resolveRestoreOnlyManagedClusters(
		ctx, restore, sync, veleroRestoreList,
	)
	if noNewRestoreNeeded {
		return false, "", nil, true
	}

	// loop through resourceTypes to create a Velero restore per type
	resKeys, veleroRestoresToCreate, err := retrieveRestoreDetails(
		ctx,
		r.Client,
		r.Scheme,
		restore,
		restoreOnlyManagedClusters,
	)
	if err != nil {
		return false, "", err, false
	}
	if len(veleroRestoresToCreate) == 0 {
		updateRestoreStatus(
			restoreLogger,
			v1beta1.RestorePhaseFinished,
			fmt.Sprintf(noopMsg, restore.Name),
			restore,
		)
		return false, "", nil, false
	}

	if operatorValidationBackupMismatch(restore, veleroRestoresToCreate) {
		// A new credentials backup completed between operator validation's own Backup
		// List and the List retrieveRestoreDetails just did independently - the backup
		// about to be restored here was never validated. Clear the stale Passed/Skipped
		// result so operatorValidationShouldRun re-validates next reconcile: for a
		// non-sync restore, a Passed/Skipped status otherwise ends validation for good
		// and this wait would never clear.
		restore.Status.OperatorValidation = nil
		waitMsg := "newer credentials backup detected after operator validation; " +
			"waiting for the next validation cycle"
		return true, waitMsg, nil, false
	}

	return r.createPlannedVeleroRestores(ctx, restore, resKeys, veleroRestoresToCreate)
}

// resolveRestoreOnlyManagedClusters decides, for an ongoing sync, whether this reconcile
// should only restore managed-cluster activation data (restoreOnlyManagedClusters) or needs
// no new Velero restore at all (noNewRestoreNeeded - the caller must then return early with
// noNewVeleroRestore=true). For a restore that isn't an ongoing sync, it always returns
// restoreOnlyManagedClusters=false, noNewRestoreNeeded=false.
func (r *RestoreReconciler) resolveRestoreOnlyManagedClusters(
	ctx context.Context,
	restore *v1beta1.Restore,
	sync bool,
	veleroRestoreList *veleroapi.RestoreList,
) (restoreOnlyManagedClusters bool, noNewRestoreNeeded bool) {
	restoreLogger := log.FromContext(ctx)

	// A restore phase of Enabled/EnabledWithErrors does not always mean a restore cycle
	// actually ran: operator validation can set EnabledWithErrors (see
	// failOperatorValidation) on the very first reconcile, before any data has been
	// restored. IsPhaseEnabled() (and so sync, computed from it) can't tell that apart
	// from a genuine prior Enabled cycle, so treat "sync" as meaningful here only once
	// there is concrete evidence a restore cycle actually happened.
	hadPriorRestoreCycle := restore.Status.VeleroCredentialsRestoreName != "" ||
		restore.Status.VeleroResourcesRestoreName != "" ||
		restore.Status.VeleroManagedClustersRestoreName != "" ||
		restore.Status.VeleroGenericResourcesRestoreName != ""

	if !sync || !hadPriorRestoreCycle {
		return false, false
	}

	newBackupsAvailable := isNewBackupAvailable(ctx, r.Client, restore, Resources) ||
		isNewBackupAvailable(ctx, r.Client, restore, Credentials)

	if newBackupsAvailable {
		restoreLogger.Info(
			"new backups available to sync with for this restore",
			"name", restore.Name,
			"namespace", restore.Namespace,
		)
		return false, false
	}

	if restore.Status.VeleroManagedClustersRestoreName == "" &&
		*restore.Spec.VeleroManagedClustersBackupName == latestBackupStr {
		// check if the managed cluster resources were not restored yet
		// allow that now
		return true, false
	}

	// check if any tracked restore is missing from the cluster
	if !areTrackedRestoresMissing(restore, veleroRestoreList) {
		return false, true
	}
	restoreLogger.Info(
		"tracked Velero restore(s) missing, will recreate",
		"name", restore.Name,
		"namespace", restore.Namespace,
	)
	return false, false
}

// createPlannedVeleroRestores creates the Velero restore for each planned resource type and
// tracks their names on restore.Status.
func (r *RestoreReconciler) createPlannedVeleroRestores(
	ctx context.Context,
	restore *v1beta1.Restore,
	resKeys []ResourceType,
	veleroRestoresToCreate map[ResourceType]*veleroapi.Restore,
) (bool, string, error, bool) {
	newVeleroRestoreCreated := false
	anyVeleroCreateFailed := false

	// now create the restore resources and start the actual restore
	for resKey := range resKeys {
		key := resKeys[resKey]
		if veleroRestoresToCreate[key] == nil {
			// this type of backup is not restored now
			continue
		}

		created, createFailed, mustWait, waitMsg := r.createSingleVeleroRestore(ctx, restore, key, veleroRestoresToCreate)
		if created {
			newVeleroRestoreCreated = true
		}
		if createFailed {
			anyVeleroCreateFailed = true
		}
		if mustWait {
			// some PVCs were not created yet, wait for them
			return true, waitMsg, nil, false
		}
	}

	if newVeleroRestoreCreated {
		restore.Status.Phase = v1beta1.RestorePhaseStarted
		restore.Status.LastMessage = fmt.Sprintf("Restore %s started", restore.Name)
	}
	// Signal cleanup when no new Velero Restore was created (e.g. all Create returned AlreadyExists)
	// without non-AlreadyExists failures — cleanup runs setRestorePhase / post-restore work.
	noNewVeleroRestore := !newVeleroRestoreCreated && !anyVeleroCreateFailed
	return false, "", nil, noNewVeleroRestore
}

// recordVeleroRestoreName tracks the Velero restore name for resourceType on restore.Status.
func recordVeleroRestoreName(restore *v1beta1.Restore, key ResourceType, name string) {
	switch key {
	case ManagedClusters:
		restore.Status.VeleroManagedClustersRestoreName = name
	case Credentials:
		restore.Status.VeleroCredentialsRestoreName = name
	case Resources:
		restore.Status.VeleroResourcesRestoreName = name
	case ResourcesGeneric:
		restore.Status.VeleroGenericResourcesRestoreName = name
	}
}

// createSingleVeleroRestore creates the Velero restore for a single planned resource type,
// tracking its name on restore.Status and signaling whether the caller must wait for PVCs.
func (r *RestoreReconciler) createSingleVeleroRestore(
	ctx context.Context,
	restore *v1beta1.Restore,
	key ResourceType,
	veleroRestoresToCreate map[ResourceType]*veleroapi.Restore,
) (created, createFailed, mustWait bool, waitMsg string) {
	restoreLogger := log.FromContext(ctx)
	restoreObj := veleroRestoresToCreate[key]

	if key == Credentials || key == ResourcesGeneric {
		// if restoring the resources but not the managed clusters,
		// do not restore activation resources
		req := &metav1.LabelSelectorRequirement{}
		req.Key = backupCredsClusterLabel
		req.Operator = "NotIn"
		req.Values = []string{ClusterActivationLabel}

		addRestoreLabelSelector(restoreObj, *req)
	}

	isCredsClsOnActiveStep := updateLabelsForActiveResources(restore, key, veleroRestoresToCreate)
	err := r.Create(ctx, restoreObj, &client.CreateOptions{})

	if err != nil {
		if !k8serr.IsAlreadyExists(err) {
			createFailed = true
			// log the error only if it is not an already exists error
			restoreLogger.Info(
				fmt.Sprintf("unable to create Velero restore for restore %s:%s, error:%s",
					restoreObj.Namespace, restoreObj.Name, err.Error()),
			)
		}

		if k8serr.IsAlreadyExists(err) && (key == Credentials || key == ResourcesGeneric) {
			recordVeleroRestoreName(restore, key, restoreObj.Name)
		}
	} else {
		created = true
		r.Recorder.Eventf(
			restore,
			nil,
			v1.EventTypeNormal,
			"VeleroRestoreCreated",
			"CreateRestore",
			"Velero restore created: %s", restoreObj.Name,
		)
		recordVeleroRestoreName(restore, key, restoreObj.Name)
	}
	// check if needed to wait for pvcs to be created before the app data is restored
	if isCredsClsOnActiveStep {
		if shouldWait, wMsg := processRestoreWait(ctx, r.Client, restoreObj.Name, restore.Namespace); shouldWait {
			return created, createFailed, true, wMsg
		}
	}
	return created, createFailed, false, ""
}

// for an activation phase update restore labels to include activation resources
func updateLabelsForActiveResources(
	restore *v1beta1.Restore,
	key ResourceType,
	veleroRestoresToCreate map[ResourceType]*veleroapi.Restore,
) bool {
	// check if this is the credential restore run
	// during the cluster activation step
	isCredsClsOnActiveStep := false

	restoreObj := veleroRestoresToCreate[key]

	shouldAddActivationLabel := key == CredentialsActive || key == ResourcesGenericActive
	if shouldAddActivationLabel {
		// if restoring the ManagedClusters
		// and resources are not restored or this is a sync phase
		// need to restore the generic resources for the activation phase

		// if restoring the ManagedClusters need to restore the credentials resources for the activation phase
		// if managed clusters are restored, then need to restore the credentials to get active resources

		req := &metav1.LabelSelectorRequirement{}
		req.Key = backupCredsClusterLabel
		req.Operator = "In"
		req.Values = []string{ClusterActivationLabel}

		addRestoreLabelSelector(restoreObj, *req)

		// use a different name for this activation restore; if this Restore was run using the sync operation,
		// the generic and credentials restore for this backup name already exist
		if (key == ResourcesGenericActive && *restore.Spec.VeleroResourcesBackupName != skipRestoreStr) ||
			(key == CredentialsActive && *restore.Spec.VeleroCredentialsBackupName != skipRestoreStr) {
			veleroRestoresToCreate[key].Name = veleroRestoresToCreate[key].Name + "-active"
		}
	}

	if key == CredentialsActive && veleroRestoresToCreate[ManagedClusters] != nil {
		// this is a credentials restore with managed clusters being restored
		// wait for the creation of the PVCs defined by backup-pvc configmaps stored by this backup
		isCredsClsOnActiveStep = true
	}

	return isCredsClsOnActiveStep
}

// check if the credentials backup has any velero pvcs configuration
// then verify if the PVC have been created and wait for the
// PVC to be created by the backup-pvc policy
func processRestoreWait(
	ctx context.Context,
	c client.Client,
	restoreName string,
	restoreNamespace string,
) (bool, string) {
	restoreLogger := log.FromContext(ctx)
	restoreLogger.Info("Enter processRestoreWait " + restoreName)

	restore := &veleroapi.Restore{}
	lookupKey := types.NamespacedName{
		Name:      restoreName,
		Namespace: restoreNamespace,
	}

	status := veleroapi.RestorePhaseNew
	if err := c.Get(ctx, lookupKey, restore); err == nil {
		status = restore.Status.Phase
	}

	if status == "" || status == veleroapi.RestorePhaseNew || status == veleroapi.RestorePhaseInProgress {
		// look for the list of PVCs, wait first for the backup to complete
		restoreLogger.Info("Exit processRestoreWait wait, restore not completed")
		return true, "waiting for restore to complete " + restoreName
	}

	// look for all PVC configmaps with  label and verify the PVC was created
	configMaps := &v1.ConfigMapList{}
	vLabel, _ := labels.NewRequirement(backupPVCLabel,
		selection.Exists, []string{})

	labelSelector := labels.NewSelector()
	selector := labelSelector.Add(*vLabel)
	if err := c.List(ctx, configMaps, &client.ListOptions{
		LabelSelector: selector,
	}); err == nil {
		pvcs := []string{}
		for i := range configMaps.Items {
			restoreLogger.Info(fmt.Sprintf("checking configmap %s:%s", configMaps.Items[i].Namespace, configMaps.Items[i].Name))
			pvc := &v1.PersistentVolumeClaim{}
			pvcName := configMaps.Items[i].GetLabels()[backupPVCLabel]
			pvcNS := configMaps.Items[i].Namespace
			lookupKey := types.NamespacedName{
				Name:      pvcName,
				Namespace: pvcNS,
			}
			restoreLogger.Info(fmt.Sprintf("Check if PVC exists %s:%s", pvcNS, pvcName))
			if errPVC := c.Get(ctx, lookupKey, pvc); errPVC != nil {
				restoreLogger.Info(fmt.Sprintf("PVC not found %s:%s", pvcNS, pvcName))
				pvcs = append(pvcs, pvcName+":"+pvcNS)
			}
		}
		if len(pvcs) > 0 {
			restoreLogger.Info("Exit processRestoreWait, PVCs not found : " + strings.Join(pvcs, ", "))
			return true, "waiting for PVC " + strings.Join(pvcs, ", ")
		}
	}

	restoreLogger.Info("Exit processRestoreWait with no wait")

	return false, ""
}
