/*
Copyright 2021 Syntasso.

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

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/go-logr/logr"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/logging"
	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/lib/dryrun"
	"github.com/syntasso/kratix/lib/hash"
	"github.com/syntasso/kratix/lib/kstatus"
	"github.com/syntasso/kratix/lib/objectutil"
	"github.com/syntasso/kratix/lib/resourceutil"
	"github.com/syntasso/kratix/lib/workflow"

	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"

	"go.opentelemetry.io/otel/attribute"
)

const (
	workFinalizer                     = platformv1alpha1.KratixPrefix + "work-cleanup"
	stepsCleanupFinalizer             = platformv1alpha1.KratixPrefix + "steps-cleanup"
	resourceBindingFinalizer          = platformv1alpha1.KratixPrefix + "resource-binding-cleanup"
	resourcePromiseVersionStatus      = "promiseVersion"
	resourceBindingVersionStatus      = "resourceBindingVersion"
	promiseRevisionLookupFailedReason = "FailedPromiseRevisionLookup"
	LatestVersion                     = "latest"
)

type DynamicResourceRequestController struct {
	// use same naming conventions as other controllers
	Client                 client.Client
	APIReader              client.Reader
	GVK                    *schema.GroupVersionKind
	Scheme                 *runtime.Scheme
	PromiseIdentifier      string
	Log                    logr.Logger
	UID                    string
	WatchStopped           bool
	CRD                    *apiextensionsv1.CustomResourceDefinition
	Controller             crcontroller.Controller
	CanCreateResources     *bool
	NumberOfJobsToKeep     int
	ReconciliationInterval time.Duration
	ReconcileAfterFailure  bool
	EventRecorder          events.EventRecorder
	ResourceBindingPinned  bool
	// DryRunEnabled mirrors featureFlags.dryRun from the Kratix config. When
	// false, dry-run labels on a resource request are ignored, so a stray label
	// cannot divert a request into the dry-run paths.
	DryRunEnabled bool
}

//+kubebuilder:rbac:groups="batch",resources=jobs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=namespaces,verbs=get

// Reconcile reconciles a Dynamically Generated Resource object.
func (r *DynamicResourceRequestController) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	if r.WatchStopped {
		// WatchStopped means the controller's informer no longer watches the CRD.
		// This effectively shuts down the controller because it is no longer
		// watching the CRD.
		//
		// The one exception is that it still watches Jobs, Work, and
		// ResourceBindings with the corresponding labels. In practice, none of
		// those should exist when the Promise is deleted, so this should be
		// harmless.
		return ctrl.Result{}, nil
	}

	baseLogger := r.Log.WithValues(
		"controller", "dynamicResourceRequest",
		"uid", r.UID,
		"name", req.Name,
		"namespace", req.Namespace,
	)
	baseLogger = withPromiseAndResourceRequest(baseLogger, r.PromiseIdentifier, req.Namespace, req.Name)

	rr := &unstructured.Unstructured{}
	rr.SetGroupVersionKind(*r.GVK)

	promise := &platformv1alpha1.Promise{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: r.PromiseIdentifier}, promise); err != nil {
		logging.Error(baseLogger, err, "failed to get promise")
		return ctrl.Result{}, err
	}

	if err := r.Client.Get(ctx, req.NamespacedName, rr); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		logging.Error(baseLogger, err, "failed to get resource request")
		return defaultRequeue, nil
	}

	baseLogger = baseLogger.WithValues(
		"generation", rr.GetGeneration(),
	)

	spanName := fmt.Sprintf("%s/DynamicResourceRequestReconcile", r.PromiseIdentifier)
	ctx, logger, traceCtx := setupReconcileTrace(ctx, "dynamic-resource-request-controller", spanName, rr, baseLogger)
	defer finishReconcileTrace(traceCtx, &retErr)()

	logging.Info(logger, "reconciliation started")
	defer logReconcileDuration(logger, time.Now(), &result, &retErr)()

	addDynamicResourceRequestSpanAttributes(traceCtx, promise, rr)

	if err := persistReconcileTrace(traceCtx, r.Client, logger); err != nil {
		logging.Error(logger, err, "failed to persist trace annotations")
		return ctrl.Result{}, err
	}

	if updated, err := r.updateV1Conditions(ctx, logger, promise, rr); updated || err != nil {
		if apierrors.IsConflict(err) {
			return fastRequeue, nil
		}
		return ctrl.Result{}, err
	}

	if paused, err := r.reconcileIfPaused(ctx, promise, rr, logger); paused || err != nil {
		return ctrl.Result{}, err
	}

	resourceLabels := getResourceLabels(rr)
	if resourceLabels[platformv1alpha1.PromiseNameLabel] != r.PromiseIdentifier {
		if err := r.setPromiseLabels(ctx, promise.GetName(), rr, resourceLabels, logger); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	opts := opts{client: r.Client, ctx: ctx, logger: logger}

	promiseRevisionUsed, bindingVersion, err := r.resolvePromiseRevisionForRR(ctx, rr, promise, baseLogger)
	if err != nil {
		return ctrl.Result{}, err
	}

	if !rr.GetDeletionTimestamp().IsZero() {
		logging.Info(logger, "deleting resource request")
		return r.deleteResources(opts, promise, promiseRevisionUsed.Spec.Version, rr)
	}

	// Clean up any stale dry-run Works when the dry-run label has been removed.
	if r.DryRunEnabled {
		if cleaned, err := r.cleanupStaleDryRunWorks(ctx, logger, rr, promise); err != nil {
			return ctrl.Result{}, err
		} else if cleaned {
			// Work deletion events will re-trigger reconciliation; nothing more to do here.
			return ctrl.Result{}, nil
		}
	}

	if r.promiseCannotFulfilResourceRequests(promise) {
		return r.ensurePromiseIsUnavailable(ctx, rr, logger)
	}

	if resourceutil.IsPromiseMarkedAsUnavailable(rr) {
		if err := r.ensurePromiseIsAvailable(ctx, rr, logger); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	if resourceutil.FinalizersAreMissing(rr, rrFinalizers(promise)) {
		err := addFinalizers(opts, rr, rrFinalizers(promise))
		if apierrors.IsConflict(err) {
			return fastRequeue, nil
		}
		return ctrl.Result{}, err
	}

	if rr.GetDeletionTimestamp().IsZero() {
		err := r.updateResourceBinding(ctx, logger, rr, promise)
		if err != nil {
			logging.Error(logger, err, "failed to update resource binding for resource request")
			return ctrl.Result{}, err
		}
	}

	if !promise.DeletionTimestamp.IsZero() {
		logging.Info(logger, "promise is being deleted; skipping configure workflow")
		return ctrl.Result{}, nil
	}

	logging.Info(logger, "resource contains configure workflow(s); reconciling workflows")
	completedCond := resourceutil.GetCondition(rr, resourceutil.ConfigureWorkflowCompletedCondition)
	reconciliationInterval, _ := promiseRevisionUsed.ReconciliationInterval(r.ReconciliationInterval)
	// The engine reruns a step only when its input changes; it clears run-from-start without acting on it.
	forcePipelineRun := !isWrittenAsV1(promise) &&
		promise.HasPipeline(platformv1alpha1.WorkflowTypeResource, platformv1alpha1.WorkflowActionConfigure) &&
		shouldForcePipelineRun(completedCond, reconciliationInterval, r.ReconcileAfterFailure) &&
		!isRunFromStart(rr)

	if restarted, err := r.restartOnReconciliationInterval(opts.ctx, logger, rr,
		completedCond, forcePipelineRun); restarted || err != nil {
		return ctrl.Result{}, err
	}

	if handled, err := r.reconcileUnpausedResourceRequest(ctx, logger, promise, rr); handled {
		return ctrl.Result{}, err
	}

	if isWrittenAsV1(promise) {
		return r.reconcileV1(ctx, logger, opts, promise, rr, bindingVersion, promiseRevisionUsed)
	}

	pipelineResources, err := promise.GenerateResourcePipelines(platformv1alpha1.WorkflowActionConfigure, rr, promiseRevisionUsed.Spec.Version, r.isDryRun(rr), logger)
	if err != nil {
		return ctrl.Result{}, err
	}

	r.removeUnversionedPipelineResources(ctx, logger, promise, rr, promiseRevisionUsed.Spec.Version)

	namespace, holdForMissingNamespace := r.resolveResourcePipelineNamespace(ctx, logger, promise, rr)
	if holdForMissingNamespace {
		return defaultRequeue, nil
	}

	jobOpts := workflow.NewOpts(
		ctx,
		r.Client,
		r.EventRecorder,
		logger,
		rr,
		pipelineResources,
		"resource",
		r.NumberOfJobsToKeep,
		namespace,
	)
	jobOpts.SetAPIReader(r.APIReader)

	if migrated, err := workflow.MigrateStatus(jobOpts); migrated || err != nil {
		return ctrl.Result{}, err
	}

	if updated, err := r.ensureConfigureWorkflowStatus(ctx, rr, pipelineResources, jobOpts); updated || err != nil {
		return ctrl.Result{}, err
	}

	if passiveRequeue, requeueResult, err := r.reconcileSuspendedWorkflow(ctx, logger, rr,
		pipelineResources); passiveRequeue || requeueResult != nil || err != nil {
		if requeueResult != nil {
			return *requeueResult, err
		}
		return ctrl.Result{}, err
	}

	// Nothing else clears these labels when there are no pipelines. Left in place, they would trigger an
	// unasked-for run once a pipeline is added, and the next Promise change would not update the request.
	if len(pipelineResources) == 0 && (isManualReconcile(rr) || isRunFromStart(rr)) {
		return ctrl.Result{}, r.removeRerunLabels(ctx, rr)
	}

	passiveRequeue, err := reconcileConfigure(jobOpts)
	if err != nil {
		return ctrl.Result{}, err
	}

	if passiveRequeue {
		if err := r.syncResourceBindingUpgradeStatusOnPassiveRequeue(ctx, logger, promise.GetName(), rr, promiseRevisionUsed); err != nil {
			return ctrl.Result{}, err
		}
		// A failed configure workflow settles here (ReconcileConfigure returns a passive
		// requeue) and never reaches reconcileAfterConfigure, so schedule the periodic
		// reconcile here to retry the run on the interval.
		if r.ReconcileAfterFailure && workflowCompletedWithFailure(resourceutil.GetCondition(rr, resourceutil.ConfigureWorkflowCompletedCondition)) {
			return r.nextReconciliation(logger, promise, rr, promiseRevisionUsed), nil
		}
		return ctrl.Result{}, nil
	}

	return r.reconcileAfterConfigure(ctx, logger, opts, rr, promise, bindingVersion, promiseRevisionUsed)
}

// removeUnversionedPipelineResources deletes resource pipeline RBAC and destination selectors
// ConfigMaps without a promise version label when the request is on a versioned promise, whose
// pipelines never use them. It runs on every reconcile, not only when a pipeline starts, so every
// namespace gets cleaned. It is best effort: a failure is retried on the next reconcile rather
// than blocking this one.
//
// TODO: remove soon, once users have upgraded to per-version pipeline RBAC.
func (r *DynamicResourceRequestController) removeUnversionedPipelineResources(
	ctx context.Context, logger logr.Logger, promise *platformv1alpha1.Promise, rr *unstructured.Unstructured, promiseVersion string,
) {
	if promiseVersion == "" || promiseVersion == platformv1alpha1.PlaceholderPromiseVersion {
		return
	}

	var pipelines []platformv1alpha1.PipelineJobResources
	for _, action := range []platformv1alpha1.Action{platformv1alpha1.WorkflowActionConfigure, platformv1alpha1.WorkflowActionDelete} {
		unversionedPipelines, err := promise.GenerateResourcePipelines(action, rr, "", r.isDryRun(rr), logger)
		if err != nil {
			logging.Warn(logger, "failed to generate unversionedPipelines pipelines; will retry on the next reconcile", "error", err)
			return
		}
		pipelines = append(pipelines, unversionedPipelines...)
	}

	if err := workflow.RemoveUnversionedPipelineRBAC(ctx, r.Client, logger, pipelines); err != nil {
		logging.Warn(logger, "failed to remove unversioned pipeline RBAC; will retry on the next reconcile", "error", err)
	}

	// Promise workflows run in kratix-platform-system, or in the Promise workflow namespace of the live promise.
	// The spec here is the pinned revision's, so kratix-platform-system is always kept as well.
	promiseWorkflowNamespaces := []string{platformv1alpha1.SystemNamespace, promise.PromiseWorkflowNamespace()}
	if err := workflow.RemoveUnversionedDestinationSelectors(ctx, r.Client, logger, pipelines, promiseWorkflowNamespaces...); err != nil {
		logging.Warn(logger, "failed to remove unversioned destination selectors; will retry on the next reconcile", "error", err)
	}
}

func (r *DynamicResourceRequestController) syncResourceBindingUpgradeStatusOnPassiveRequeue(ctx context.Context, logger logr.Logger, promiseName string, rr *unstructured.Unstructured, promiseRevisionUsed *platformv1alpha1.PromiseRevision) error {
	workflowCompleted := resourceutil.GetCondition(rr, resourceutil.ConfigureWorkflowCompletedCondition)
	attemptedVersion := promiseRevisionUsed.Spec.Version
	if workflowInProgress(workflowCompleted) {
		if err := r.syncResourceBindingUpgradeInProgressStatus(ctx, logger, promiseName, rr, attemptedVersion); err != nil {
			logging.Error(logger, err, "failed to update resource binding upgrade in-progress status")
			return err
		}
		return nil
	}

	if workflowCompletedWithFailure(workflowCompleted) {
		if err := r.syncResourceBindingUpgradeStatus(ctx, logger, promiseName, rr, attemptedVersion); err != nil {
			logging.Error(logger, err, "failed to update resource binding version status")
			return err
		}
		return nil
	}

	return nil
}

func (r *DynamicResourceRequestController) reconcileAfterConfigure(
	ctx context.Context,
	logger logr.Logger,
	opts opts,
	rr *unstructured.Unstructured,
	promise *platformv1alpha1.Promise,
	bindingVersion string,
	promiseRevisionUsed *platformv1alpha1.PromiseRevision,
) (ctrl.Result, error) {
	if rr.GetGeneration() != resourceutil.GetObservedGeneration(rr) {
		return ctrl.Result{}, updateObservedGeneration(rr, opts, logger)
	}

	// A v1 request always waits for its Works, as a manifests step writes one without a pipeline.
	if !isWrittenAsV1(promise) && !promise.HasPipeline(platformv1alpha1.WorkflowTypeResource, platformv1alpha1.WorkflowActionConfigure) {
		versionUpdated := r.updatePromiseVersionStatus(logger, rr, bindingVersion, promiseRevisionUsed)
		if err := r.syncNoPipelineBindingUpgradeStatus(ctx, logger, promise.GetName(), rr); err != nil {
			logging.Error(logger, err, "failed to update resource binding version status")
			return ctrl.Result{}, err
		}
		if versionUpdated {
			return ctrl.Result{}, r.Client.Status().Update(ctx, rr)
		}
		return r.nextReconciliation(logger, promise, rr, promiseRevisionUsed), nil
	}

	statusUpdated, err := r.ensureResourceStatus(ctx, logger, rr, promise, bindingVersion, promiseRevisionUsed)
	if err != nil {
		return ctrl.Result{}, err
	}
	if statusUpdated {
		return ctrl.Result{}, nil
	}

	if err := r.syncResourceBindingUpgradeStatus(ctx, logger, promise.GetName(), rr, promiseRevisionUsed.Spec.Version); err != nil {
		logging.Error(logger, err, "failed to update resource binding version status")
		return ctrl.Result{}, err
	}
	if err := syncResourceBindingHealth(ctx, r.Client, logger, promise.GetName(), rr); err != nil {
		if apierrors.IsConflict(err) {
			return fastRequeue, nil
		}
		logging.Error(logger, err, "failed to update resource binding health status")
		return ctrl.Result{}, err
	}

	workflowCompletedCondition := resourceutil.GetCondition(rr, resourceutil.ConfigureWorkflowCompletedCondition)
	if workflowsCompletedSuccessfully(workflowCompletedCondition) {
		if shouldUpdateLastSuccessfulConfigureWorkflowTime(workflowCompletedCondition, rr) {
			if err := updateLastSuccessfulConfigureWorkflowTime(workflowCompletedCondition, rr, opts); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, nil
		}
		return r.nextReconciliation(logger, promise, rr, promiseRevisionUsed), nil
	}

	if r.updatePromiseVersionStatus(logger, rr, bindingVersion, promiseRevisionUsed) {
		return ctrl.Result{}, r.Client.Status().Update(ctx, rr)
	}

	return ctrl.Result{}, nil
}

func (r *DynamicResourceRequestController) updateV1Conditions(
	ctx context.Context,
	logger logr.Logger,
	promise *platformv1alpha1.Promise,
	rr *unstructured.Unstructured,
) (bool, error) {
	if !rr.GetDeletionTimestamp().IsZero() {
		return false, nil
	}

	unscheduledWorks, err := r.listUnscheduledWorkNames(ctx, logger, promise, rr)
	if err != nil {
		return false, err
	}

	existingConditions := resourceutil.GetConditions(rr)
	ready, reconciling, stalled := kstatus.ConditionsForRequest(kstatus.RequestState{
		Generation:         rr.GetGeneration(),
		ObservedGeneration: resourceutil.GetObservedGeneration(rr),
		Conditions:         existingConditions,
		UnscheduledWorks:   unscheduledWorks,
	})
	if !kstatus.ConditionsChanged(existingConditions, ready, reconciling, stalled) {
		return false, nil
	}

	resourceutil.SetConditionKeepingTransitionTimeWhileStatusIsUnchanged(rr, ready)
	resourceutil.SetConditionKeepingTransitionTimeWhileStatusIsUnchanged(rr, reconciling)
	resourceutil.SetConditionKeepingTransitionTimeWhileStatusIsUnchanged(rr, stalled)
	logging.Debug(logger, "updating Ready, Reconciling and Stalled conditions",
		"ready", ready.Status, "reconciling", reconciling.Status, "stalled", stalled.Status)
	return true, r.Client.Status().Update(ctx, rr)
}

func (r *DynamicResourceRequestController) listUnscheduledWorkNames(
	ctx context.Context,
	logger logr.Logger,
	promise *platformv1alpha1.Promise,
	rr *unstructured.Unstructured,
) ([]string, error) {
	namespace, workLabels := resourceWorksNamespaceAndLabels(promise, rr, r.isDryRun(rr))

	var works platformv1alpha1.WorkList
	err := r.Client.List(ctx, &works, &client.ListOptions{
		Namespace:     namespace,
		LabelSelector: labels.SelectorFromSet(workLabels),
	})
	if err != nil {
		logging.Error(logger, err, "failed listing works", "namespace", namespace)
		return nil, err
	}

	var unscheduledWorkNames []string
	for _, work := range works.Items {
		if work.GetLabels()[platformv1alpha1.DryRunSummaryLabel] == "true" {
			continue
		}
		scheduleSucceeded := apiMeta.FindStatusCondition(work.Status.Conditions, platformv1alpha1.ScheduleSucceededConditionType)
		if scheduleSucceeded == nil {
			continue
		}
		if scheduleSucceeded.Status == metav1.ConditionFalse && scheduleSucceeded.Reason == "UnscheduledWorkloads" {
			unscheduledWorkNames = append(unscheduledWorkNames, work.Name)
		}
	}
	slices.Sort(unscheduledWorkNames)
	return unscheduledWorkNames, nil
}

// reconcileUnpausedResourceRequest forces a fresh run when a resource request has just been
// unpaused. It returns handled=true, with the error the caller should return, when the request
// was paused and has now been marked for reconciliation; handled=false means there was nothing
// to do and the caller should carry on.
func (r *DynamicResourceRequestController) reconcileUnpausedResourceRequest(
	ctx context.Context,
	logger logr.Logger,
	promise *platformv1alpha1.Promise,
	rr *unstructured.Unstructured,
) (handled bool, err error) {
	if !resourceutil.HasReconcilePausedCondition(rr) {
		return false, nil
	}

	logging.Info(logger, "Resource request unpaused; forcing reconciliation")
	if !isWrittenAsV1(promise) {
		if err := ensureWorkflowRunsFromStart(ctx, r.Client, rr); err != nil {
			return true, err
		}
	}
	resourceutil.MarkReconciledPending(rr, "Unpaused")
	return true, r.Client.Status().Update(ctx, rr)
}

// resolveResourcePipelineNamespace returns the namespace resource workflows run in.
// When a dedicated pipeline namespace is configured but does not yet exist, it records a
// Warning and returns hold=true so the caller requeues without creating the workflow in a
// missing namespace — those creates would fail every reconcile and bury the cause under
// repeated controller-runtime error logs. The Warning is the single, legible record of why
// the run is waiting; it proceeds once the namespace is created. Any non-NotFound read
// error falls through to the normal path, preserving the prior behaviour.
func (r *DynamicResourceRequestController) resolveResourcePipelineNamespace(
	ctx context.Context,
	logger logr.Logger,
	promise *platformv1alpha1.Promise,
	rr *unstructured.Unstructured,
) (namespace string, hold bool) {
	namespace = promise.ResourceWorkflowNamespaceFor(rr.GetNamespace(), r.isDryRun(rr))
	if !promise.ResourceWorkflowNamespaceSetFor(r.isDryRun(rr)) {
		return namespace, false
	}

	// Uncached read: a cached Get would start a cluster-wide Namespace informer
	// the controller has no RBAC to list or watch, which would stall reconciliation.
	if err := r.APIReader.Get(ctx, types.NamespacedName{Name: namespace}, &v1.Namespace{}); apierrors.IsNotFound(err) {
		logging.Warn(logger, "configured resource pipeline namespace does not exist; holding the run until it is created", "namespace", namespace)
		r.EventRecorder.Eventf(rr, nil, v1.EventTypeWarning, "PipelineNamespaceMissing", "PipelineNamespaceMissing",
			"resource pipeline namespace %q does not exist; create it so resource workflows can run", namespace)
		return namespace, true
	}

	return namespace, false
}

func (r *DynamicResourceRequestController) reconcileIfPaused(
	ctx context.Context,
	promise *platformv1alpha1.Promise,
	rr *unstructured.Unstructured,
	logger logr.Logger,
) (bool, error) {
	if v, ok := promise.Labels[resourceutil.PauseReconciliationLabel]; ok && v == "true" {
		msg := fmt.Sprintf("'%s' label set to 'true' for promise; pausing reconciliation for this resource request",
			resourceutil.PauseReconciliationLabel)
		logging.Info(logger, msg)
		return true, r.setPausedReconciliationStatusConditions(ctx, rr, msg)
	}

	if v, ok := rr.GetLabels()[resourceutil.PauseReconciliationLabel]; ok && v == "true" {
		msg := fmt.Sprintf("'%s' label set to 'true' for this resource request; pausing reconciliation",
			resourceutil.PauseReconciliationLabel)
		logging.Info(logger, msg)
		return true, r.setPausedReconciliationStatusConditions(ctx, rr, msg)
	}

	// Running a dry-run request live would change real Destinations, so it waits for the flag.
	if !r.DryRunEnabled && rr.GetLabels()[platformv1alpha1.DryRunLabel] == "true" {
		msg := "the dryRun feature flag is off; enable it to reconcile or delete this dry-run request"
		logging.Info(logger, msg)
		return true, r.setPausedReconciliationStatusConditions(ctx, rr, msg)
	}

	return false, nil
}

func (r *DynamicResourceRequestController) resolvePromiseRevisionForRR(
	ctx context.Context,
	rr *unstructured.Unstructured,
	promise *platformv1alpha1.Promise,
	baseLogger logr.Logger,
) (*platformv1alpha1.PromiseRevision, string, error) {
	var (
		promiseRevisionUsed *platformv1alpha1.PromiseRevision
		binding             *platformv1alpha1.ResourceBinding
		err                 error
	)
	if !rr.GetDeletionTimestamp().IsZero() {
		promiseRevisionUsed, binding, err = getPromiseRevisionForDelete(ctx, rr, baseLogger, r, promise)
	} else {
		promiseRevisionUsed, binding, err = getPromiseRevisionForReconcile(ctx, rr, baseLogger, r, promise)
	}
	if err != nil {
		return nil, "", err
	}

	promise.Spec = promiseRevisionUsed.Spec.PromiseSpec
	logging.Debug(baseLogger,
		"Found PromiseRevision from ResourceRequest", "revision name", promiseRevisionUsed.Name)

	return promiseRevisionUsed, binding.Spec.Version, nil
}

func (r *DynamicResourceRequestController) ensureResourceStatus(
	ctx context.Context,
	logger logr.Logger,
	rr *unstructured.Unstructured,
	promise *platformv1alpha1.Promise,
	bindingVersion string,
	promiseRevisionUsed *platformv1alpha1.PromiseRevision,
) (bool, error) {
	worksNamespace, workLabels := resourceWorksNamespaceAndLabels(promise, rr, r.isDryRun(rr))

	statusUpdate, err := r.generateResourceStatus(ctx, logger, promise, rr, worksNamespace, workLabels, bindingVersion, promiseRevisionUsed)
	if err != nil {
		return false, err
	}

	// Skip summary generation for ephemeral RRs owned by a DryRun object — DryRunReconciler handles those.
	if r.isDryRun(rr) && rr.GetLabels()[platformv1alpha1.DryRunOwnerLabel] == "" {
		worksSucceeded := resourceutil.GetCondition(rr, resourceutil.WorksSucceededCondition)
		if worksSucceeded != nil && worksSucceeded.Status == metav1.ConditionTrue {
			if err := r.ensureDryRunSummary(ctx, logger, rr, promise); err != nil {
				return false, err
			}
		}
	}

	if statusUpdate {
		return true, r.Client.Status().Update(ctx, rr)
	}
	return false, nil
}

// syncNoPipelineBindingUpgradeStatus marks the binding as UpgradeSucceeded=True for promises that
// have no configure pipeline. Without a pipeline there is nothing to run, so the upgrade succeeds
// immediately once the version on the RR has been updated.
func (r *DynamicResourceRequestController) syncNoPipelineBindingUpgradeStatus(ctx context.Context, logger logr.Logger, promiseName string, rr *unstructured.Unstructured) error {
	resourceBinding, err := r.getResourceBindingForRR(ctx, promiseName, rr)
	if err != nil {
		if errors.Is(err, errResourceBindingNotFound) {
			return nil
		}
		return fmt.Errorf("failed to get resourceBinding: %w", err)
	}

	appliedVersion := resourceutil.GetStatus(rr, resourcePromiseVersionStatus)
	return r.applyResourceBindingUpgradeStatus(ctx, logger, resourceBinding, metav1.Condition{
		Status:  metav1.ConditionTrue,
		Reason:  platformv1alpha1.UpgradeCompleteReason,
		Message: fmt.Sprintf("Resource is at version %s", appliedVersion),
	}, appliedVersion, "")
}

func (r *DynamicResourceRequestController) syncResourceBindingUpgradeStatus(ctx context.Context, logger logr.Logger, promiseName string, rr *unstructured.Unstructured, attemptedVersion string) error {
	resourceBinding, err := r.getResourceBindingForRR(ctx, promiseName, rr)
	if err != nil {
		return fmt.Errorf("failed to get resourceBinding: %w", err)
	}

	workflowCompleted := resourceutil.GetCondition(rr, resourceutil.ConfigureWorkflowCompletedCondition)
	appliedVersion := resourceutil.GetStatus(rr, resourcePromiseVersionStatus)

	var upgradeCondition metav1.Condition
	switch {
	case workflowsCompletedSuccessfully(workflowCompleted):
		upgradeCondition = metav1.Condition{
			Status:  metav1.ConditionTrue,
			Reason:  platformv1alpha1.UpgradeCompleteReason,
			Message: fmt.Sprintf("Resource is at version %s", appliedVersion),
		}
	case workflowCompletedWithFailure(workflowCompleted):
		upgradeCondition = metav1.Condition{
			Status:  metav1.ConditionFalse,
			Reason:  platformv1alpha1.UpgradeFailedReason,
			Message: workflowCompleted.Message,
		}
	default:
		return nil
	}

	return r.applyResourceBindingUpgradeStatus(ctx, logger, resourceBinding, upgradeCondition, appliedVersion, attemptedVersion)
}

func (r *DynamicResourceRequestController) syncResourceBindingUpgradeInProgressStatus(ctx context.Context, logger logr.Logger, promiseName string, rr *unstructured.Unstructured, attemptedVersion string) error {
	if attemptedVersion == "" || attemptedVersion == platformv1alpha1.PlaceholderPromiseVersion {
		return nil
	}

	resourceBinding, err := r.getResourceBindingForRR(ctx, promiseName, rr)
	if err != nil {
		return fmt.Errorf("failed to get resourceBinding: %w", err)
	}

	if !shouldMarkResourceBindingUpgradeInProgress(resourceBinding, attemptedVersion) {
		return nil
	}

	return r.applyResourceBindingUpgradeStatus(ctx, logger, resourceBinding, metav1.Condition{
		Status:  metav1.ConditionUnknown,
		Reason:  platformv1alpha1.UpgradeInProgressReason,
		Message: fmt.Sprintf("Upgrade to version %s is in progress", attemptedVersion),
	}, attemptedVersion, attemptedVersion)
}

func shouldMarkResourceBindingUpgradeInProgress(resourceBinding *platformv1alpha1.ResourceBinding, attemptedVersion string) bool {
	if resourceBinding.Status.FailedVersion != "" {
		return true
	}

	existing := apiMeta.FindStatusCondition(resourceBinding.Status.Conditions, platformv1alpha1.UpgradeSucceededCondition)
	if existing != nil && existing.Status == metav1.ConditionFalse {
		return true
	}

	return resourceBinding.Status.LastAppliedVersion != "" &&
		resourceBinding.Status.LastAppliedVersion != attemptedVersion
}

func (r *DynamicResourceRequestController) getResourceBindingForRR(ctx context.Context, promiseName string, rr *unstructured.Unstructured) (*platformv1alpha1.ResourceBinding, error) {
	return findResourceBinding(ctx, r.Client, rr.GetNamespace(), rr.GetName(), promiseName)
}

func (r *DynamicResourceRequestController) applyResourceBindingUpgradeStatus(
	ctx context.Context,
	logger logr.Logger,
	resourceBinding *platformv1alpha1.ResourceBinding,
	upgradeCondition metav1.Condition,
	appliedVersion, attemptedVersion string,
) error {
	needsVersionUpdate := upgradeCondition.Status == metav1.ConditionTrue && resourceBinding.Status.LastAppliedVersion != appliedVersion
	needsFailedVersionUpdate := upgradeCondition.Status == metav1.ConditionFalse && resourceBinding.Status.FailedVersion != attemptedVersion
	needsFailedVersionClear := upgradeCondition.Status != metav1.ConditionFalse && resourceBinding.Status.FailedVersion != ""

	existing := apiMeta.FindStatusCondition(resourceBinding.Status.Conditions, platformv1alpha1.UpgradeSucceededCondition)
	recordCondition := shouldRecordUpgradeSucceededCondition(
		existing,
		upgradeCondition,
		resourceBinding.Status.LastAppliedVersion,
		appliedVersion,
		resourceBinding.Status.FailedVersion,
	)
	conditionChanged := existing == nil ||
		string(existing.Status) != string(upgradeCondition.Status) ||
		existing.Reason != upgradeCondition.Reason ||
		existing.Message != upgradeCondition.Message
	needsConditionUpdate := recordCondition && conditionChanged

	if !needsVersionUpdate && !needsFailedVersionUpdate && !needsFailedVersionClear && !needsConditionUpdate {
		return nil
	}

	if needsVersionUpdate {
		logging.Info(logger, "updating resource binding Status.LastAppliedVersion", "oldVersion", resourceBinding.Status.LastAppliedVersion, "newVersion", appliedVersion)
		resourceBinding.Status.LastAppliedVersion = appliedVersion
	}
	if needsFailedVersionUpdate {
		resourceBinding.Status.FailedVersion = attemptedVersion
	}
	if needsFailedVersionClear {
		resourceBinding.Status.FailedVersion = ""
	}

	if recordCondition {
		apiMeta.SetStatusCondition(&resourceBinding.Status.Conditions, metav1.Condition{
			Type:               platformv1alpha1.UpgradeSucceededCondition,
			Status:             upgradeCondition.Status,
			Reason:             upgradeCondition.Reason,
			Message:            upgradeCondition.Message,
			LastTransitionTime: metav1.Now(),
		})
	}

	if err := r.Client.Status().Update(ctx, resourceBinding); err != nil {
		return fmt.Errorf("failed to update resource binding status: %w", err)
	}
	return nil
}

// shouldRecordUpgradeSucceededCondition reports whether UpgradeSucceeded should be written.
// UpgradeSucceeded=True is only recorded when an upgrade was attempted; fresh deployments
// update LastAppliedVersion without setting the condition. Failures are always recorded.
func shouldRecordUpgradeSucceededCondition(
	existing *metav1.Condition,
	desired metav1.Condition,
	lastAppliedVersion, appliedVersion, failedVersion string,
) bool {
	if desired.Status == metav1.ConditionFalse {
		return true
	}

	if failedVersion != "" {
		return true
	}
	if existing != nil && existing.Reason == platformv1alpha1.UpgradeInProgressReason {
		return true
	}
	if existing != nil && existing.Status == metav1.ConditionFalse {
		return true
	}
	if lastAppliedVersion != "" && lastAppliedVersion != appliedVersion {
		return true
	}
	return false
}

func (r *DynamicResourceRequestController) updateResourceBinding(ctx context.Context, logger logr.Logger, rr *unstructured.Unstructured, promise *platformv1alpha1.Promise) error {
	// Adopt whatever Binding already identifies this resource rather than assuming the name
	// Kratix would have chosen: a Binding may have been created ahead of the resource
	// request to pin it to a specific version.
	resourceBinding, err := r.fetchResourceBinding(ctx, rr, promise)
	if err != nil && !errors.Is(err, errResourceBindingNotFound) {
		return err
	}
	if resourceBinding == nil {
		resourceBinding = &platformv1alpha1.ResourceBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:      objectutil.GenerateDeterministicObjectName(fmt.Sprintf("%s-%s", rr.GetName(), promise.GetName())),
				Namespace: rr.GetNamespace(),
			},
		}
	}

	op, err := controllerutil.CreateOrUpdate(ctx, r.Client, resourceBinding, func() error {
		// Exclude one-shot trigger labels — propagating them would cause the
		// ResourceBinding controller to re-trigger reconciliation in an infinite loop.
		mergedLabels := rr.GetLabels()
		delete(mergedLabels, resourceutil.ManualReconciliationLabel)
		delete(mergedLabels, resourceutil.WorkflowRunFromStartLabel)
		if mergedLabels == nil {
			mergedLabels = make(map[string]string)
		}
		maps.Copy(mergedLabels, resourceBindingLabels(rr, promise))
		// If a binding is in the middle of an upgrade where the manual label is used, preserve it.
		if resourceBinding.GetLabels()[resourceutil.ManualReconciliationLabel] == "true" {
			mergedLabels[resourceutil.ManualReconciliationLabel] = "true"
		}

		resourceBinding.SetLabels(mergedLabels)
		if resourceBinding.Spec.Version == "" {
			// if the resource binding got deleted, when we recreate the resource binding we infer what the resource binding
			// version used to be from the resource request `status.resourceBindingVersion`
			version, err := r.determineResourceBindingVersion(ctx, rr, promise)
			if err != nil {
				return err
			}
			resourceBinding.Spec.Version = version
		}

		resourceBinding.Spec.PromiseRef = platformv1alpha1.PromiseRef{Name: promise.GetName()}
		resourceBinding.Spec.ResourceRef = platformv1alpha1.ResourceRef{
			Name:      rr.GetName(),
			Namespace: rr.GetNamespace(),
		}

		return nil
	})
	if err != nil {
		return err
	}

	logging.Debug(logger, "ResourceBinding reconciled for Resource",
		"resourceBindingName", resourceBinding.GetName(),
		"operation", op,
		"promiseName", resourceBinding.Spec.PromiseRef.Name,
		"promiseVersion", resourceBinding.Spec.Version,
		"resourceName", resourceBinding.Spec.ResourceRef.Name,
		"resourceNamespace", resourceBinding.Spec.ResourceRef.Namespace,
	)

	if op == controllerutil.OperationResultCreated {
		// A recreated binding starts with an empty status. Restore lastAppliedVersion from the
		// version the resource was last reconciled with, so a failing upgrade cannot leave the
		// binding without a record of the applied revision.
		appliedVersion := resourceutil.GetStatus(rr, resourcePromiseVersionStatus)
		if appliedVersion != "" && appliedVersion != platformv1alpha1.PlaceholderPromiseVersion && resourceBinding.Status.LastAppliedVersion == "" {
			resourceBinding.Status.LastAppliedVersion = appliedVersion
			if err := r.Client.Status().Update(ctx, resourceBinding); err != nil {
				return fmt.Errorf("failed to restore resource binding status.lastAppliedVersion: %w", err)
			}
		}
	}

	if op == "created" {
		r.EventRecorder.Eventf(rr, nil, v1.EventTypeNormal, "BindingCreated", "BindingCreated", "%s", fmt.Sprintf("Binding %s created for promise %s version %s",
			resourceBinding.GetName(),
			promise.GetName(),
			resourceBinding.Spec.Version))
	}

	return nil
}

func (r *DynamicResourceRequestController) determineResourceBindingVersion(ctx context.Context, rr *unstructured.Unstructured, promise *platformv1alpha1.Promise) (string, error) {
	// if the resource binding got deleted, when we recreate the resource binding we infer what the resource binding
	// version used to be from the resource request `status.resourceBindingVersion`
	if existingVersion := resourceutil.GetStatus(rr, resourceBindingVersionStatus); existingVersion != "" {
		return existingVersion, nil
	}
	if r.ResourceBindingPinned {
		revision, err := latestRevision(ctx, r.Client, promise)
		if err != nil {
			return "", err
		}
		return revision.Spec.Version, nil
	}
	return LatestVersion, nil
}

func (r *DynamicResourceRequestController) ensureConfigureWorkflowStatus(
	ctx context.Context,
	rr *unstructured.Unstructured,
	pipelineResources []platformv1alpha1.PipelineJobResources,
	jobOpts workflow.Opts,
) (updated bool, err error) {
	statusChanged := removeWorkflowCounters(rr)

	// A running Job's status-writer looks its pipeline up by name, so never replace the
	// status underneath it; the workflow reconciler resets it once that Job has finished.
	jobRunning, err := workflow.AnyJobRunning(jobOpts)
	if err != nil {
		return false, err
	}
	if !jobRunning {
		workflowStatusChanged, err := ensureRRKratixWorkflowStatusIsSetup(rr, pipelineResources)
		if err != nil {
			return false, err
		}
		if workflowStatusChanged {
			statusChanged = true
		}
	}

	if statusChanged {
		return true, r.Client.Status().Update(ctx, rr)
	}

	return false, nil
}

func (r *DynamicResourceRequestController) reconcileSuspendedWorkflow(
	ctx context.Context,
	logger logr.Logger,
	rr *unstructured.Unstructured,
	pipelineResources []platformv1alpha1.PipelineJobResources,
) (shouldRequeue bool, result *ctrl.Result, err error) {
	if notWorkflowSuspended(rr) {
		return false, nil, nil
	}

	workflowKey := "configure"
	if !rr.GetDeletionTimestamp().IsZero() {
		workflowKey = "delete"
	}
	suspendedGeneration, _, _ := unstructured.NestedInt64(rr.Object, "status", "kratix", "workflows", workflowKey, "suspendedGeneration")

	// suspended label with no delete pipeline status means suspend comes from the configure workflow
	_, deleteWorkflowStarted, _ := unstructured.NestedSlice(rr.Object, "status", "kratix", "workflows", "delete", "pipelines")
	if workflowKey == "delete" && !deleteWorkflowStarted {
		logging.Info(logger, "resource request is being deleted while its configure workflow is suspended; "+
			"removing the workflow-suspended label so we can proceed with delete")
		resourceLabels := rr.GetLabels()
		delete(resourceLabels, platformv1alpha1.WorkflowSuspendedLabel)
		rr.SetLabels(resourceLabels)
		return true, nil, r.Client.Update(ctx, rr)
	}

	resourceSpecChanged := suspendedGeneration != 0 &&
		rr.GetGeneration() > suspendedGeneration

	if isManualReconcile(rr) || resourceSpecChanged {
		if resourceSpecChanged {
			logging.Info(logger, "Resource request spec changed while suspended; forcing reconciliation",
				"generation", rr.GetGeneration(), "observedGeneration", resourceutil.GetObservedGeneration(rr))
		}
		resourceLabels := rr.GetLabels()
		if resourceLabels == nil {
			resourceLabels = map[string]string{}
		}
		resourceLabels[resourceutil.WorkflowRunFromStartLabel] = "true"
		delete(resourceLabels, platformv1alpha1.WorkflowSuspendedLabel)
		rr.SetLabels(resourceLabels)
		if err := r.Client.Update(ctx, rr); err != nil {
			return true, nil, err
		}
		updatedRR := &unstructured.Unstructured{}
		updatedRR.SetGroupVersionKind(*r.GVK)
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(rr), updatedRR); err != nil {
			return true, nil, err
		}
		if err := resourceutil.ResetPipelineStatusToPending(updatedRR, pipelineResources, workflowKey); err != nil {
			return true, nil, err
		}
		return true, nil, r.Client.Status().Update(ctx, updatedRR)
	}

	msg := fmt.Sprintf("'%s' label set to 'true' for resource request; skipping reconciliation", platformv1alpha1.WorkflowSuspendedLabel)
	logging.Info(logger, msg)

	nextRetryAtTime, err := nextRetryAtForResource(rr)
	if err != nil {
		return true, nil, err
	}

	if !nextRetryAtTime.IsZero() {
		if nextRetryAtTime.Before(time.Now()) {
			logging.Info(logger, "the recorded NextRetryAt time has been reached, "+
				"removing the workflow-suspended label", "nextRetryAtTime", nextRetryAtTime)
			resourceLabels := rr.GetLabels()
			delete(resourceLabels, platformv1alpha1.WorkflowSuspendedLabel)
			rr.SetLabels(resourceLabels)
			return true, nil, r.Client.Update(ctx, rr)
		}
		requeueAfterDuration := time.Until(nextRetryAtTime)
		result = &ctrl.Result{RequeueAfter: requeueAfterDuration}
		logging.Info(logger, "scheduling next reconciliation",
			"nextRetryAt", nextRetryAtTime, "requeueAfter", requeueAfterDuration)
	}

	return true, result, r.setWorkflowSuspendedStatusCondition(ctx, rr, msg)
}

func (r *DynamicResourceRequestController) generateResourceStatus(ctx context.Context, logger logr.Logger, promise *platformv1alpha1.Promise,
	rr *unstructured.Unstructured, worksNamespace string, workLabels map[string]string, bindingVersion string,
	promiseRevision *platformv1alpha1.PromiseRevision,
) (bool, error) {
	works, err := r.getWorksStatus(ctx, logger, worksNamespace, workLabels)
	if err != nil {
		return false, err
	}
	var deliveries []resourceutil.DeliveryEntry
	if len(works.failed) > 0 || len(works.pending) > 0 || len(works.misplaced) > 0 {
		deliveries = resourceutil.DeliveryEntries(works.items)
	}
	writeFailed := resourceutil.AnyWorkWriteFailed(works.items)
	worksSucceededUpdate := r.updateWorksSucceededCondition(rr, works, deliveries)
	reconciledUpdate := r.updateReconciledCondition(rr, deliveries, writeFailed)
	promiseVersionUpdate := r.updatePromiseVersionStatus(logger, rr, bindingVersion, promiseRevision)
	healthUpdate, err := r.updateExpectedHealth(ctx, logger, promise, rr)
	if err != nil {
		return false, err
	}

	return worksSucceededUpdate || reconciledUpdate || promiseVersionUpdate || healthUpdate, nil
}

func (r *DynamicResourceRequestController) updateExpectedHealth(
	ctx context.Context, logger logr.Logger, promise *platformv1alpha1.Promise, rr *unstructured.Unstructured,
) (bool, error) {
	if version, _, _ := unstructured.NestedString(rr.Object, "status", "healthStatus", "expectedPromiseVersion"); version == "" {
		return false, nil
	}
	records, err := resourceHealthRecords(ctx, r.Client, r.PromiseIdentifier, rr.GetName(), rr.GetNamespace())
	if err != nil {
		return false, err
	}
	return reconcileExpectedHealth(ctx, r.Client, logger, promise, rr, records)
}

func (r *DynamicResourceRequestController) updateWorksSucceededCondition(rr *unstructured.Unstructured, works worksStatus, deliveries []resourceutil.DeliveryEntry) bool {
	previous := resourceutil.GetCondition(rr, resourceutil.WorksSucceededCondition)
	switch {
	case len(works.failed) > 0:
		if !resourceutil.MarkResourceRequestAsWorksFailed(rr, works.failed, deliveries) {
			return false
		}
		message := fmt.Sprintf("Some works associated with this resource failed: [%s]", strings.Join(works.failed, ","))
		if worksEventChanged(previous, "WorksFailing", message) {
			r.EventRecorder.Eventf(rr, nil, v1.EventTypeWarning, "WorksFailing", "WorksFailing", "%s", message)
		}
	case len(works.pending) > 0:
		return resourceutil.MarkResourceRequestAsWorksPending(rr, works.pending, deliveries)
	case len(works.misplaced) > 0:
		if !resourceutil.MarkResourceRequestAsWorksMisplaced(rr, works.misplaced, deliveries) {
			return false
		}
		message := fmt.Sprintf("Some works associated with this resource are misplaced: [%s]", strings.Join(works.misplaced, ","))
		if worksEventChanged(previous, "WorksMisplaced", message) {
			r.EventRecorder.Eventf(rr, nil, v1.EventTypeWarning, "WorksMisplaced", "WorksMisplaced", "%s", message)
		}
	default:
		if !resourceutil.MarkResourceRequestAsWorksSucceeded(rr) {
			return false
		}
		r.EventRecorder.Eventf(rr, nil, v1.EventTypeNormal, "WorksSucceeded", "WorksSucceeded", "%s", "All works associated with this resource are ready")
	}
	return true
}

// worksEventChanged ignores the delivery text appended after the Work names
func worksEventChanged(previous *metav1.Condition, reason, message string) bool {
	return previous == nil || string(previous.Reason) != reason || !strings.HasPrefix(previous.Message, message)
}

// isDryRun reports whether this resource request is a dry run. Always false
// while the dry-run feature flag is off, so the label alone cannot activate
// the dry-run paths.
func (r *DynamicResourceRequestController) isDryRun(rr *unstructured.Unstructured) bool {
	return r.DryRunEnabled && rr.GetLabels()[platformv1alpha1.DryRunLabel] == "true"
}

// cleanupStaleDryRunWorks deletes any Works labelled as dry-run when the RR
// no longer carries the dry-run label. Returns true if any Works were deleted.
func (r *DynamicResourceRequestController) cleanupStaleDryRunWorks(
	ctx context.Context,
	logger logr.Logger,
	rr *unstructured.Unstructured,
	promise *platformv1alpha1.Promise,
) (bool, error) {
	if r.isDryRun(rr) {
		return false, nil
	}

	// The leftover Works sit where the request wrote them while it was a dry run.
	workList := &platformv1alpha1.WorkList{}
	if err := r.Client.List(ctx, workList, requestWorksListOptions(promise, rr.GetName(), rr.GetNamespace(), true)); err != nil {
		return false, err
	}

	if len(workList.Items) == 0 {
		return false, nil
	}

	logging.Info(logger, "removing stale dry-run works", "count", len(workList.Items))
	for i := range workList.Items {
		if err := r.Client.Delete(ctx, &workList.Items[i]); err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	if err := r.updateManualReconcileToTrue(ctx, rr); err != nil {
		return false, err
	}
	return true, nil
}

// ensureDryRunSummary collects the kratix-diff.md from every pipeline's dry-run
// Work, merges them into a single document, and writes it to the dry-run
// Destination as kratix-dry-run-summary.md via a dedicated summary Work.
// The summary Work carries DryRunSummaryLabel so it is excluded from the
// WorksSucceeded tracking, avoiding any reconciliation loop.
func (r *DynamicResourceRequestController) ensureDryRunSummary(
	ctx context.Context,
	logger logr.Logger,
	rr *unstructured.Unstructured,
	promise *platformv1alpha1.Promise,
) error {
	workList := &platformv1alpha1.WorkList{}
	if err := r.Client.List(ctx, workList, requestWorksListOptions(promise, rr.GetName(), rr.GetNamespace(), true)); err != nil {
		return err
	}

	var sections []dryrun.Section
	for _, work := range workList.Items {
		if work.GetLabels()[platformv1alpha1.DryRunSummaryLabel] == "true" {
			continue
		}
		pipelineName := work.GetLabels()[platformv1alpha1.PipelineNameLabel]
		for _, group := range work.Spec.WorkloadGroups {
			for _, wl := range group.Workloads {
				if wl.Filepath == "kratix-diff.md" {
					content, err := compression.DecompressContent([]byte(wl.Content))
					if err != nil {
						return fmt.Errorf("decompressing diff for pipeline %s: %w", pipelineName, err)
					}
					sections = append(sections, dryrun.Section{Pipeline: pipelineName, Content: string(content)})
				}
			}
		}
	}

	if len(sections) == 0 {
		return nil
	}

	compressedContent, err := compression.CompressContent([]byte(dryrun.Summary(sections)))
	if err != nil {
		return fmt.Errorf("compressing dry-run summary: %w", err)
	}

	summaryWork := &platformv1alpha1.Work{
		ObjectMeta: metav1.ObjectMeta{
			Name:      objectutil.GenerateDeterministicObjectName(fmt.Sprintf("%s-%s-dry-run-summary", r.PromiseIdentifier, rr.GetName())),
			Namespace: namespaceOrSystem(rr.GetNamespace()),
		},
	}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, summaryWork, func() error {
		summaryWork.Labels = map[string]string{
			platformv1alpha1.PromiseNameLabel:   r.PromiseIdentifier,
			platformv1alpha1.ResourceNameLabel:  rr.GetName(),
			platformv1alpha1.WorkTypeLabel:      string(platformv1alpha1.WorkflowTypeResource),
			platformv1alpha1.DryRunLabel:        "true",
			platformv1alpha1.DryRunSummaryLabel: "true",
		}
		summaryWork.Spec = platformv1alpha1.WorkSpec{
			PromiseName:  r.PromiseIdentifier,
			ResourceName: rr.GetName(),
			WorkloadGroups: []platformv1alpha1.WorkloadGroup{{
				ID:        hash.ComputeHash("dry-run-summary"),
				Directory: platformv1alpha1.DefaultWorkloadGroupDirectory,
				Workloads: []platformv1alpha1.Workload{{
					Filepath: "kratix-dry-run-summary.md",
					Content:  string(compressedContent),
				}},
			}},
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("upserting dry-run summary work: %w", err)
	}
	logging.Info(logger, "dry-run summary written", "pipelines", len(sections))
	return nil
}

func (r *DynamicResourceRequestController) updateReconciledCondition(rr *unstructured.Unstructured, deliveries []resourceutil.DeliveryEntry, writeFailed bool) bool {
	worksSucceeded := resourceutil.GetCondition(rr, resourceutil.WorksSucceededCondition)
	workflowCompleted := resourceutil.GetCondition(rr, resourceutil.ConfigureWorkflowCompletedCondition)

	workflowRunning := workflowCompleted != nil && workflowCompleted.Status == metav1.ConditionFalse &&
		(workflowCompleted.Reason == resourceutil.PipelinesInProgressReason ||
			workflowCompleted.Reason == resourceutil.WaitingForPipelineOutputReason)
	workflowFailed := workflowCompleted != nil && workflowCompleted.Status == metav1.ConditionFalse && !workflowRunning
	workflowDone := workflowCompleted != nil && workflowCompleted.Status == metav1.ConditionTrue

	worksPending := worksSucceeded != nil && worksSucceeded.Status == metav1.ConditionUnknown
	worksFailed := worksSucceeded != nil && worksSucceeded.Status == metav1.ConditionFalse
	worksReady := worksSucceeded != nil && worksSucceeded.Status == metav1.ConditionTrue

	waitingForPipelineOutput := workflowCompleted != nil && workflowCompleted.Status == metav1.ConditionFalse &&
		workflowCompleted.Reason == resourceutil.WaitingForPipelineOutputReason

	switch {
	case waitingForPipelineOutput:
		return resourceutil.MarkReconciledPending(rr, "WorksPending")
	case workflowRunning:
		return resourceutil.MarkReconciledPending(rr, "WorkflowPending")
	case workflowFailed:
		return resourceutil.MarkReconciledFailing(rr, resourceutil.ConfigureWorkflowCompletedFailedReason)
	case worksPending:
		return resourceutil.MarkReconciledWorksPending(rr, deliveries)
	case worksFailed:
		return resourceutil.MarkReconciledWorksFailing(rr, deliveries, writeFailed)
	case workflowDone && worksReady:
		return r.markReconciledSucceeded(rr)
	}
	return false
}

// markReconciledSucceeded sets Reconciled to True, using the dry-run reason when the
// request is a dry run so a preview is never reported as a real reconciliation. It
// returns whether the condition changed.
func (r *DynamicResourceRequestController) markReconciledSucceeded(rr *unstructured.Unstructured) bool {
	var updated bool
	if r.isDryRun(rr) {
		updated = resourceutil.MarkReconciledAsDryRun(rr)
	} else {
		updated = resourceutil.MarkReconciledTrue(rr)
	}
	if !updated {
		return false
	}
	r.EventRecorder.Eventf(rr, nil, v1.EventTypeNormal, "ReconcileSucceeded", "ReconcileSucceeded", "%s", "Successfully reconciled")
	return true
}

func (r *DynamicResourceRequestController) updatePromiseVersionStatus(logger logr.Logger, rr *unstructured.Unstructured, bindingVersion string, promiseRevision *platformv1alpha1.PromiseRevision) bool {
	logging.Trace(logger, "Checking if we need to update the promise version in the status")

	versionUpdated := false
	currentVersion := resourceutil.GetStatus(rr, resourcePromiseVersionStatus)
	if currentVersion != promiseRevision.Spec.Version {
		resourceutil.SetStatus(rr, logger, resourcePromiseVersionStatus, promiseRevision.Spec.Version)
		r.EventRecorder.Eventf(rr, nil, v1.EventTypeNormal, "ReconcileSucceeded", "ReconcileSucceeded", "Resource request reconciled with promise %s version %s",
			promiseRevision.Spec.PromiseRef.Name,
			promiseRevision.Spec.Version)
		versionUpdated = true
	}

	currentBindingVersion := resourceutil.GetStatus(rr, resourceBindingVersionStatus)
	if currentBindingVersion != bindingVersion {
		resourceutil.SetStatus(rr, logger, resourceBindingVersionStatus, bindingVersion)
		r.EventRecorder.Eventf(rr, nil, v1.EventTypeNormal, "ResourceBindingVersionUpdated", "ResourceBindingVersionUpdated", "Resource binding version updated to %s", bindingVersion)
		versionUpdated = true
	}

	return versionUpdated
}

func (r *DynamicResourceRequestController) setPausedReconciliationStatusConditions(ctx context.Context, rr *unstructured.Unstructured, eventMsg string) error {
	reconciled := resourceutil.GetCondition(rr, resourceutil.ReconciledCondition)
	if reconciled == nil || reconciled.Status != "Unknown" || reconciled.Message != "Paused" {
		resourceutil.MarkReconciledPaused(rr)
		r.EventRecorder.Eventf(rr, nil, v1.EventTypeWarning, resourceutil.PausedReconciliationReason, resourceutil.PausedReconciliationReason, "%s", eventMsg)
		return r.Client.Status().Update(ctx, rr)
	}
	return nil
}

func (r *DynamicResourceRequestController) setWorkflowSuspendedStatusCondition(ctx context.Context, rr *unstructured.Unstructured, eventMsg string) error {
	reconciled := resourceutil.GetCondition(rr, resourceutil.ReconciledCondition)
	if reconciled == nil ||
		reconciled.Status != metav1.ConditionUnknown ||
		reconciled.Reason != resourceutil.WorkflowSuspendedReason ||
		reconciled.Message != "Suspended" {
		resourceutil.MarkReconciledSuspended(rr)
		r.EventRecorder.Eventf(rr, nil, v1.EventTypeWarning, resourceutil.WorkflowSuspendedReason, resourceutil.WorkflowSuspendedReason, "%s", eventMsg)
		return r.Client.Status().Update(ctx, rr)
	}
	return nil
}

func (r *DynamicResourceRequestController) setDeleteWorkflowSuspendedCondition(ctx context.Context, logger logr.Logger, rr *unstructured.Unstructured) error {
	deleteCompleted := resourceutil.GetCondition(rr, resourceutil.DeleteWorkflowCompletedCondition)
	if deleteCompleted == nil ||
		deleteCompleted.Status != metav1.ConditionFalse ||
		deleteCompleted.Reason != resourceutil.DeleteWorkflowSuspendedReason {
		resourceutil.MarkDeleteWorkflowSuspended(logger, rr)
		return r.Client.Status().Update(ctx, rr)
	}
	return nil
}

type worksStatus struct {
	items                      []platformv1alpha1.Work
	failed, misplaced, pending []string
}

func (r *DynamicResourceRequestController) getWorksStatus(ctx context.Context, logger logr.Logger, namespace string, workLabels map[string]string) (worksStatus, error) {
	workSelectorLabel := labels.FormatLabels(workLabels)
	selector, err := labels.Parse(workSelectorLabel)
	if err != nil {
		logging.Debug(logger, "failed parsing works selector label", "labels", workSelectorLabel)
		return worksStatus{}, err
	}

	var works platformv1alpha1.WorkList
	err = r.Client.List(ctx, &works, &client.ListOptions{
		Namespace:     namespace,
		LabelSelector: selector,
	})
	if err != nil {
		logging.Error(logger, err, "failed listing works", "namespace", namespace, "labelSelector", workSelectorLabel)
		return worksStatus{}, err
	}

	slices.SortFunc(works.Items, func(a, b platformv1alpha1.Work) int { return strings.Compare(a.Name, b.Name) })
	var status worksStatus
	for _, work := range works.Items {
		if work.GetLabels()[platformv1alpha1.DryRunSummaryLabel] == "true" {
			continue
		}
		status.items = append(status.items, work)
		readyCond := apiMeta.FindStatusCondition(work.Status.Conditions, "Ready")
		message := "Pending"
		if readyCond != nil && readyCond.Message != "" {
			message = readyCond.Message
		}
		switch message {
		case "Failing":
			status.failed = append(status.failed, work.Name)
		case "Misplaced":
			status.misplaced = append(status.misplaced, work.Name)
		case "Pending":
			status.pending = append(status.pending, work.Name)
		}
	}
	return status, nil
}

// The resource request status schema preserves unknown fields, so the workflow
// counters written by older versions of Kratix stay until they are removed here.
func removeWorkflowCounters(rr *unstructured.Unstructured) bool {
	removed := false
	for _, counter := range []string{"workflows", "workflowsSucceeded", "workflowsFailed"} {
		if _, found, _ := unstructured.NestedFieldNoCopy(rr.Object, "status", counter); found {
			unstructured.RemoveNestedField(rr.Object, "status", counter)
			removed = true
		}
	}
	return removed
}

func ensureRRKratixWorkflowStatusIsSetup(rr *unstructured.Unstructured, pipelines []platformv1alpha1.PipelineJobResources) (bool, error) {
	existingPipelines, found, err := unstructured.NestedSlice(rr.Object, "status", "kratix", "workflows", "configure", "pipelines")
	if err != nil {
		return false, err
	}

	if !found || len(existingPipelines) != len(pipelines) {
		return true, resourceutil.ResetPipelineStatusToPending(rr, pipelines, "configure")
	}

	for i, pipeline := range pipelines {
		pipelineStatus, ok := existingPipelines[i].(map[string]any)
		if !ok || pipelineStatus["name"] != pipeline.Name {
			return true, resourceutil.ResetPipelineStatusToPending(rr, pipelines, "configure")
		}
	}

	return false, nil
}

func (r *DynamicResourceRequestController) deleteResources(o opts, promise *platformv1alpha1.Promise, promiseVersion string, resourceRequest *unstructured.Unstructured) (ctrl.Result, error) {
	if isWrittenAsV1(promise) {
		return r.deleteV1(o, promise, promiseVersion, resourceRequest)
	}

	if resourceutil.FinalizersAreDeleted(resourceRequest, workflowRRFinalizers) {
		if err := r.ensureResourceBindingRemoved(o, resourceRequest, promise); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	namespace := promise.ResourceWorkflowNamespaceFor(resourceRequest.GetNamespace(), r.isDryRun(resourceRequest))

	if controllerutil.ContainsFinalizer(resourceRequest, runDeleteWorkflowsFinalizer) {
		pipelineResources, err := promise.GenerateResourcePipelines(platformv1alpha1.WorkflowActionDelete, resourceRequest, promiseVersion, r.isDryRun(resourceRequest), o.logger)
		if err != nil {
			return ctrl.Result{}, err
		}

		jobOpts := workflow.NewOpts(o.ctx, o.client, r.EventRecorder, o.logger, resourceRequest, pipelineResources, "resource", r.NumberOfJobsToKeep, namespace)
		jobOpts.SetAPIReader(r.APIReader)
		if migrated, err := workflow.MigrateStatus(jobOpts); migrated || err != nil {
			return ctrl.Result{}, err
		}

		if handled, result, err := r.handleSuspendedDeleteWorkflow(o, resourceRequest, pipelineResources); handled {
			return result, err
		}

		requeue, err := reconcileDelete(jobOpts)
		if errors.Is(err, workflow.ErrDeletePipelineFailed) {
			r.handleDeletePipelineFailure(o, promise, resourceRequest, err)
			logging.Info(o.logger, "resource delete workflow failed; waiting for a manual reconciliation")
			return ctrl.Result{}, nil
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		if requeue {
			return defaultRequeue, nil
		}

		controllerutil.RemoveFinalizer(resourceRequest, runDeleteWorkflowsFinalizer)
		if err = o.client.Update(o.ctx, resourceRequest); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	if controllerutil.ContainsFinalizer(resourceRequest, workFinalizer) {
		// A request labelled as a dry run after it ran live has Works in both places.
		worksNamespaces := []string{
			promise.ResourceWorkflowNamespaceFor(resourceRequest.GetNamespace(), false),
			promise.ResourceWorkflowNamespaceFor(resourceRequest.GetNamespace(), r.DryRunEnabled),
		}
		remaining, err := r.deleteWork(o, resourceRequest, workFinalizer, worksNamespaces)
		if err != nil {
			return ctrl.Result{}, err
		}
		return r.updateReconciledConditionWhileWorksAreRemoved(o, resourceRequest, remaining)
	}

	if controllerutil.ContainsFinalizer(resourceRequest, removeAllWorkflowJobsFinalizer) {
		err := r.deleteWorkflows(o, resourceRequest, removeAllWorkflowJobsFinalizer)
		if err != nil {
			return ctrl.Result{}, err
		}
		return fastRequeue, nil
	}

	if controllerutil.ContainsFinalizer(resourceRequest, resourceBindingFinalizer) {
		err := r.deleteResourceBinding(o, resourceRequest, promise, resourceBindingFinalizer)
		if err != nil {
			return ctrl.Result{}, err
		}
		return fastRequeue, nil
	}

	return fastRequeue, nil
}

func (r *DynamicResourceRequestController) handleSuspendedDeleteWorkflow(o opts, resourceRequest *unstructured.Unstructured, pipelineResources []platformv1alpha1.PipelineJobResources) (bool, ctrl.Result, error) {
	passiveRequeue, requeueResult, err := r.reconcileSuspendedWorkflow(o.ctx, o.logger, resourceRequest, pipelineResources)
	if !passiveRequeue && requeueResult == nil && err == nil {
		return false, ctrl.Result{}, nil
	}

	if passiveRequeue && err == nil && resourceRequest.GetLabels()[platformv1alpha1.WorkflowSuspendedLabel] == "true" {
		if setErr := r.setDeleteWorkflowSuspendedCondition(o.ctx, o.logger, resourceRequest); setErr != nil {
			return true, ctrl.Result{}, setErr
		}
	}
	if requeueResult != nil {
		return true, *requeueResult, err
	}
	return true, ctrl.Result{}, err
}

func (r *DynamicResourceRequestController) handleDeletePipelineFailure(o opts, promise *platformv1alpha1.Promise, resourceRequest *unstructured.Unstructured, err error) {
	if !errors.Is(err, workflow.ErrDeletePipelineFailed) {
		return
	}
	if !resourceutil.MarkDeleteWorkflowAsFailed(o.logger, resourceRequest) {
		return
	}
	r.EventRecorder.Eventf(resourceRequest, nil, "Warning", "Failed Pipeline", "Failed Pipeline", "%s", "The Delete Pipeline has failed")
	if err := r.Client.Status().Update(o.ctx, resourceRequest); err != nil {
		logging.Error(o.logger, err, "failed to update resource request status", "promise", promise.GetName(),
			"namespace", resourceRequest.GetNamespace(), "resource", resourceRequest.GetName())
	}
}

// ensureResourceBindingRemoved deletes the ResourceBinding for this resource request if it exists.
// It is used at the end of delete reconciliation once all RR finalizers are cleared.
func (r *DynamicResourceRequestController) ensureResourceBindingRemoved(o opts, rr *unstructured.Unstructured, promise *platformv1alpha1.Promise) error {
	resourceBinding, err := r.fetchResourceBinding(o.ctx, rr, promise)
	if err != nil {
		if errors.Is(err, errResourceBindingNotFound) {
			return nil
		}
		return err
	}
	if err := r.Client.Delete(o.ctx, resourceBinding); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func (r *DynamicResourceRequestController) deleteResourceBinding(o opts, rr *unstructured.Unstructured, promise *platformv1alpha1.Promise, finalizer string) error {
	resourceBinding, err := r.fetchResourceBinding(o.ctx, rr, promise)
	if err != nil {
		if errors.Is(err, errResourceBindingNotFound) {
			controllerutil.RemoveFinalizer(rr, finalizer)
			if err := r.Client.Update(o.ctx, rr); err != nil {
				logging.Error(o.logger, err, "failed updating resource request while removing finalizer")
				return err
			}
			return nil
		}
		return err
	}

	err = r.Client.Delete(o.ctx, resourceBinding)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			logging.Warn(o.logger, "could not delete ResourceBinding; retrying", "reason", err.Error())
			return err
		}
	}

	return nil
}

func (r *DynamicResourceRequestController) updateReconciledConditionWhileWorksAreRemoved(o opts, resourceRequest *unstructured.Unstructured, works []platformv1alpha1.Work) (ctrl.Result, error) {
	deliveries := resourceutil.DeliveryEntries(works)
	writeFailed := resourceutil.AnyWorkWriteFailed(works)
	if len(deliveries) == 0 && !writeFailed {
		return fastRequeue, nil
	}

	rejected := slices.ContainsFunc(deliveries, func(entry resourceutil.DeliveryEntry) bool {
		return entry.Reason == platformv1alpha1.WorkloadsRejectedReason
	})
	var changed bool
	if rejected || writeFailed {
		changed = resourceutil.MarkReconciledWorksFailing(resourceRequest, deliveries, writeFailed)
	} else {
		changed = resourceutil.MarkReconciledWorksPending(resourceRequest, deliveries)
	}
	if changed {
		if err := r.Client.Status().Update(o.ctx, resourceRequest); err != nil {
			if apierrors.IsConflict(err) {
				return fastRequeue, nil
			}
			return ctrl.Result{}, err
		}
	}
	return slowRequeue, nil
}

// deleteWork returns the Works still to be removed
func (r *DynamicResourceRequestController) deleteWork(
	o opts, resourceRequest *unstructured.Unstructured, finalizer string, namespaces []string,
) ([]platformv1alpha1.Work, error) {
	var works []platformv1alpha1.Work
	for _, namespace := range slices.Compact(slices.Sorted(slices.Values(namespaces))) {
		found, err := resourceutil.GetAllWorksForResource(r.Client, namespace, r.PromiseIdentifier, resourceRequest.GetName(), resourceRequest.GetNamespace())
		if err != nil {
			return nil, err
		}
		works = append(works, found...)
	}

	if len(works) == 0 {
		// only remove finalizer at this point because deletion success is guaranteed
		controllerutil.RemoveFinalizer(resourceRequest, finalizer)
		if err := r.Client.Update(o.ctx, resourceRequest); err != nil {
			return nil, err
		}
		return nil, nil
	}

	parentAnnotations := resourceRequest.GetAnnotations()
	for i := range works {
		work := &works[i]
		if err := ensureTraceAnnotations(o.ctx, r.Client, work, parentAnnotations); err != nil {
			return nil, err
		}
		if err := r.Client.Delete(o.ctx, work); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			logging.Warn(o.logger, "could not delete work; retrying", "reason", err.Error())
			return nil, err
		}
	}

	return works, nil
}

func (r *DynamicResourceRequestController) deleteWorkflows(o opts, resourceRequest *unstructured.Unstructured, finalizer string) error {
	jobGVK := schema.GroupVersionKind{
		Group:   batchv1.SchemeGroupVersion.Group,
		Version: batchv1.SchemeGroupVersion.Version,
		Kind:    "Job",
	}

	jobLabels := map[string]string{
		platformv1alpha1.PromiseNameLabel:  r.PromiseIdentifier,
		platformv1alpha1.ResourceNameLabel: resourceRequest.GetName(),
		platformv1alpha1.WorkflowTypeLabel: string(platformv1alpha1.WorkflowTypeResource),
	}

	resourcesRemaining, err := deleteAllResourcesWithKindMatchingLabel(o, &jobGVK, jobLabels)
	if err != nil {
		return err
	}

	if !resourcesRemaining {
		controllerutil.RemoveFinalizer(resourceRequest, finalizer)
		if err := r.Client.Update(o.ctx, resourceRequest); err != nil {
			return err
		}
	}

	return nil
}

func workflowsCompletedSuccessfully(workflowCompletedCondition *metav1.Condition) bool {
	return workflowCompletedCondition != nil &&
		workflowCompletedCondition.Status == metav1.ConditionTrue &&
		workflowCompletedCondition.Reason == resourceutil.PipelinesExecutedSuccessfully
}

func workflowCompletedWithFailure(workflowCompletedCondition *metav1.Condition) bool {
	return workflowCompletedCondition != nil &&
		workflowCompletedCondition.Status == metav1.ConditionFalse &&
		workflowCompletedCondition.Reason == resourceutil.ConfigureWorkflowCompletedFailedReason
}

func workflowInProgress(workflowCompletedCondition *metav1.Condition) bool {
	return workflowCompletedCondition != nil &&
		workflowCompletedCondition.Status == metav1.ConditionFalse &&
		(workflowCompletedCondition.Reason == resourceutil.PipelinesInProgressReason ||
			workflowCompletedCondition.Reason == resourceutil.WaitingForPipelineOutputReason)
}

func (r *DynamicResourceRequestController) nextReconciliation(
	logger logr.Logger,
	promise *platformv1alpha1.Promise,
	rr *unstructured.Unstructured,
	promiseRevisionUsed *platformv1alpha1.PromiseRevision,
) ctrl.Result {
	interval, source := promiseRevisionUsed.ReconciliationInterval(r.ReconciliationInterval)
	completedCond := resourceutil.GetCondition(rr, resourceutil.ConfigureWorkflowCompletedCondition)
	requeueAfter := untilNextRun(promise, platformv1alpha1.WorkflowTypeResource, completedCond, interval)
	logging.Info(logger, "scheduling next reconciliation", "reconciliationInterval", interval, "source", source, "requeueAfter", requeueAfter)
	return ctrl.Result{RequeueAfter: requeueAfter}
}

func (r *DynamicResourceRequestController) restartOnReconciliationInterval(
	ctx context.Context,
	logger logr.Logger,
	rr *unstructured.Unstructured,
	completedCond *metav1.Condition,
	forcePipelineRun bool,
) (bool, error) {
	if forcePipelineRun && notManualReconcile(rr) {
		logging.Debug(
			logger,
			"resource configure pipeline completed too long ago; forcing reconciliation",
			"lastTransitionTime",
			completedCond.LastTransitionTime.String(),
		)
		if err := r.updateManualReconcileToTrue(ctx, rr); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

func (r *DynamicResourceRequestController) updateManualReconcileToTrue(ctx context.Context, rr *unstructured.Unstructured) error {
	resourceLabels := rr.GetLabels()
	resourceLabels[resourceutil.ManualReconciliationLabel] = "true"
	rr.SetLabels(resourceLabels)

	return r.Client.Update(ctx, rr)
}

func (r *DynamicResourceRequestController) removeRerunLabels(ctx context.Context, rr *unstructured.Unstructured) error {
	resourceLabels := rr.GetLabels()
	delete(resourceLabels, resourceutil.ManualReconciliationLabel)
	delete(resourceLabels, resourceutil.WorkflowRunFromStartLabel)
	rr.SetLabels(resourceLabels)

	return r.Client.Update(ctx, rr)
}

func (r *DynamicResourceRequestController) promiseCannotFulfilResourceRequests(promise *platformv1alpha1.Promise) bool {
	if !*r.CanCreateResources {
		return true
	}
	condition := promise.GetCondition(platformv1alpha1.PromiseAvailableConditionType)
	return condition != nil && condition.Status == metav1.ConditionFalse
}

func (r *DynamicResourceRequestController) ensurePromiseIsUnavailable(ctx context.Context,
	rr *unstructured.Unstructured,
	logger logr.Logger,
) (ctrl.Result, error) {
	if !resourceutil.IsPromiseMarkedAsUnavailable(rr) {
		logging.Trace(logger, "cannot create resources; setting PromiseAvailable to false in resource status")
		resourceutil.MarkPromiseConditionAsNotAvailable(rr, logger)

		return ctrl.Result{}, r.Client.Status().Update(ctx, rr)
	}

	return slowRequeue, nil
}

func (r *DynamicResourceRequestController) ensurePromiseIsAvailable(ctx context.Context,
	rr *unstructured.Unstructured,
	logger logr.Logger,
) error {
	resourceutil.MarkPromiseConditionAsAvailable(rr, logger)
	return r.Client.Status().Update(ctx, rr)
}

func (r *DynamicResourceRequestController) fetchResourceBinding(
	ctx context.Context,
	rr *unstructured.Unstructured,
	promise *platformv1alpha1.Promise,
) (*platformv1alpha1.ResourceBinding, error) {
	return findResourceBinding(ctx, r.Client, rr.GetNamespace(), rr.GetName(), promise.GetName())
}

// findResourceBinding resolves a Binding by its labels, never by name, so one created ahead
// of the resource request to pin a version is adopted rather than duplicated.
func findResourceBinding(
	ctx context.Context,
	c client.Reader,
	namespace, resourceName, promiseName string,
) (*platformv1alpha1.ResourceBinding, error) {
	bindings := &platformv1alpha1.ResourceBindingList{}
	if err := c.List(ctx, bindings, &client.ListOptions{
		Namespace:     namespace,
		LabelSelector: labels.SelectorFromSet(resourceBindingLabelsFor(resourceName, promiseName)),
	}); err != nil {
		return nil, err
	}

	if len(bindings.Items) > 1 {
		return nil, fmt.Errorf("found multiple ResourceBindings for Resource %s in namespace %s;"+
			"there should be one ResourceBinding per Resource", resourceName, namespace)
	} else if len(bindings.Items) == 0 {
		return nil, errResourceBindingNotFound
	}

	return &bindings.Items[0], nil
}

func isManualReconcile(rr client.Object) bool {
	return rr.GetLabels()[resourceutil.ManualReconciliationLabel] == "true"
}

func isRunFromStart(rr client.Object) bool {
	return rr.GetLabels()[resourceutil.WorkflowRunFromStartLabel] == "true"
}

func notManualReconcile(rr client.Object) bool {
	return !isManualReconcile(rr)
}

func isWorkflowSuspended(rr client.Object) bool {
	return rr.GetLabels()[platformv1alpha1.WorkflowSuspendedLabel] == "true"
}

func notWorkflowSuspended(rr client.Object) bool {
	return !isWorkflowSuspended(rr)
}

func getPromiseRevisionForReconcile(ctx context.Context, rr *unstructured.Unstructured, baseLogger logr.Logger, r *DynamicResourceRequestController, promise *platformv1alpha1.Promise) (*platformv1alpha1.PromiseRevision, *platformv1alpha1.ResourceBinding, error) {
	var promiseRevisionToUse *platformv1alpha1.PromiseRevision

	statusPromiseVersion := resourceutil.GetStatus(rr, resourcePromiseVersionStatus)
	resourceBinding, err := r.fetchResourceBinding(ctx, rr, promise)
	if err != nil && !errors.Is(err, errResourceBindingNotFound) {
		baseLogger.Error(err, "failed to fetch ResourceBinding for ResourceRequest")
		return nil, nil, err
	}

	promiseRevisionToUse, err = fetchRevision(ctx, r.Client, promise, resourceBinding, statusPromiseVersion)
	if err != nil {
		baseLogger.Error(err, "failed to fetch PromiseRevision for ResourceRequest")
		r.EventRecorder.Eventf(rr, nil, v1.EventTypeWarning, promiseRevisionLookupFailedReason, promiseRevisionLookupFailedReason, "%s", err.Error())
		return nil, nil, err
	}

	if resourceBinding == nil {
		resourceBinding = &platformv1alpha1.ResourceBinding{
			Spec: platformv1alpha1.ResourceBindingSpec{
				Version: LatestVersion,
			},
			Status: platformv1alpha1.ResourceBindingStatus{
				LastAppliedVersion: statusPromiseVersion,
			},
		}
	}

	return promiseRevisionToUse, resourceBinding, nil
}

func getPromiseRevisionForDelete(ctx context.Context, rr *unstructured.Unstructured, baseLogger logr.Logger, r *DynamicResourceRequestController, promise *platformv1alpha1.Promise) (*platformv1alpha1.PromiseRevision, *platformv1alpha1.ResourceBinding, error) {
	statusPromiseVersion := resourceutil.GetStatus(rr, resourcePromiseVersionStatus)
	resourceBinding, err := r.fetchResourceBinding(ctx, rr, promise)
	if err != nil && !errors.Is(err, errResourceBindingNotFound) {
		baseLogger.Error(err, "failed to fetch ResourceBinding for ResourceRequest")
		return nil, nil, err
	}

	promiseRevisionToUse, err := fetchRevisionForDelete(ctx, r.Client, promise, rr, resourceBinding)
	if err != nil {
		baseLogger.Error(err, "failed to fetch PromiseRevision for ResourceRequest delete")
		r.EventRecorder.Eventf(rr, nil, v1.EventTypeWarning, promiseRevisionLookupFailedReason, promiseRevisionLookupFailedReason, "%s", err.Error())
		return nil, nil, err
	}

	if resourceBinding == nil {
		applied := resolveAppliedVersionForDelete(rr, nil)
		specVer := LatestVersion
		if applied != "" && applied != LatestVersion {
			specVer = applied
		}
		resourceBinding = &platformv1alpha1.ResourceBinding{
			Spec: platformv1alpha1.ResourceBindingSpec{
				Version: specVer,
			},
			Status: platformv1alpha1.ResourceBindingStatus{
				LastAppliedVersion: statusPromiseVersion,
			},
		}
	}

	return promiseRevisionToUse, resourceBinding, nil
}

// resolveAppliedVersionForDelete picks the version that was applied to the resource for
// delete workflows. If status.promiseVersion is non-empty it wins (including when it
// disagrees with binding status.lastAppliedVersion). Otherwise, when a binding exists,
// lastAppliedVersion is used (so binding.spec.version "latest" does not re-resolve at
// delete time). If both promiseVersion and lastAppliedVersion are empty, returns ""
// (caller resolves latest).
func resolveAppliedVersionForDelete(rr *unstructured.Unstructured, binding *platformv1alpha1.ResourceBinding) string {
	pv := resourceutil.GetStatus(rr, resourcePromiseVersionStatus)
	if pv != "" {
		return pv
	}
	if binding != nil {
		return binding.Status.LastAppliedVersion
	}
	return ""
}

func fetchRevisionForDelete(ctx context.Context, c client.Client, promise *platformv1alpha1.Promise,
	rr *unstructured.Unstructured, binding *platformv1alpha1.ResourceBinding) (*platformv1alpha1.PromiseRevision, error) {
	applied := resolveAppliedVersionForDelete(rr, binding)
	if applied == "" || applied == LatestVersion {
		return latestRevision(ctx, c, promise)
	}
	return promiseRevisionByExactVersion(ctx, c, promise, applied)
}

func resourceBindingLabels(rr *unstructured.Unstructured, promise *platformv1alpha1.Promise) map[string]string {
	return resourceBindingLabelsFor(rr.GetName(), promise.GetName())
}

// resourceBindingLabelsFor builds the labels that identify the ResourceBinding for a
// resource. These labels, not the object's name, are how Kratix finds a Binding; the
// deterministic name is only used to name one that does not exist yet.
func resourceBindingLabelsFor(resourceName, promiseName string) map[string]string {
	l := platformv1alpha1.GenerateSharedLabelsForPromise(promiseName)
	l[platformv1alpha1.ResourceNameLabel] = resourceNameLabelValue(resourceName)
	return l
}

// resourceNameLabelValue returns a resource name in a form usable as a label value. Object
// names may exceed the 63 characters Kubernetes allows in a label value, which would make
// the Binding un-creatable, so longer names are replaced by a bounded derivation of the
// full name.
func resourceNameLabelValue(resourceName string) string {
	if len(resourceName) <= validation.LabelValueMaxLength {
		return resourceName
	}
	return objectutil.GenerateDeterministicObjectName(resourceName)
}

func latestRevision(ctx context.Context, c client.Client, promise *platformv1alpha1.Promise) (*platformv1alpha1.PromiseRevision, error) {
	revisionList := &platformv1alpha1.PromiseRevisionList{}
	if err := c.List(ctx, revisionList, &client.ListOptions{
		LabelSelector: labels.SelectorFromSet(promise.GenerateSharedLabels()),
	}); err != nil {
		return nil, err
	}

	for i := range revisionList.Items {
		revision := &revisionList.Items[i]
		if revision.Status.Latest {
			return revision, nil
		}
	}

	return nil, fmt.Errorf("cannot find any PromiseRevision for Promise %s with status.latest set to true: %w",
		promise.GetName(), errNoLatestPromiseRevisionYet)
}

func promiseRevisionByExactVersion(ctx context.Context, c client.Client, promise *platformv1alpha1.Promise, version string) (*platformv1alpha1.PromiseRevision, error) {
	revisionList := &platformv1alpha1.PromiseRevisionList{}
	if err := c.List(ctx, revisionList, &client.ListOptions{
		LabelSelector: labels.SelectorFromSet(promise.GenerateSharedLabels()),
	}); err != nil {
		return nil, err
	}

	revisions := []platformv1alpha1.PromiseRevision{}
	for i := range revisionList.Items {
		revision := &revisionList.Items[i]
		if revision.Spec.Version == version {
			revisions = append(revisions, *revision)
		}
	}

	if len(revisions) == 0 {
		return nil, fmt.Errorf("cannot find a PromiseRevision for Promise %s with version %s: %w",
			promise.GetName(), version, errPromiseRevisionNotFound)
	}
	if len(revisions) > 1 {
		return nil, fmt.Errorf("multiple PromiseRevisions for Promise %s with version %s",
			promise.GetName(), version)
	}
	return &revisions[0], nil
}

func fetchRevision(ctx context.Context, c client.Client, promise *platformv1alpha1.Promise,
	binding *platformv1alpha1.ResourceBinding, promiseVersionFromRRStatus string,
) (*platformv1alpha1.PromiseRevision, error) {
	// there is a scenario where the PromiseVersion from resource request status
	//  is set, but no resource binding exists, which means the resource binding was
	// deleted at some point.
	//
	// We infer what the resource binding version used to be from the resource request `status.resourceBindingVersion`
	desiredVersion := promiseVersionFromRRStatus

	if binding != nil {
		if binding.Spec.Version == LatestVersion {
			return latestRevision(ctx, c, promise)
		}
		desiredVersion = binding.Spec.Version
	}

	// this is a brand new request
	if desiredVersion == "" {
		return latestRevision(ctx, c, promise)
	}

	return promiseRevisionByExactVersion(ctx, c, promise, desiredVersion)
}

func updateObservedGeneration(
	rr *unstructured.Unstructured, opts opts, logger logr.Logger,
) error {
	resourceutil.SetStatus(rr, logger, "observedGeneration", rr.GetGeneration())
	return opts.client.Status().Update(opts.ctx, rr)
}

func shouldForcePipelineRun(completedCond *metav1.Condition, reconciliationInterval time.Duration, reconcileAfterFailure bool) bool {
	if completedCond == nil || time.Since(completedCond.LastTransitionTime.Time) <= reconciliationInterval {
		return false
	}
	return completedCond.Status == metav1.ConditionTrue ||
		(reconcileAfterFailure && workflowCompletedWithFailure(completedCond))
}

func (r *DynamicResourceRequestController) setPromiseLabels(ctx context.Context, promiseName string, rr *unstructured.Unstructured, resourceLabels map[string]string, logger logr.Logger) error {
	resourceLabels[platformv1alpha1.PromiseNameLabel] = promiseName
	rr.SetLabels(resourceLabels)
	if err := r.Client.Update(ctx, rr); err != nil {
		logging.Error(logger, err, "failed updating resource request with promise label")
		return err
	}
	return nil
}

func rrFinalizers(promise *platformv1alpha1.Promise) []string {
	if isWrittenAsV1(promise) {
		return []string{stepsCleanupFinalizer}
	}
	return workflowRRFinalizers
}

var workflowRRFinalizers = []string{workFinalizer, removeAllWorkflowJobsFinalizer, runDeleteWorkflowsFinalizer, resourceBindingFinalizer}

func getResourceLabels(rr *unstructured.Unstructured) map[string]string {
	labels := rr.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	return labels
}

func shouldUpdateLastSuccessfulConfigureWorkflowTime(
	workflowCompletedCondition *metav1.Condition,
	rr *unstructured.Unstructured,
) bool {
	lastTransitionTime := workflowCompletedCondition.LastTransitionTime.Format(time.RFC3339)
	lastSuccessfulLegacy := resourceutil.GetStatus(rr, "lastSuccessfulConfigureWorkflowTime")
	lastSuccessfulKratix := resourceutil.GetKratixWorkflowsStatus(rr, "lastSuccessfulConfigureWorkflowTime")

	return lastTransitionTime != lastSuccessfulLegacy || lastTransitionTime != lastSuccessfulKratix
}

func updateLastSuccessfulConfigureWorkflowTime(workflowCompletedCondition *metav1.Condition, rr *unstructured.Unstructured, opts opts) error {
	lastTransitionTime := workflowCompletedCondition.LastTransitionTime.Format(time.RFC3339)
	resourceutil.SetStatus(rr, opts.logger, "lastSuccessfulConfigureWorkflowTime", lastTransitionTime)
	if err := resourceutil.SetKratixWorkflowsStatus(rr, "lastSuccessfulConfigureWorkflowTime", lastTransitionTime); err != nil {
		return err
	}
	return opts.client.Status().Update(opts.ctx, rr)
}

func nextRetryAtForResource(rr *unstructured.Unstructured) (time.Time, error) {
	workflowKey := "configure"
	if !rr.GetDeletionTimestamp().IsZero() {
		workflowKey = "delete"
	}
	pipelines, err := resourceutil.GetResourceRequestStatusPipelines(rr, workflowKey)
	if err != nil {
		return time.Time{}, err
	}
	for _, pipeline := range pipelines {
		if pipeline["phase"] == platformv1alpha1.WorkflowPhaseSuspended {
			if v, ok := pipeline["nextRetryAt"].(string); ok && v != "" {
				return time.Parse(time.RFC3339, v)
			}
		}
	}
	return time.Time{}, nil
}

func addDynamicResourceRequestSpanAttributes(traceCtx *reconcileTrace, promise *platformv1alpha1.Promise, rr *unstructured.Unstructured) {
	traceCtx.AddAttributes(
		attribute.String("kratix.promise.name", promise.GetName()),
		attribute.String("kratix.resource_request.name", rr.GetName()),
		attribute.String("kratix.resource_request.namespace", rr.GetNamespace()),
		attribute.String("kratix.action", traceCtx.Action()),
	)
}

var errResourceBindingNotFound = fmt.Errorf("cannot find any ResourceBinding for Resource")

// errPromiseRevisionNotFound is wrapped by promiseRevisionByExactVersion when no revision
// matches the requested version; use errors.Is to detect it.
var errPromiseRevisionNotFound = errors.New("promise revision not found")

// errNoLatestPromiseRevisionYet is wrapped by latestRevision when no PromiseRevision is
// marked latest yet; use errors.Is to detect it.
var errNoLatestPromiseRevisionYet = errors.New("no latest promise revision yet")
