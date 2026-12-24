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

// Package controller contains the controllers for all Kratix-managed CRDs.
package controller

import (
	"context"
	stderrors "errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/syntasso/kratix/lib/objectutil"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/go-logr/logr"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/logging"
	"github.com/syntasso/kratix/lib/kstatus"
	"github.com/syntasso/kratix/lib/resourceutil"
	"github.com/syntasso/kratix/lib/workflow"
	"go.opentelemetry.io/otel/attribute"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsv1cs "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/typed/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kmanager "sigs.k8s.io/controller-runtime/pkg/manager"
)

var reconcileConfigure = workflow.ReconcileConfigure
var reconcileDelete = workflow.ReconcileDelete

//counterfeiter:generate . Manager
type Manager interface {
	kmanager.Manager
}

// PromiseReconciler reconciles a Promise object.
type PromiseReconciler struct {
	Scheme                    *runtime.Scheme
	Client                    client.Client
	APIReader                 client.Reader
	ApiextensionsClient       apiextensionsv1cs.CustomResourceDefinitionsGetter
	Log                       logr.Logger
	Manager                   ctrl.Manager
	StartedDynamicControllers map[string]*DynamicResourceRequestController
	NumberOfJobsToKeep        int
	ReconciliationInterval    time.Duration
	ReconcileAfterFailure     bool
	EventRecorder             events.EventRecorder
	ResourceBindingPinned     bool
	// DryRunEnabled mirrors featureFlags.dryRun from the Kratix config. When
	// false the dynamic controllers ignore dry-run labels entirely.
	DryRunEnabled bool
	// PromiseAggregationRolesEnabled mirrors featureFlags.promiseAggregationRoles from the Kratix config.
	PromiseAggregationRolesEnabled bool
}

const (
	resourceRequestCleanupFinalizer = platformv1alpha1.KratixPrefix + "resource-request-cleanup"
	// TODO fix the name of this finalizer: dependant -> dependent (breaking change)
	dynamicControllerDependantResourcesCleanupFinalizer = platformv1alpha1.KratixPrefix + "dynamic-controller-dependant-resources-cleanup"
	crdCleanupFinalizer                                 = platformv1alpha1.KratixPrefix + "api-crd-cleanup"
	dependenciesCleanupFinalizer                        = platformv1alpha1.KratixPrefix + "dependencies-cleanup"
	revisionCleanupFinalizer                            = platformv1alpha1.KratixPrefix + "revision-cleanup"
	lastUpdatedAtAnnotation                             = platformv1alpha1.KratixPrefix + "last-updated-at"

	requirementStateInstalled                      = "Requirement installed"
	requirementStateNotInstalled                   = "Requirement not installed"
	requirementStateNotInstalledAtSpecifiedVersion = "Requirement not installed at the specified version"
	requirementStateNotAvailable                   = "Requirement not available"
	requirementUnknownInstallationState            = "Requirement state unknown"
)

var (
	promiseFinalizers = []string{
		resourceRequestCleanupFinalizer,
		dynamicControllerDependantResourcesCleanupFinalizer,
		crdCleanupFinalizer,
		dependenciesCleanupFinalizer,
		removeAllWorkflowJobsFinalizer,
		runDeleteWorkflowsFinalizer,
		revisionCleanupFinalizer,
	}

	// fastRequeue can be used whenever we want to quickly requeue, and we don't expect
	// an error to occur. Example: we delete a resource, we then requeue
	// to check it's been deleted. Here we can use a fastRequeue instead of a defaultRequeue
	fastRequeue    = ctrl.Result{RequeueAfter: 5 * time.Second}
	defaultRequeue = ctrl.Result{RequeueAfter: 15 * time.Second}
	slowRequeue    = ctrl.Result{RequeueAfter: 60 * time.Second}
)

// +kubebuilder:rbac:groups=platform.kratix.io,resources=promises,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.kratix.io,resources=promises/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.kratix.io,resources=promises/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=create;update;list;watch;delete

// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=create;update;escalate;bind;list;get;delete;watch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings,verbs=create;update;list;get;delete;watch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles,verbs=create;update;escalate;bind;list;get;delete;watch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=create;update;list;get;delete;watch
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=create;update;list;get;watch;delete

// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch;create;update;patch;delete

func (r *PromiseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	logger := r.Log.WithValues(
		"controller", "promise",
		"name", req.Name,
	)
	if r.StartedDynamicControllers == nil {
		r.StartedDynamicControllers = make(map[string]*DynamicResourceRequestController)
	}
	promise := &platformv1alpha1.Promise{}
	if err := r.Client.Get(ctx, req.NamespacedName, promise); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		logging.Warn(logger, "failed to get Promise; requeueing")
		return defaultRequeue, nil
	}

	baseLogger := logger.WithValues(
		"generation", promise.GetGeneration(),
	)
	spanName := fmt.Sprintf("%s/PromiseReconcile", promise.GetName())
	ctx, logger, traceCtx := setupReconcileTrace(ctx, "promise-controller", spanName, promise, baseLogger)
	defer finishReconcileTrace(traceCtx, &retErr)()

	addPromiseSpanAttributes(traceCtx, promise)

	logging.Info(logger, "reconciliation started")
	defer logReconcileDuration(logger, time.Now(), &result, &retErr)()

	if err := persistReconcileTrace(traceCtx, r.Client, logger); err != nil {
		logging.Error(logger, err, "failed to persist trace annotations")
		return ctrl.Result{}, err
	}

	if statusChanged := setV1Status(promise); statusChanged {
		logging.Debug(logger, "Ready, Reconciling, Stalled or resources last reconciled at generation changed; updating status")
		return r.updatePromiseStatus(ctx, promise)
	}

	if v, ok := promise.Labels[resourceutil.PauseReconciliationLabel]; ok && v == "true" {
		msg := fmt.Sprintf("'%s' label set to 'true' for promise; pausing reconciliation", resourceutil.PauseReconciliationLabel)
		logging.Info(r.Log, msg)
		return ctrl.Result{}, r.setPausedReconciliationStatusConditions(ctx, promise, msg)
	}

	opts := opts{client: r.Client, ctx: ctx, logger: logger}

	if !promise.DeletionTimestamp.IsZero() {
		return r.deletePromise(opts, promise)
	}
	if changed := r.syncPromiseFinalizers(promise); changed {
		return ctrl.Result{}, r.Client.Update(opts.ctx, promise)
	}

	result, err := r.handlePromiseVersion(ctx, promise, logger)
	if err != nil || !result.IsZero() {
		return result, err
	}

	// Gather Promise original information
	originalStatus := promise.Status.Kratix.Status
	// Copied because GetCondition points into the conditions that are marked unavailable below.
	var originalAvailableCondition *metav1.Condition
	if condition := promise.GetCondition(platformv1alpha1.PromiseAvailableConditionType); condition != nil {
		conditionCopy := *condition
		originalAvailableCondition = &conditionCopy
	}

	// Expressions in the Promise's manifests read the status from before it is marked unavailable below.
	storedStatus := promise.Status.DeepCopy()

	// Set status to unavailable, at the end of this function we set it to
	// available. If at any time we return early, it persisted as unavailable
	promise.Status.Status = platformv1alpha1.PromiseStatusUnavailable
	promise.Status.Kratix.Status = platformv1alpha1.PromiseStatusUnavailable

	// Mark the Promise.Status.Conditions to Unavailable
	updateConditionOnPromise(promise, promiseUnavailableStatusCondition())

	if r.refreshRequirementsStatus(ctx, promise) {
		return r.updateStatusAfterRequirementsChanged(ctx, promise, originalStatus, logger)
	}

	var rrCRD *apiextensionsv1.CustomResourceDefinition
	var rrGVK *schema.GroupVersionKind

	if promise.ContainsAPI() {
		rrCRD, rrGVK, err = generateCRDAndGVK(promise, logger)
		if err != nil {
			return ctrl.Result{}, err
		}

		requeue, err := r.ensureCRDExists(ctx, promise, rrCRD, logger)
		if err != nil {
			return ctrl.Result{}, err
		}

		if requeue != nil {
			return *requeue, nil
		}

		if err = r.createResourcesForDynamicControllerIfTheyDontExist(ctx, promise, rrCRD, rrGVK, logger); err != nil {
			// TODO add support for updates
			return ctrl.Result{}, err
		}
	}

	usPromise, err := promise.ToUnstructured()
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("error converting Promise to Unstructured: %w", err)
	}

	passiveRequeue, reconcileResult, err := r.reconcileDependenciesAndPromiseWorkflows(opts, promise, usPromise, storedStatus)
	if err != nil {
		return ctrl.Result{}, err
	}

	if passiveRequeue {
		logging.Debug(logger, "reconciliation paused awaiting Promise configure workflow updates")
		// A failed Promise configure workflow settles here (ReconcileConfigure returns a
		// passive requeue) and never reaches the success guard later in Reconcile, so
		// schedule the periodic reconcile here to retry the run on the interval.
		completedCond := resourceutil.GetCondition(usPromise, resourceutil.ConfigureWorkflowCompletedCondition)
		if r.ReconcileAfterFailure && workflowCompletedWithFailure(completedCond) {
			return r.nextReconciliation(ctx, promise, completedCond, logger), nil
		}
		return ctrl.Result{}, nil
	}

	if reconcileResult != nil {
		return *reconcileResult, nil
	}

	if promise.Status.ObservedGeneration != promise.GetGeneration() {
		return r.markLatestGenerationAsObserved(ctx, promise, logger)
	}

	if promise.ContainsAPI() {
		dynamicControllerCanCreateResources := true
		for _, req := range promise.Status.RequiredPromises {
			if req.State != requirementStateInstalled {
				logging.Warn(logger, "requirement not installed; disabling dynamic controller", "requirement", req)
				dynamicControllerCanCreateResources = false
			}
		}

		if err = r.ensureDynamicControllerIsStarted(promise, rrCRD, rrGVK, &dynamicControllerCanCreateResources, logger); err != nil {
			return ctrl.Result{}, err
		}

		if !dynamicControllerCanCreateResources {
			logging.Warn(logger, "requirements not fulfilled; dynamic controller disabled", "requirementsStatus", promise.Status.RequiredPromises)
			return slowRequeue, nil
		}

		logging.Info(logger, "requirements fulfilled", "requirementsStatus", promise.Status.RequiredPromises)
		if shouldReconcileResources(promise) {
			return r.reconcileResources(ctx, logger, promise, rrGVK, originalStatus, originalAvailableCondition)
		}
	} else {
		logging.Debug(logger, "Promise only contains dependencies; skipping API and dynamic controller creation")

		if meta.IsStatusConditionFalse(promise.Status.Conditions, platformv1alpha1.PromiseRequirementsFulfilledCondition) {
			logging.Warn(logger, "requirements not fulfilled; Promise not available", "requirementsStatus", promise.Status.RequiredPromises)
			return slowRequeue, nil
		}
	}

	// If the originalStatus was not equal to `Available` then set the PromiseStatus to Available and exit reconciliation loop
	if originalStatus != platformv1alpha1.PromiseStatusAvailable {
		return r.setPromiseStatusToAvailable(ctx, promise, logger)
	}

	promise.Status.Status = originalStatus
	promise.Status.Kratix.Status = originalStatus
	timeStamp := metav1.Time{Time: time.Now()}

	if originalAvailableCondition != nil {
		timeStamp = originalAvailableCondition.LastTransitionTime
	}
	updateConditionOnPromise(promise, promiseAvailableStatusCondition(timeStamp))

	statusUpdate, err := r.generateConditions(ctx, promise)
	if err != nil {
		return ctrl.Result{}, err
	}

	if statusUpdate {
		return ctrl.Result{}, r.Client.Status().Update(ctx, promise)
	}

	completedCond := promise.GetCondition(string(resourceutil.ConfigureWorkflowCompletedCondition))
	if !promise.HasPipeline(platformv1alpha1.WorkflowTypePromise, platformv1alpha1.WorkflowActionConfigure) ||
		(completedCond != nil && completedCond.Status == metav1.ConditionTrue) {
		if completedCond != nil {
			r.EventRecorder.Eventf(promise, nil, v1.EventTypeNormal, "ConfigureWorkflowCompleted", "ConfigureWorkflowCompleted", "All workflows completed")
		}
		return r.nextReconciliation(ctx, promise, completedCond, logger), nil
	}

	return ctrl.Result{}, nil
}

func (r *PromiseReconciler) syncPromiseFinalizers(promise *platformv1alpha1.Promise) bool {
	finalizersChanged := addMissingFinalizersToResource(promise, r.promiseFinalizers(promise))

	if shouldRemoveDeleteWorkflowsFinalizer(promise) {
		controllerutil.RemoveFinalizer(promise, runDeleteWorkflowsFinalizer)
		finalizersChanged = true
	}

	return finalizersChanged
}

func addMissingFinalizersToResource(resource client.Object, finalizers []string) bool {
	finalizersChanged := false

	for _, finalizer := range finalizers {
		if controllerutil.ContainsFinalizer(resource, finalizer) {
			continue
		}

		controllerutil.AddFinalizer(resource, finalizer)
		finalizersChanged = true
	}

	return finalizersChanged
}

func shouldRemoveDeleteWorkflowsFinalizer(promise *platformv1alpha1.Promise) bool {
	return !isWrittenAsV1(promise) &&
		!promise.HasPipeline(platformv1alpha1.WorkflowTypePromise, platformv1alpha1.WorkflowActionDelete) &&
		controllerutil.ContainsFinalizer(promise, runDeleteWorkflowsFinalizer)
}

func (r *PromiseReconciler) handlePromiseVersion(ctx context.Context, promise *platformv1alpha1.Promise, logger logr.Logger) (ctrl.Result, error) {
	var promiseVersion string
	var found bool
	if promiseVersion, found = promise.Labels[platformv1alpha1.PromiseVersionLabel]; found {
		if promise.Status.Version != promiseVersion && promise.Status.Kratix.Version != promiseVersion {
			promise.Status.Version = promiseVersion
			promise.Status.Kratix.Version = promiseVersion
			return r.updatePromiseStatus(ctx, promise)
		}
	}

	promiseVersion = revisionVersion(promise)
	revision := platformv1alpha1.NewPromiseRevision(promise, promiseVersion)
	op, err := controllerutil.CreateOrUpdate(ctx, r.Client, revision, func() error {
		revision.Spec.PromiseRef = platformv1alpha1.PromiseRef{Name: promise.Name}
		revision.Spec.PromiseSpec = promise.Spec
		revision.Spec.Version = promiseVersion
		l := revision.GetLabels()
		revision.SetLabels(labels.Merge(l, promise.GenerateSharedLabels()))
		revision.SetLatestRevisionLabel()

		// A PromiseRelease-managed Promise gets this annotation from installPromise merging
		// the artefact's annotations onto the live Promise, not from an operator; mirroring
		// it here would overwrite the one override path that works for that population, and
		// the delete arm would erase it the moment the artefact stops carrying a value.
		if _, managedByPromiseRelease := promise.Labels[promiseReleaseNameLabel]; !managedByPromiseRelease {
			if interval, ok := promise.GetAnnotations()[platformv1alpha1.ReconciliationIntervalAnnotation]; ok {
				annotations := revision.GetAnnotations()
				if annotations == nil {
					annotations = map[string]string{}
				}
				annotations[platformv1alpha1.ReconciliationIntervalAnnotation] = interval
				revision.SetAnnotations(annotations)

				// A Promise can carry an out-of-policy value from before the admission check
				// existed; mirroring it here would fail the write on the revision's own
				// webhook and abort this reconcile before the Promise's status is written.
				_, reconciliationIntervalSource := revision.ReconciliationInterval(r.ReconciliationInterval)
				if reconciliationIntervalSource != platformv1alpha1.ReconciliationIntervalFromAnnotation {
					delete(revision.GetAnnotations(), platformv1alpha1.ReconciliationIntervalAnnotation)
					logging.Warn(logger, "Promise reconciliation-interval annotation declined; not mirrored onto revision",
						"promise", promise.GetName(), "annotation", platformv1alpha1.ReconciliationIntervalAnnotation)
				}
			} else {
				delete(revision.GetAnnotations(), platformv1alpha1.ReconciliationIntervalAnnotation)
			}
		}

		return controllerutil.SetControllerReference(promise, revision, scheme.Scheme)
	})
	if err != nil {
		return ctrl.Result{}, err
	}

	if op == controllerutil.OperationResultCreated {
		r.EventRecorder.Eventf(promise, nil, v1.EventTypeNormal, "RevisionCreated", "RevisionCreated", "%s", fmt.Sprintf("Revision %s created", revision.GetName()))
	}
	return ctrl.Result{}, nil
}

func (r *PromiseReconciler) setPausedReconciliationStatusConditions(ctx context.Context, promise *platformv1alpha1.Promise, eventMsg string) error {
	return r.setPromiseUnavailableStatusConditions(
		ctx,
		promise,
		promiseAvailablePausedStatusCondition(),
		promiseReconciledPausedCondition(),
		"Paused",
		resourceutil.PausedReconciliationReason,
		eventMsg,
	)
}

func (r *PromiseReconciler) setDeleteWorkflowSuspendedCondition(o opts, promise *platformv1alpha1.Promise) error {
	existing := meta.FindStatusCondition(promise.Status.Conditions, string(resourceutil.DeleteWorkflowCompletedCondition))
	if existing == nil ||
		existing.Status != metav1.ConditionFalse ||
		existing.Reason != resourceutil.DeleteWorkflowSuspendedReason {
		updateConditionOnPromise(promise, metav1.Condition{
			Type:               string(resourceutil.DeleteWorkflowCompletedCondition),
			Status:             metav1.ConditionFalse,
			Message:            resourceutil.DeleteWorkflowSuspendedMessage,
			Reason:             resourceutil.DeleteWorkflowSuspendedReason,
			LastTransitionTime: metav1.NewTime(time.Now()),
		})
		return r.Client.Status().Update(o.ctx, promise)
	}
	return nil
}

func (r *PromiseReconciler) setWorkflowSuspendedStatusCondition(ctx context.Context, promise *platformv1alpha1.Promise, eventMsg string) error {
	return r.setPromiseUnavailableStatusConditions(
		ctx,
		promise,
		promiseAvailableSuspendedStatusCondition(),
		promiseReconciledSuspendedCondition(),
		"Suspended",
		resourceutil.WorkflowSuspendedReason,
		eventMsg,
	)
}

func (r *PromiseReconciler) setPromiseUnavailableStatusConditions(
	ctx context.Context,
	promise *platformv1alpha1.Promise,
	availableCondition metav1.Condition,
	reconciledCondition metav1.Condition,
	expectedReconciledMessage string,
	eventReason string,
	eventMsg string,
) error {
	var updated bool
	available := promise.GetCondition(platformv1alpha1.PromiseStatusAvailable)
	if available == nil ||
		available.Status != availableCondition.Status ||
		available.Reason != availableCondition.Reason ||
		available.Message != availableCondition.Message {
		updateConditionOnPromise(promise, availableCondition)
		promise.Status.Status = platformv1alpha1.PromiseStatusUnavailable
		promise.Status.Kratix.Status = platformv1alpha1.PromiseStatusUnavailable
		updated = true
	}

	reconciled := promise.GetCondition(string(resourceutil.ReconciledCondition))
	if reconciled == nil || reconciled.Status != metav1.ConditionUnknown || reconciled.Message != expectedReconciledMessage {
		updateConditionOnPromise(promise, reconciledCondition)
		updated = true
	}

	if !updated {
		return nil
	}

	r.EventRecorder.Eventf(promise, nil, v1.EventTypeWarning, eventReason, eventReason, "%s", eventMsg)
	return r.Client.Status().Update(ctx, promise)
}

func resetPromiseWorkflowPipelinesToPending(promise *platformv1alpha1.Promise) {
	workflowKey := "configure"
	if !promise.DeletionTimestamp.IsZero() {
		workflowKey = "delete"
	}
	status, found := promise.Status.Kratix.Workflows[workflowKey]
	if !found {
		return
	}
	status.SuspendedGeneration = 0
	for i := range status.Pipelines {
		status.Pipelines[i].Phase = platformv1alpha1.WorkflowPhasePending
		status.Pipelines[i].Message = ""
		status.Pipelines[i].LastTransitionTime = metav1.Now()
	}
	promise.Status.Kratix.Workflows[workflowKey] = status
}

func (r *PromiseReconciler) generateConditions(ctx context.Context, promise *platformv1alpha1.Promise) (bool, error) {
	failed, misplaced, pending, ready, err := r.getWorksStatus(ctx, promise)
	if err != nil {
		return false, err
	}
	worksSucceededUpdate := r.updateWorksSucceededCondition(promise, failed, pending, ready, misplaced)
	reconciledUpdate := r.updateReconciledCondition(promise)

	return worksSucceededUpdate || reconciledUpdate, nil
}

func (r *PromiseReconciler) updateReconciledCondition(promise *platformv1alpha1.Promise) bool {
	desired, ok := desiredReconciledCondition(promise)
	if !ok || !updateConditionOnPromise(promise, desired) {
		return false
	}

	if desired.Status == metav1.ConditionTrue {
		r.EventRecorder.Eventf(promise, nil, v1.EventTypeNormal, "ReconcileSucceeded", "ReconcileSucceeded", "%s", "Successfully reconciled")
	}
	return true
}

// desiredReconciledCondition reports what the Reconciled condition should say, read off the
// conditions the rest of the reconcile has already written. It returns false when none of the
// cases apply, meaning the existing condition should be left as it is.
func desiredReconciledCondition(promise *platformv1alpha1.Promise) (metav1.Condition, bool) {
	workflowCompleted := promise.GetCondition(string(resourceutil.ConfigureWorkflowCompletedCondition))
	worksSucceeded := promise.GetCondition(platformv1alpha1.PromiseWorksSucceededCondition)
	requirementsFulfilled := promise.GetCondition(platformv1alpha1.PromiseRequirementsFulfilledCondition)

	workflowRunning := workflowCompleted != nil &&
		workflowCompleted.Status == metav1.ConditionFalse &&
		(workflowCompleted.Reason == resourceutil.PipelinesInProgressReason ||
			workflowCompleted.Reason == resourceutil.WaitingForPipelineOutputReason)
	workflowFailed := workflowCompleted != nil &&
		workflowCompleted.Status == metav1.ConditionFalse &&
		!workflowRunning
	// Nothing writes ConfigureWorkflowCompleted for a Promise with no promise-level configure
	// workflow, so those have no workflow left to wait on.
	workflowDone := (workflowCompleted != nil && workflowCompleted.Status == metav1.ConditionTrue) ||
		(workflowCompleted == nil && !promise.HasPipeline(platformv1alpha1.WorkflowTypePromise, platformv1alpha1.WorkflowActionConfigure))

	worksPending := worksSucceeded != nil && worksSucceeded.Status == metav1.ConditionUnknown
	worksFailed := worksSucceeded != nil && worksSucceeded.Status == metav1.ConditionFalse
	worksReady := worksSucceeded != nil && worksSucceeded.Status == metav1.ConditionTrue

	requirementsMet := requirementsFulfilled == nil || requirementsFulfilled.Status == metav1.ConditionTrue

	waitingForPipelineOutput := workflowCompleted != nil &&
		workflowCompleted.Status == metav1.ConditionFalse &&
		workflowCompleted.Reason == resourceutil.WaitingForPipelineOutputReason

	switch {
	case waitingForPipelineOutput:
		return promiseReconciledPendingCondition("WorksPending"), true
	case workflowRunning:
		return promiseReconciledPendingCondition("WorkflowPending"), true
	case workflowFailed:
		return promiseReconciledFailingCondition(resourceutil.ConfigureWorkflowCompletedFailedReason), true
	case worksPending:
		return promiseReconciledPendingCondition("WorksPending"), true
	case worksFailed:
		return promiseReconciledFailingCondition("WorksFailing"), true
	case workflowDone && worksReady && requirementsMet:
		return promiseReconciledCondition(), true
	}

	return metav1.Condition{}, false
}

func (r *PromiseReconciler) getWorksStatus(ctx context.Context,
	promise *platformv1alpha1.Promise) ([]string,
	[]string,
	[]string,
	[]string,
	error,
) {
	workSelectorLabel := labels.FormatLabels(
		resourceutil.GetWorkLabels(promise.GetName(),
			"",
			"",
			"",
			platformv1alpha1.WorkTypePromise),
	)
	selector, err := labels.Parse(workSelectorLabel)
	if err != nil {
		logging.Error(r.Log, err, "failed parsing Works selector label", "labels", workSelectorLabel)
		return nil, nil, nil, nil, err
	}

	var works platformv1alpha1.WorkList
	err = r.Client.List(ctx, &works, &client.ListOptions{
		Namespace:     promise.GetNamespace(),
		LabelSelector: selector,
	})
	if err != nil {
		logging.Error(r.Log, err, "failed listing works", "labelSelector", workSelectorLabel)
		return nil, nil, nil, nil, err
	}

	var failed, misplaced, ready, pending []string
	for _, work := range works.Items {
		readyCond := meta.FindStatusCondition(work.Status.Conditions, "Ready")
		message := "Pending"
		if readyCond != nil && readyCond.Message != "" {
			message = readyCond.Message
		}
		switch message {
		case "Failing":
			failed = append(failed, work.Name)
		case "Misplaced":
			misplaced = append(misplaced, work.Name)
		case "Pending":
			pending = append(pending, work.Name)
		case "Ready":
			ready = append(ready, work.Name)
		}
	}
	return failed, misplaced, pending, ready, nil
}

func (r *PromiseReconciler) updateWorksSucceededCondition(
	promise *platformv1alpha1.Promise,
	failed,
	pending,
	_,
	misplaced []string,
) bool {
	cond := promise.GetCondition(string(resourceutil.WorksSucceededCondition))
	if len(failed) > 0 {
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "WorksFailing" {
			updateConditionOnPromise(promise, promiseWorksSucceededFailedCondition(failed))
			r.EventRecorder.Eventf(promise, nil, v1.EventTypeWarning, "WorksFailing", "WorksFailing", "Some works associated with this promise has failed: [%s]", strings.Join(failed, ","))
			return true
		}
		return false
	}
	if len(pending) > 0 {
		if cond == nil || cond.Status != metav1.ConditionUnknown {
			updateConditionOnPromise(promise, promiseWorksSucceededUnknownCondition(pending))
			return true
		}
		return false
	}
	if len(misplaced) > 0 {
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "WorksMisplaced" {
			updateConditionOnPromise(promise, promiseWorksSucceededMisplacedCondition(misplaced))
			r.EventRecorder.Eventf(promise, nil, v1.EventTypeWarning, "WorksMisplaced", "WorksMisplaced", "Some works associated with this promise are misplaced: [%s]", strings.Join(misplaced, ","))
			return true
		}
		return false
	}
	if cond == nil || cond.Status != metav1.ConditionTrue {
		updateConditionOnPromise(promise, promiseWorksSucceededStatusCondition())
		r.EventRecorder.Eventf(promise, nil, v1.EventTypeNormal, "WorksSucceeded", "WorksSucceeded", "%s", "All works associated with this promise are ready")
		return true
	}
	return false
}

func (r *PromiseReconciler) updateStatusAfterRequirementsChanged(
	ctx context.Context,
	promise *platformv1alpha1.Promise,
	originalStatus string,
	logger logr.Logger,
) (ctrl.Result, error) {
	if meta.IsStatusConditionFalse(promise.Status.Conditions, platformv1alpha1.PromiseRequirementsFulfilledCondition) {
		// Mark the Promise.Status.Conditions to `Message: "Pending"`
		updateConditionOnPromise(promise, promiseReconciledPendingCondition("RequirementsNotFulfilled"))
	}

	if result, statusUpdateErr := r.updatePromiseStatus(ctx, promise); statusUpdateErr != nil || !result.IsZero() {
		return result, statusUpdateErr
	}

	// If the originalStatus was available, now we have transitioned to an Unavailable or Pending state
	// therefore we need to produce an event to inform of this transition
	if originalStatus == platformv1alpha1.PromiseStatusAvailable {
		msg := "Promise no longer available: Requirements have changed"
		r.EventRecorder.Eventf(promise, nil, "Warning", "Unavailable", "Unavailable", "%s", msg)
		logging.Info(r.Log, msg)
	}

	logging.Warn(logger, "promise requirements changed; requeueing")
	return ctrl.Result{}, nil
}

func (r *PromiseReconciler) reconcileResources(ctx context.Context, logger logr.Logger, promise *platformv1alpha1.Promise,
	rrGVK *schema.GroupVersionKind, originalPromiseAvailability string, originalAvailableCondition *metav1.Condition) (ctrl.Result, error) {
	logging.Debug(logger, "reconciling resource requests", "promiseName", promise.Name)
	if err := r.reconcileAllRRs(ctx, promise, rrGVK); err != nil {
		return ctrl.Result{}, err
	}

	r.EventRecorder.Eventf(promise, nil, "Normal", "ReconcilingResources", "ReconcilingResources", "%s", "Reconciling all resource requests")

	if _, ok := promise.Labels[resourceutil.ReconcileResourcesLabel]; ok {
		return ctrl.Result{}, r.removeReconcileResourcesLabel(ctx, promise)
	}

	logging.Debug(logger, "updating resources last reconciled at generation", "from", promise.Status.Kratix.ResourcesLastReconciledAtGeneration, "to", promise.GetGeneration())
	promise.Status.Kratix.ResourcesLastReconciledAtGeneration = promise.GetGeneration()

	// at the beginning of Promise reconciliation, we set promise availability to unavailable so
	// if reconciliation exits at an earlier point, promise is marked as unavailable
	// here we check if the previous promise.status.status is available
	// and set it back to available before we update the promise status to avoid flickering promise availability.
	// Resource requests back off while the PromiseAvailable condition is False, so a flicker
	// here would delay the resource requests this function has just asked to re-run.
	if originalPromiseAvailability == platformv1alpha1.PromiseStatusAvailable {
		promise.Status.Status = platformv1alpha1.PromiseStatusAvailable
		promise.Status.Kratix.Status = platformv1alpha1.PromiseStatusAvailable
		if originalAvailableCondition != nil {
			updateConditionOnPromise(promise, *originalAvailableCondition)
		}
	}

	return r.updatePromiseStatus(ctx, promise)
}

func (r *PromiseReconciler) nextReconciliation(
	ctx context.Context,
	promise *platformv1alpha1.Promise,
	completedCond *metav1.Condition,
	logger logr.Logger,
) ctrl.Result {
	interval, source := r.resolveReconciliationInterval(ctx, promise, logger)
	requeueAfter := untilNextRun(promise, platformv1alpha1.WorkflowTypePromise, completedCond, interval)
	logging.Info(logger, "scheduling next reconciliation", "reconciliationInterval", interval, "source", source, "requeueAfter", requeueAfter)
	return ctrl.Result{RequeueAfter: requeueAfter}
}

// resolveReconciliationInterval returns a Promise's next reconciliation interval and its source.
func (r *PromiseReconciler) resolveReconciliationInterval(ctx context.Context, promise *platformv1alpha1.Promise, logger logr.Logger) (time.Duration, string) {
	revision, err := latestRevision(ctx, r.Client, promise)
	if err == nil {
		interval, source := revision.ReconciliationInterval(r.ReconciliationInterval)
		return interval, string(source)
	}
	if stderrors.Is(err, errNoLatestPromiseRevisionYet) {
		logging.Debug(logger, "no PromiseRevision marked latest yet; falling back to the Promise's declared interval or the global default", "promise", promise.GetName())
	} else {
		logging.Error(logger, err, "failed to look up the latest PromiseRevision; falling back to the Promise's declared interval or the global default", "promise", promise.GetName())
	}
	if interval := promise.Spec.Workflows.Config.ReconciliationInterval; interval != nil {
		return interval.Duration, "promiseSpec"
	}
	return r.ReconciliationInterval, "globalDefault"
}

func promiseAvailableStatusCondition(lastTransitionTime metav1.Time) metav1.Condition {
	return metav1.Condition{
		Type:               platformv1alpha1.PromiseAvailableConditionType,
		LastTransitionTime: lastTransitionTime,
		Status:             metav1.ConditionTrue,
		Message:            "Ready to fulfil resource requests",
		Reason:             platformv1alpha1.PromiseAvailableConditionTrueReason,
	}
}

func promiseUnavailableStatusCondition() metav1.Condition {
	return metav1.Condition{
		Type:               platformv1alpha1.PromiseAvailableConditionType,
		LastTransitionTime: metav1.Time{Time: time.Now()},
		Status:             metav1.ConditionFalse,
		Message:            "Cannot fulfil resource requests",
		Reason:             platformv1alpha1.PromiseAvailableConditionFalseReason,
	}
}

func promiseAvailablePausedStatusCondition() metav1.Condition {
	return metav1.Condition{
		Type:               platformv1alpha1.PromiseAvailableConditionType,
		LastTransitionTime: metav1.Time{Time: time.Now()},
		Status:             metav1.ConditionFalse,
		Message:            "Paused",
		Reason:             resourceutil.PausedReconciliationReason,
	}
}

func promiseAvailableSuspendedStatusCondition() metav1.Condition {
	return metav1.Condition{
		Type:               platformv1alpha1.PromiseAvailableConditionType,
		LastTransitionTime: metav1.Time{Time: time.Now()},
		Status:             metav1.ConditionFalse,
		Message:            "Suspended",
		Reason:             resourceutil.WorkflowSuspendedReason,
	}
}

func promiseWorksSucceededStatusCondition() metav1.Condition {
	return metav1.Condition{
		Type:               platformv1alpha1.PromiseWorksSucceededCondition,
		LastTransitionTime: metav1.Time{Time: time.Now()},
		Status:             metav1.ConditionTrue,
		Message:            "All works associated with this promise are ready",
		Reason:             "WorksSucceeded",
	}
}

func promiseWorksSucceededUnknownCondition(pendingWorks []string) metav1.Condition {
	return metav1.Condition{
		Type:               platformv1alpha1.PromiseWorksSucceededCondition,
		LastTransitionTime: metav1.Time{Time: time.Now()},
		Status:             metav1.ConditionUnknown,
		Message:            fmt.Sprintf("Some works associated with this promise are not ready: %s", pendingWorks),
		Reason:             "WorksPending",
	}
}

func promiseWorksSucceededFailedCondition(failedWorks []string) metav1.Condition {
	return metav1.Condition{
		Type:               platformv1alpha1.PromiseWorksSucceededCondition,
		LastTransitionTime: metav1.Time{Time: time.Now()},
		Status:             metav1.ConditionFalse,
		Message:            fmt.Sprintf("Some works associated with this promise are not ready: %s", failedWorks),
		Reason:             "WorksFailing",
	}
}

func promiseWorksSucceededMisplacedCondition(misplacedWorks []string) metav1.Condition {
	return metav1.Condition{
		Type:               platformv1alpha1.PromiseWorksSucceededCondition,
		LastTransitionTime: metav1.Time{Time: time.Now()},
		Status:             metav1.ConditionFalse,
		Message:            fmt.Sprintf("Some works associated with this promise are misplaced: %s", misplacedWorks),
		Reason:             "WorksMisplaced",
	}
}

func promiseReconciledFailingCondition(reason string) metav1.Condition {
	return metav1.Condition{
		Type:               platformv1alpha1.PromiseReconciledCondition,
		LastTransitionTime: metav1.Time{Time: time.Now()},
		Status:             metav1.ConditionFalse,
		Message:            "Failing",
		Reason:             reason,
	}
}

func promiseReconciledPendingCondition(reason string) metav1.Condition {
	return metav1.Condition{
		Type:               platformv1alpha1.PromiseReconciledCondition,
		LastTransitionTime: metav1.Time{Time: time.Now()},
		Status:             metav1.ConditionUnknown,
		Message:            "Pending",
		Reason:             reason,
	}
}

func promiseReconciledPausedCondition() metav1.Condition {
	return metav1.Condition{
		Type:               platformv1alpha1.PromiseReconciledCondition,
		LastTransitionTime: metav1.Time{Time: time.Now()},
		Status:             metav1.ConditionUnknown,
		Message:            "Paused",
		Reason:             resourceutil.PausedReconciliationReason,
	}
}

func promiseReconciledSuspendedCondition() metav1.Condition {
	return metav1.Condition{
		Type:               platformv1alpha1.PromiseReconciledCondition,
		LastTransitionTime: metav1.Time{Time: time.Now()},
		Status:             metav1.ConditionUnknown,
		Message:            "Suspended",
		Reason:             resourceutil.WorkflowSuspendedReason,
	}
}

func promiseReconciledCondition() metav1.Condition {
	return metav1.Condition{
		Type:               platformv1alpha1.PromiseReconciledCondition,
		LastTransitionTime: metav1.Time{Time: time.Now()},
		Status:             metav1.ConditionTrue,
		Message:            "Reconciled",
		Reason:             "Reconciled",
	}
}

func (r *PromiseReconciler) refreshRequirementsStatus(ctx context.Context, promise *platformv1alpha1.Promise) bool {
	previousRequiredPromises := promise.Status.RequiredPromises
	if len(promise.Spec.RequiredPromises) == 0 && len(previousRequiredPromises) == 0 {
		return false
	}

	latestCondition, latestRequirements, eventMsg := r.evaluateRequirements(ctx, promise)

	requirementsFieldChanged := updateRequirementsStatusOnPromise(promise, promise.Status.RequiredPromises, latestRequirements)
	conditionsFieldChanged := updateConditionOnPromise(promise, latestCondition)

	if conditionsFieldChanged {
		r.publishRequirementsEvent(promise, latestCondition, eventMsg)
	}

	return conditionsFieldChanged || requirementsFieldChanged
}

func shouldReconcileResources(promise *platformv1alpha1.Promise) bool {
	if promise.Labels != nil && promise.Labels[resourceutil.ReconcileResourcesLabel] == "true" {
		return true
	}

	if promise.GetGeneration() != promise.Status.Kratix.ResourcesLastReconciledAtGeneration && promise.GetGeneration() != 1 {
		return true
	}
	return false
}

func (r *PromiseReconciler) markLatestGenerationAsObserved(ctx context.Context, promise *platformv1alpha1.Promise, logger logr.Logger) (ctrl.Result, error) {
	logging.Debug(logger, "updating observed generation", "from", promise.Status.ObservedGeneration, "to", promise.GetGeneration())
	observedGenerationPatch := fmt.Sprintf(`{"status":{"observedGeneration":%d}}`, promise.GetGeneration())
	return ctrl.Result{}, r.Client.Status().Patch(ctx, promise, client.RawPatch(types.MergePatchType, []byte(observedGenerationPatch)))
}

func setV1Status(promise *platformv1alpha1.Promise) bool {
	if !promise.DeletionTimestamp.IsZero() {
		return false
	}

	conditionsChanged := setV1Conditions(promise)
	if promise.Status.Kratix.ResourcesLastReconciledAtGeneration == 0 && promise.GetGeneration() > 0 {
		// Before this field existed, status.observedGeneration recorded when all resource
		// requests were last reconciled, so Promises created before the upgrade start from it.
		promise.Status.Kratix.ResourcesLastReconciledAtGeneration = max(promise.Status.ObservedGeneration, 1)
		return true
	}
	return conditionsChanged
}

func setV1Conditions(promise *platformv1alpha1.Promise) bool {
	ready, reconciling, stalled := kstatus.ConditionsForPromise(kstatus.PromiseState{
		Generation:         promise.GetGeneration(),
		ObservedGeneration: promise.Status.ObservedGeneration,
		Conditions:         promise.Status.Conditions,
	})

	conditionsChanged := kstatus.ConditionsChanged(promise.Status.Conditions, ready, reconciling, stalled)
	if conditionsChanged {
		meta.SetStatusCondition(&promise.Status.Conditions, ready)
		meta.SetStatusCondition(&promise.Status.Conditions, reconciling)
		meta.SetStatusCondition(&promise.Status.Conditions, stalled)
	}
	return conditionsChanged
}

func (r *PromiseReconciler) removeReconcileResourcesLabel(ctx context.Context, promise *platformv1alpha1.Promise) error {
	delete(promise.Labels, resourceutil.ReconcileResourcesLabel)
	if err := r.Client.Update(ctx, promise); err != nil {
		return err
	}
	return nil
}

func (r *PromiseReconciler) removeManualReconciliationLabel(ctx context.Context, promise *platformv1alpha1.Promise) error {
	delete(promise.Labels, resourceutil.ManualReconciliationLabel)
	return r.Client.Update(ctx, promise)
}

func updateConditionOnPromise(promise *platformv1alpha1.Promise, latestCondition metav1.Condition) bool {
	return meta.SetStatusCondition(&promise.Status.Conditions, latestCondition)
}

func updateRequirementsStatusOnPromise(promise *platformv1alpha1.Promise, oldReqs, newReqs []platformv1alpha1.RequiredPromiseStatus) bool {
	if len(oldReqs)+len(newReqs) == 0 || reflect.DeepEqual(oldReqs, newReqs) {
		return false
	}

	promise.Status.RequiredPromises = newReqs
	return true
}

// publishRequirementsEvent announces the requirements condition once, when it changes.
// The reason comes off the condition so each outcome keeps its own event reason.
func (r *PromiseReconciler) publishRequirementsEvent(promise *platformv1alpha1.Promise, condition metav1.Condition, eventMsg string) {
	if condition.Status == metav1.ConditionTrue {
		if len(promise.Spec.RequiredPromises) > 0 {
			r.EventRecorder.Eventf(promise, nil, v1.EventTypeNormal, "RequirementsFulfilled", "RequirementsFulfilled", "All required promises are available")
		}
		return
	}
	r.EventRecorder.Eventf(promise, nil, v1.EventTypeNormal, condition.Reason, condition.Reason, "%s", eventMsg)
}

// evaluateRequirements returns the requirements condition, each requirement's status, and
// the event message describing every requirement that is not fulfilled.
func (r *PromiseReconciler) evaluateRequirements(ctx context.Context, promise *platformv1alpha1.Promise) (metav1.Condition, []platformv1alpha1.RequiredPromiseStatus, string) {
	condition := metav1.Condition{
		Type:               platformv1alpha1.PromiseRequirementsFulfilledCondition,
		Status:             metav1.ConditionTrue,
		Reason:             "RequirementsInstalled",
		Message:            "Requirements fulfilled",
		LastTransitionTime: metav1.NewTime(time.Now()),
	}

	var requirements []platformv1alpha1.RequiredPromiseStatus
	var unfulfilled []string
	for _, req := range promise.Spec.RequiredPromises {
		status, msg := r.evaluateRequirement(ctx, promise, req, &condition)
		requirements = append(requirements, status)
		if msg != "" {
			unfulfilled = append(unfulfilled, msg)
		}
	}

	return condition, requirements, strings.Join(unfulfilled, "; ")
}

func (r *PromiseReconciler) setPromiseStatusToAvailable(ctx context.Context, promise *platformv1alpha1.Promise, logger logr.Logger) (ctrl.Result, error) {
	promise.Status.Status = platformv1alpha1.PromiseStatusAvailable
	promise.Status.Kratix.Status = platformv1alpha1.PromiseStatusAvailable
	timestamp := metav1.Time{Time: time.Now()}

	promise.Status.LastAvailableTime = &timestamp
	promise.Status.Kratix.LastAvailableTime = &timestamp
	logging.Info(logger, "promise status set to Available")
	updateConditionOnPromise(promise, promiseAvailableStatusCondition(timestamp))

	r.EventRecorder.Eventf(promise, nil, "Normal", "Available", "Available", "Promise is available")
	return r.updatePromiseStatus(ctx, promise)
}

// evaluateRequirement returns the requirement's status and, when it is not fulfilled, a
// message describing why, for the single event published once the condition changes.
func (r *PromiseReconciler) evaluateRequirement(ctx context.Context, promise *platformv1alpha1.Promise, req platformv1alpha1.RequiredPromise, condition *metav1.Condition) (platformv1alpha1.RequiredPromiseStatus, string) {
	required := &platformv1alpha1.Promise{}
	err := r.Client.Get(ctx, types.NamespacedName{Name: req.Name}, required)

	var state string
	var msg string
	switch {
	case apierrors.IsNotFound(err):
		state = requirementStateNotInstalled
		updateConditionNotFulfilled(condition, platformv1alpha1.PromiseRequirementsNotInstalledReason, "Requirements not fulfilled")
		msg = fmt.Sprintf("Required Promise %s not installed or unknown state", req.Name)

	case err != nil:
		state = requirementUnknownInstallationState
		updateConditionNotFulfilled(condition, platformv1alpha1.PromiseRequirementsNotInstalledReason, "Unable to determine if requirements are fulfilled")
		msg = fmt.Sprintf("Required Promise %s not installed or unknown state", required.Name)

	default:
		var reason string
		state, reason = r.evaluateRequirementAgainstRevisions(ctx, req, required)
		if reason != "" {
			updateConditionNotFulfilled(condition, reason, "Requirements not fulfilled")
			msg = fmt.Sprintf("Waiting for required Promise %s: %s", required.Name, state)
		}

		r.markRequiredPromiseAsRequired(ctx, req.Version, promise, required)
	}

	return platformv1alpha1.RequiredPromiseStatus{
		Name:    req.Name,
		Version: req.Version,
		State:   state,
	}, msg
}

func (r *PromiseReconciler) reconcileDependenciesAndPromiseWorkflows(o opts, promise *platformv1alpha1.Promise, unstructuredPromise *unstructured.Unstructured,
	storedStatus *platformv1alpha1.PromiseStatus,
) (bool, *ctrl.Result, error) {
	// A Promise written as v1 schedules its dependencies through a manifests step, so the Work from
	// its v1alpha1 dependencies is no longer needed.
	if isWrittenAsV1(promise) {
		if err := r.removeV1alpha1DependenciesWork(o, promise); err != nil {
			return false, nil, err
		}
		stop, err := r.reconcilePromiseSteps(o, promise, unstructuredPromise, storedStatus)
		return stop, nil, err
	}

	if len(promise.Spec.Dependencies) > 0 {
		logging.Debug(o.logger, "applying static dependencies", "promise", promise.GetName())
		if err := r.applyWorkForStaticDependencies(o, promise); err != nil {
			logging.Error(o.logger, err, "error creating Works")
			return false, nil, err
		}
	}

	if len(promise.Spec.Dependencies) == 0 {
		err := r.removeV1alpha1DependenciesWork(o, promise)
		if err != nil {
			return false, nil, err
		}
	}

	pipelineCount := r.getWorkflowsCount(promise)

	if pipelineCount == 0 {
		if promise.Labels[resourceutil.ManualReconciliationLabel] == "true" {
			return false, nil, r.removeManualReconciliationLabel(o.ctx, promise)
		}

		if changed := promise.ClearPipelineExecutionStatus(); changed {
			return false, nil, r.Client.Status().Update(o.ctx, promise)
		}

		return false, nil, nil
	}

	if requeue, err := r.ensureKratixWorkflowStatusIsSetup(promise); err != nil || requeue {
		return requeue, nil, err
	}

	if promise.Labels == nil {
		promise.Labels = make(map[string]string)
	}

	logging.Debug(o.logger, "Promise contains workflows.promise.configure; reconciling workflows")

	completedCond := promise.GetCondition(string(resourceutil.ConfigureWorkflowCompletedCondition))

	reconciliationInterval, _ := r.resolveReconciliationInterval(o.ctx, promise, o.logger)
	forcePipelineRun := passedReconciliationInterval(completedCond, reconciliationInterval, r.ReconcileAfterFailure) &&
		promise.Labels[resourceutil.WorkflowRunFromStartLabel] != "true"

	reconciledCond := promise.GetCondition(string(resourceutil.ReconciledCondition))
	promiseSpecChanged := promise.Status.Kratix.Workflows["configure"].SuspendedGeneration != 0 && promise.GetGeneration() > promise.Status.Kratix.Workflows["configure"].SuspendedGeneration

	if restarted, err := r.restartOnReconciliationInterval(o.ctx, o.logger, promise, completedCond, forcePipelineRun); restarted || err != nil {
		return restarted, nil, err
	}

	resumedFromPause := reconciledCond != nil && reconciledCond.Status == metav1.ConditionUnknown && reconciledCond.Reason == resourceutil.PausedReconciliationReason
	if resumedFromPause {
		logging.Info(o.logger, "Promise unpaused; forcing reconciliation")
		promise.Labels[resourceutil.ReconcileResourcesLabel] = "true"
		if err := ensureWorkflowRunsFromStart(o.ctx, r.Client, promise); err != nil {
			return true, nil, err
		}
		updateConditionOnPromise(promise, promiseReconciledPendingCondition("Unpaused"))
		result, err := r.updatePromiseStatus(o.ctx, promise)
		return true, &result, err
	}

	if shouldRequeue, result, suspendErr := r.reconcileSuspendedWorkflow(o, promise,
		promiseSpecChanged); shouldRequeue || result != nil || suspendErr != nil {

		return shouldRequeue, result, suspendErr
	}

	pipelineResources, err := promise.GeneratePromisePipelines(platformv1alpha1.WorkflowActionConfigure, o.logger)
	if err != nil {
		return false, nil, err
	}

	jobOpts := workflow.NewOpts(o.ctx, o.client, r.EventRecorder, o.logger, unstructuredPromise, pipelineResources, "promise", r.NumberOfJobsToKeep, promise.PromiseWorkflowNamespace())
	jobOpts.SetAPIReader(r.APIReader)

	logging.Debug(o.logger, "reconciling configure workflow")
	passiveRequeue, err := reconcileConfigure(jobOpts)
	if err != nil {
		return false, nil, err
	}

	if passiveRequeue {
		return true, nil, nil
	}

	return false, nil, nil
}

func (r *PromiseReconciler) reconcileSuspendedWorkflow(
	o opts,
	promise *platformv1alpha1.Promise,
	promiseSpecChanged bool,
) (bool, *ctrl.Result, error) {
	var result *ctrl.Result

	if notWorkflowSuspended(promise) {
		return false, result, nil
	}

	// suspended label with no delete pipeline status means suspend comes from the configure workflow
	deleteWorkflowStarted := len(promise.Status.Kratix.Workflows["delete"].Pipelines) > 0
	if !promise.DeletionTimestamp.IsZero() && !deleteWorkflowStarted {
		logging.Info(o.logger, "promise is being deleted while its configure workflow is suspended; "+
			"removing the workflow-suspended label so we can proceed with delete")
		delete(promise.Labels, platformv1alpha1.WorkflowSuspendedLabel)
		return true, result, r.Client.Update(o.ctx, promise)
	}

	if isManualReconcile(promise) || promiseSpecChanged {
		promise.Labels[resourceutil.WorkflowRunFromStartLabel] = "true"
		if promiseSpecChanged {
			logging.Info(o.logger, "Promise spec changed while suspended; forcing reconciliation", "generation", promise.GetGeneration(), "observedGeneration", promise.Status.ObservedGeneration)
		}
		delete(promise.Labels, platformv1alpha1.WorkflowSuspendedLabel)
		if err := r.Client.Update(o.ctx, promise); err != nil {
			return true, result, err
		}
		updatedPromise := &platformv1alpha1.Promise{}
		if err := r.Client.Get(o.ctx, client.ObjectKeyFromObject(promise), updatedPromise); err != nil {
			return true, result, err
		}
		resetPromiseWorkflowPipelinesToPending(updatedPromise)
		return true, result, r.Client.Status().Update(o.ctx, updatedPromise)
	}

	msg := fmt.Sprintf("'%s' label set to 'true' for promise; skipping reconciliation", platformv1alpha1.WorkflowSuspendedLabel)
	logging.Info(r.Log, msg)

	retryAtTime, err := nextRetryAt(*promise)
	if err != nil {
		return true, result, err
	}

	var shouldRequeue = true

	if !retryAtTime.IsZero() {
		if retryAtTime.Before(time.Now()) {
			logging.Info(o.logger, "the recorded NextRetryAt time has been reached, "+
				"removing the workflow-suspended label", "retryAtTime", retryAtTime)
			delete(promise.Labels, platformv1alpha1.WorkflowSuspendedLabel)
			return true, result, r.Client.Update(o.ctx, promise)
		}

		shouldRequeue = false
		requeueAfterDuration := time.Until(retryAtTime)

		result = &ctrl.Result{RequeueAfter: requeueAfterDuration}

		logging.Info(r.Log, "scheduling next reconciliation", "retryAfter", retryAtTime, "requeueAfter", requeueAfterDuration)
	}

	return shouldRequeue, result, r.setWorkflowSuspendedStatusCondition(o.ctx, promise, msg)
}

// Either its not set, or its changed, either number of pipelines has changed, or names have changed
func (r *PromiseReconciler) ensureKratixWorkflowStatusIsSetup(promise *platformv1alpha1.Promise) (bool, error) {
	if len(promise.Status.Kratix.Workflows["configure"].Pipelines) != len(promise.Spec.Workflows.Promise.Configure) {
		setNewPipelineStatus(promise)
		return true, r.Client.Status().Update(context.Background(), promise)
	}

	for i, pipelineStatus := range promise.Status.Kratix.Workflows["configure"].Pipelines {
		if pipelineStatus.Name != promise.Spec.Workflows.Promise.Configure[i].GetName() {
			setNewPipelineStatus(promise)
			return true, r.Client.Status().Update(context.Background(), promise)
		}
	}

	return false, nil
}

func setNewPipelineStatus(promise *platformv1alpha1.Promise) {
	workflowPipelinesStatus := []platformv1alpha1.WorkflowPipelineStatus{}
	for _, pipeline := range promise.Spec.Workflows.Promise.Configure {
		workflowPipelinesStatus = append(workflowPipelinesStatus, platformv1alpha1.WorkflowPipelineStatus{
			Name:               pipeline.GetName(),
			Phase:              platformv1alpha1.WorkflowPhasePending,
			LastTransitionTime: metav1.NewTime(time.Now()),
		})
	}
	if promise.Status.Kratix.Workflows == nil {
		promise.Status.Kratix.Workflows = platformv1alpha1.WorkflowStatuses{}
	}
	promise.Status.Kratix.Workflows["configure"] = platformv1alpha1.WorkflowStatus{Pipelines: workflowPipelinesStatus}
}

// reconcileAllRRs reruns only requests on the revision this spec change wrote; requests pinned
// to other versions would produce the same output. The reconcile-resources label reruns all.
func (r *PromiseReconciler) reconcileAllRRs(ctx context.Context, promise *platformv1alpha1.Promise, rrGVK *schema.GroupVersionKind) error {
	rrs := &unstructured.UnstructuredList{}
	rrListGVK := *rrGVK
	rrListGVK.Kind = rrListGVK.Kind + "List"
	rrs.SetGroupVersionKind(rrListGVK)
	err := r.Client.List(ctx, rrs)
	if err != nil {
		return err
	}

	rerunAll := promise.Labels[resourceutil.ReconcileResourcesLabel] == "true"
	var bindings map[string][]platformv1alpha1.ResourceBinding
	if !rerunAll {
		if bindings, err = r.resourceBindingsByResource(ctx, promise); err != nil {
			return err
		}
	}
	version := revisionVersion(promise)

	for _, rr := range rrs.Items {
		if !rerunAll && !resolvesToVersion(&rr, bindings, version) {
			continue
		}
		newLabels := rr.GetLabels()
		if newLabels == nil {
			newLabels = make(map[string]string)
		}
		newLabels[resourceutil.WorkflowRunFromStartLabel] = "true"
		rr.SetLabels(newLabels)
		if err := r.Client.Update(ctx, &rr); err != nil {
			return err
		}
	}
	return nil
}

func (r *PromiseReconciler) resourceBindingsByResource(ctx context.Context, promise *platformv1alpha1.Promise) (map[string][]platformv1alpha1.ResourceBinding, error) {
	list := &platformv1alpha1.ResourceBindingList{}
	if err := r.Client.List(ctx, list, &client.ListOptions{
		LabelSelector: labels.SelectorFromSet(platformv1alpha1.GenerateSharedLabelsForPromise(promise.GetName())),
	}); err != nil {
		return nil, err
	}
	bindings := map[string][]platformv1alpha1.ResourceBinding{}
	for _, b := range list.Items {
		key := b.GetNamespace() + "/" + b.GetLabels()[platformv1alpha1.ResourceNameLabel]
		bindings[key] = append(bindings[key], b)
	}
	return bindings, nil
}

// resolvesToVersion follows fetchRevision's choice of revision for a request. A request with
// several Bindings cannot resolve a revision at all, so it is rerun to surface that error.
func resolvesToVersion(rr *unstructured.Unstructured, bindings map[string][]platformv1alpha1.ResourceBinding, version string) bool {
	matching := bindings[rr.GetNamespace()+"/"+resourceNameLabelValue(rr.GetName())]
	if len(matching) > 1 {
		return true
	}

	desired := resourceutil.GetStatus(rr, resourcePromiseVersionStatus)
	if len(matching) == 1 {
		desired = matching[0].Spec.Version
	}
	return desired == "" || desired == LatestVersion || desired == version
}

// revisionVersion is the version of the PromiseRevision that holds the Promise's current spec.
func revisionVersion(promise *platformv1alpha1.Promise) string {
	if version := promise.Labels[platformv1alpha1.PromiseVersionLabel]; version != "" {
		return version
	}
	return platformv1alpha1.PlaceholderPromiseVersion
}

func (r *PromiseReconciler) ensureDynamicControllerIsStarted(promise *platformv1alpha1.Promise, rrCRD *apiextensionsv1.CustomResourceDefinition, rrGVK *schema.GroupVersionKind, canCreateResources *bool, logger logr.Logger) error {
	controllerName := promise.GetDynamicControllerName(logger)

	// The Dynamic Controller needs to be started once and only once.
	if r.dynamicControllerHasAlreadyStarted(promise, logger) {
		dynamicController := r.StartedDynamicControllers[controllerName]
		logging.Debug(logger, "reusing existing dynamic controller", "controllerName", controllerName, "watchStopped", dynamicController.WatchStopped)
		dynamicController.GVK = rrGVK
		dynamicController.CRD = rrCRD
		dynamicController.Client = r.Client
		dynamicController.Scheme = r.Scheme
		dynamicController.PromiseIdentifier = promise.GetName()
		dynamicController.Log = r.Log.WithName(promise.GetName())
		dynamicController.UID = string(promise.GetUID())[0:5]
		dynamicController.CanCreateResources = canCreateResources
		dynamicController.EventRecorder = r.Manager.GetEventRecorder("ResourceRequestController")
		dynamicController.NumberOfJobsToKeep = r.NumberOfJobsToKeep
		dynamicController.ReconciliationInterval = r.ReconciliationInterval
		dynamicController.ReconcileAfterFailure = r.ReconcileAfterFailure
		dynamicController.ResourceBindingPinned = r.ResourceBindingPinned
		dynamicController.DryRunEnabled = r.DryRunEnabled

		if dynamicController.WatchStopped {
			logging.Debug(logger, "restarting dynamic controller watch", "controllerName", controllerName, "gvk", dynamicController.GVK.String())
			if err := r.restartDynamicControllerWatch(dynamicController); err != nil {
				return err
			}
		}

		return nil
	}
	logging.Info(logger, "starting dynamic controller")

	//temporary fix until https://github.com/kubernetes-sigs/controller-runtime/issues/1884 is resolved
	//once resolved, delete dynamic controller rather than disable
	dynamicResourceRequestController := &DynamicResourceRequestController{
		Client:                 r.Client,
		APIReader:              r.APIReader,
		Scheme:                 r.Scheme,
		GVK:                    rrGVK,
		CRD:                    rrCRD,
		PromiseIdentifier:      promise.GetName(),
		Log:                    r.Log.WithName(promise.GetName()),
		UID:                    string(promise.GetUID())[0:5],
		WatchStopped:           false,
		CanCreateResources:     canCreateResources,
		NumberOfJobsToKeep:     r.NumberOfJobsToKeep,
		ReconciliationInterval: r.ReconciliationInterval,
		ReconcileAfterFailure:  r.ReconcileAfterFailure,
		EventRecorder:          r.Manager.GetEventRecorder("ResourceRequestController"),
		ResourceBindingPinned:  r.ResourceBindingPinned,
		DryRunEnabled:          r.DryRunEnabled,
	}

	unstructuredCRD := &unstructured.Unstructured{}
	unstructuredCRD.SetGroupVersionKind(*rrGVK)

	dynamicController, err := ctrl.NewControllerManagedBy(r.Manager).
		For(unstructuredCRD).
		Watches(
			&batchv1.Job{},
			handler.EnqueueRequestsFromMapFunc(r.jobEventHandler(promise)),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				// Only watch Jobs that are managed by Kratix
				labels := obj.GetLabels()
				return labels != nil && labels[platformv1alpha1.ManagedByLabel] == platformv1alpha1.ManagedByLabelValue
			})),
		).
		Watches(
			&platformv1alpha1.Work{},
			handler.EnqueueRequestsFromMapFunc(WorkToResourceRequest(promise.GetName())),
		).
		Watches(
			&platformv1alpha1.WorkPlacement{},
			handler.EnqueueRequestsFromMapFunc(WorkPlacementToResourceRequest(r.Client, promise.GetName())),
		).
		Watches(
			&platformv1alpha1.ResourceBinding{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				resourceBinding := obj.(*platformv1alpha1.ResourceBinding)
				rrName, labelExists := resourceBinding.Labels[platformv1alpha1.ResourceNameLabel]
				if !labelExists || resourceBinding.Labels[platformv1alpha1.PromiseNameLabel] != promise.GetName() {
					return nil
				}

				return []reconcile.Request{{
					NamespacedName: types.NamespacedName{
						Namespace: resourceBinding.Namespace,
						Name:      rrName,
					},
				}}
			})).
		Build(dynamicResourceRequestController)
	if err != nil {
		return err
	}

	dynamicResourceRequestController.Controller = dynamicController
	r.StartedDynamicControllers[controllerName] = dynamicResourceRequestController
	return nil
}

func (r *PromiseReconciler) dynamicControllerHasAlreadyStarted(promise *platformv1alpha1.Promise, logger logr.Logger) bool {
	_, ok := r.StartedDynamicControllers[promise.GetDynamicControllerName(logger)]
	return ok
}

func (r *PromiseReconciler) stopDynamicControllerForDeletedPromise(ctx context.Context, promise *platformv1alpha1.Promise, logger logr.Logger) error {
	controllerName := promise.GetDynamicControllerName(logger)
	dynamicController, exists := r.StartedDynamicControllers[controllerName]
	if !exists {
		return nil
	}

	if dynamicController.WatchStopped {
		logging.Debug(logger, "dynamic controller watch already stopped", "controllerName", controllerName, "gvk", dynamicController.GVK.String())
		return nil
	}

	informerObject := &unstructured.Unstructured{}
	informerObject.SetGroupVersionKind(*dynamicController.GVK)
	if err := r.Manager.GetCache().RemoveInformer(ctx, informerObject); err != nil {
		var errResourceNotCached *ctrlcache.ErrResourceNotCached
		if stderrors.As(err, &errResourceNotCached) {
			logging.Debug(logger, "dynamic controller informer already absent", "gvk", dynamicController.GVK.String())
		} else {
			return err
		}
	}

	dynamicController.WatchStopped = true
	logging.Debug(logger, "dynamic controller watch stopped", "controllerName", controllerName, "gvk", dynamicController.GVK.String())
	return nil
}

func (r *PromiseReconciler) restartDynamicControllerWatch(dynamicController *DynamicResourceRequestController) error {
	informerObject := &unstructured.Unstructured{}
	informerObject.SetGroupVersionKind(*dynamicController.GVK)
	if err := dynamicController.Controller.Watch(
		source.Kind(r.Manager.GetCache(), informerObject, &handler.TypedEnqueueRequestForObject[*unstructured.Unstructured]{}),
	); err != nil {
		return err
	}

	dynamicController.WatchStopped = false
	return nil
}

// WorkToResourceRequest maps a Work of the promise's resource to that resource, in the namespace
// the resource lives in rather than the pipeline namespace the Work may be in.
func WorkToResourceRequest(promiseName string) handler.MapFunc {
	return func(_ context.Context, obj client.Object) []reconcile.Request {
		work := obj.(*platformv1alpha1.Work)
		rrName, labelExists := work.Labels[platformv1alpha1.ResourceNameLabel]
		if !labelExists || work.Labels[platformv1alpha1.PromiseNameLabel] != promiseName {
			return nil
		}
		if work.Labels[platformv1alpha1.DryRunSummaryLabel] == "true" {
			return nil
		}

		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{
				Namespace: workResourceNamespace(work),
				Name:      rrName,
			},
		}}
	}
}

// WorkPlacementToResourceRequest enqueues the resource request a WorkPlacement of the promise
// belongs to, so adding or removing a placement recomputes its expected health records.
func WorkPlacementToResourceRequest(reader client.Reader, promiseName string) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		placement := obj.(*platformv1alpha1.WorkPlacement)
		if placement.Spec.PromiseName != promiseName || placement.Spec.ResourceName == "" {
			return nil
		}
		// Read the parent Work, not the Promise: the mapper outlives Promise updates.
		namespace := placement.Namespace
		work := &platformv1alpha1.Work{}
		workKey := types.NamespacedName{Namespace: placement.Namespace, Name: placement.Labels[workLabelKey]}
		if err := reader.Get(ctx, workKey, work); err == nil {
			namespace = workResourceNamespace(work)
		}
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{Namespace: namespace, Name: placement.Spec.ResourceName},
		}}
	}
}

// jobEventHandler creates a handler that processes Job events and triggers reconciliation
// of the associated resource when Jobs change status or are deleted.
func (r *PromiseReconciler) jobEventHandler(promise *platformv1alpha1.Promise) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		job := obj.(*batchv1.Job)

		// Extract resource information from Job annotations
		annotations := job.GetAnnotations()
		resourceNamespace, hasNamespace := annotations[platformv1alpha1.JobResourceNamespaceAnnotation]
		resourceName, hasName := annotations[platformv1alpha1.JobResourceNameAnnotation]
		_, hasKind := annotations[platformv1alpha1.JobResourceKindAnnotation]
		_, hasAPIVersion := annotations[platformv1alpha1.JobResourceAPIVersionAnnotation]

		// Only process Jobs that have the required annotations
		if !hasNamespace || !hasName || !hasKind || !hasAPIVersion {
			return nil
		}

		// Check if this Job belongs to a resource managed by this promise
		jobLabels := job.GetLabels()
		if jobLabels == nil || jobLabels[platformv1alpha1.PromiseNameLabel] != promise.GetName() {
			return nil
		}

		// Only process resource workflow Jobs (not promise workflow Jobs)
		if jobLabels[platformv1alpha1.WorkflowTypeLabel] != string(platformv1alpha1.WorkflowTypeResource) {
			return nil
		}

		// Create a reconcile request for the associated resource
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{
				Namespace: resourceNamespace,
				Name:      resourceName,
			},
		}}
	}
}

// createResourcesForDynamicControllerIfTheyDontExist(ctx, promiseName, logger)
// fetch promise # maybe redundant?
// fetch the promises CRDS
// do the rest as is
func (r *PromiseReconciler) createResourcesForDynamicControllerIfTheyDontExist(ctx context.Context, promise *platformv1alpha1.Promise,
	rrCRD *apiextensionsv1.CustomResourceDefinition, rrGVK *schema.GroupVersionKind, logger logr.Logger) error {
	cr := rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{
			Name: promise.GetControllerResourceName(),
		},
	}

	logging.Debug(logger, "creating/updating cluster role", "clusterRoleName", cr.GetName())
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, &cr, func() error {
		cr.Rules = promise.GenerateFullAccessForRR(rrGVK.Group, rrCRD.Spec.Names.Plural)
		cr.Labels = labels.Merge(cr.Labels, promise.GenerateSharedLabels())
		return nil
	})

	if err != nil {
		return fmt.Errorf("error creating/updating cluster role: %w", err)
	}

	crb := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: promise.GetControllerResourceName(),
		},
	}

	logging.Debug(logger, "creating/updating cluster role binding", "clusterRoleBinding", crb.GetName())
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, crb, func() error {
		crb.RoleRef = rbacv1.RoleRef{
			Kind:     "ClusterRole",
			APIGroup: "rbac.authorization.k8s.io",
			Name:     cr.Name,
		}
		crb.Subjects = []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Namespace: platformv1alpha1.SystemNamespace,
				Name:      "kratix-platform-controller-manager",
			},
		}
		crb.Labels = labels.Merge(crb.Labels, promise.GenerateSharedLabels())
		return nil
	})

	if err != nil {
		return fmt.Errorf("error creating/updating cluster role binding: %w", err)
	}

	if r.PromiseAggregationRolesEnabled {
		if err = r.createPromiseAggregationRoles(ctx, promise, rrGVK.Group, rrCRD.Spec.Names.Plural, logger); err != nil {
			return err
		}
	}

	logging.Info(logger, "finished creating resources for dynamic controller")
	return nil
}

// createPromiseAggregationRoles writes <promise>-promise-view and -edit, labelled so other ClusterRoles can aggregate them.
func (r *PromiseReconciler) createPromiseAggregationRoles(ctx context.Context, promise *platformv1alpha1.Promise,
	group, plural string, logger logr.Logger) error {
	roles := []struct {
		suffix, label string
		verbs         []string
	}{
		{"-promise-view", platformv1alpha1.AggregateToViewLabel, []string{"get", "list", "watch"}},
		{"-promise-edit", platformv1alpha1.AggregateToEditLabel, []string{"get", "list", "watch", "create", "update", "patch", "delete"}},
	}

	for _, role := range roles {
		cr := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: promise.GetName() + role.suffix}}
		logging.Debug(logger, "creating/updating cluster role", "clusterRoleName", cr.GetName())
		_, err := controllerutil.CreateOrUpdate(ctx, r.Client, cr, func() error {
			cr.Rules = []rbacv1.PolicyRule{{APIGroups: []string{group}, Resources: []string{plural}, Verbs: role.verbs}}
			cr.Labels = labels.Merge(cr.Labels, labels.Merge(promise.GenerateSharedLabels(), map[string]string{role.label: "true"}))
			return nil
		})
		if err != nil {
			return fmt.Errorf("error creating/updating cluster role %s: %w", cr.GetName(), err)
		}
	}
	return nil
}

func (r *PromiseReconciler) ensureCRDExists(ctx context.Context, promise *platformv1alpha1.Promise, rrCRD *apiextensionsv1.CustomResourceDefinition, logger logr.Logger) (*ctrl.Result, error) {

	_, err := r.ApiextensionsClient.
		CustomResourceDefinitions().
		Create(ctx, rrCRD, metav1.CreateOptions{})

	if err == nil {
		return &fastRequeue, nil
	}

	if !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("error creating crd: %w", err)
	}

	logging.Debug(logger, "CRD already exists", "crdName", rrCRD.Name)
	existingCRD, err := r.ApiextensionsClient.CustomResourceDefinitions().Get(ctx, rrCRD.GetName(), metav1.GetOptions{})
	if err != nil {
		return nil, err
	}

	existingCRD.Spec.Versions = rrCRD.Spec.Versions
	existingCRD.Spec.Conversion = rrCRD.Spec.Conversion
	existingCRD.Spec.PreserveUnknownFields = rrCRD.Spec.PreserveUnknownFields
	existingCRD.Labels = labels.Merge(existingCRD.Labels, rrCRD.Labels)
	_, err = r.ApiextensionsClient.CustomResourceDefinitions().Update(ctx, existingCRD, metav1.UpdateOptions{})
	if err != nil {
		return nil, err
	}

	version := ""
	for _, v := range rrCRD.Spec.Versions {
		if v.Storage {
			version = v.Name
			break
		}
	}

	statusUpdated, err := r.updateStatus(promise, rrCRD.Spec.Names.Kind, rrCRD.Spec.Group, version)
	if err != nil {
		return nil, err
	}

	if statusUpdated {
		return &fastRequeue, nil
	}

	updatedCRD, err := r.ApiextensionsClient.CustomResourceDefinitions().Get(ctx, rrCRD.GetName(), metav1.GetOptions{})
	if err != nil {
		return nil, err
	}

	for _, cond := range updatedCRD.Status.Conditions {
		if string(cond.Type) == string(apiextensions.Established) && cond.Status == apiextensionsv1.ConditionTrue {
			logging.Debug(logger, "CRD established", "crdName", rrCRD.Name)
			return nil, nil
		}
	}

	logging.Debug(logger, "CRD not yet established", "crdName", rrCRD.Name, "statusConditions", updatedCRD.Status.Conditions)

	return &fastRequeue, nil
}

func (r *PromiseReconciler) updateStatus(promise *platformv1alpha1.Promise, kind, group, version string) (bool, error) {
	apiVersion := strings.ToLower(group + "/" + version)

	if promise.Status.Kind == kind &&
		promise.Status.Kratix.Kind == kind &&
		promise.Status.APIVersion == apiVersion &&
		promise.Status.Kratix.APIVersion == apiVersion {
		return false, nil
	}

	promise.Status.Kind = kind
	promise.Status.Kratix.Kind = kind
	promise.Status.APIVersion = apiVersion
	promise.Status.Kratix.APIVersion = apiVersion
	return true, r.Client.Status().Update(context.TODO(), promise)
}

func (r *PromiseReconciler) deletePromise(o opts, promise *platformv1alpha1.Promise) (ctrl.Result, error) {
	logging.Debug(o.logger, "finalizers existing", "finalizers", promise.GetFinalizers())
	if resourceutil.FinalizersAreDeleted(promise, promiseFinalizers) {
		logging.Debug(o.logger, "finalizers all deleted")
		return ctrl.Result{}, nil
	}

	if controllerutil.ContainsFinalizer(promise, runDeleteWorkflowsFinalizer) {
		if isWrittenAsV1(promise) {
			return r.deleteV1PromiseSteps(o, promise)
		}

		if result, err := r.waitForResourceConfigureJobs(o, promise); result != nil || err != nil {
			return *result, err
		}

		if handled, result, err := r.handleSuspendedDeleteWorkflow(o, promise); handled {
			return result, err
		}

		logging.Info(o.logger, "running promise delete workflows")
		unstructuredPromise, err := promise.ToUnstructured()
		if err != nil {
			return ctrl.Result{}, err
		}
		pipelines, err := promise.GeneratePromisePipelines(platformv1alpha1.WorkflowActionDelete, o.logger)
		if err != nil {
			return ctrl.Result{}, err
		}

		jobOpts := workflow.NewOpts(o.ctx, o.client, r.EventRecorder, o.logger, unstructuredPromise, pipelines, "promise", r.NumberOfJobsToKeep, promise.PromiseWorkflowNamespace())
		jobOpts.SetAPIReader(r.APIReader)

		requeue, err := reconcileDelete(jobOpts)
		// The workflow writes status through the unstructured copy. Sync it back
		// so the writes below do not use a stale resourceVersion.
		synced := &platformv1alpha1.Promise{}
		if convErr := runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredPromise.Object, synced); convErr != nil {
			return ctrl.Result{}, convErr
		}
		*promise = *synced
		if stderrors.Is(err, workflow.ErrDeletePipelineFailed) {
			r.handlePromiseDeletePipelineFailure(o, promise, err)
			logging.Info(o.logger, "promise delete workflow failed; waiting for a manual reconciliation")
			return ctrl.Result{}, nil
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		if requeue {
			return defaultRequeue, nil
		}

		controllerutil.RemoveFinalizer(promise, runDeleteWorkflowsFinalizer)
		if err := r.Client.Update(o.ctx, promise); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	if controllerutil.ContainsFinalizer(promise, removeAllWorkflowJobsFinalizer) {
		logging.Debug(o.logger, "deleting workflow jobs for finalizer", "finalizer", removeAllWorkflowJobsFinalizer)
		err := r.deletePromiseWorkflowJobs(o, promise, removeAllWorkflowJobsFinalizer)
		if err != nil {
			return ctrl.Result{}, err
		}
		return fastRequeue, nil
	}

	if controllerutil.ContainsFinalizer(promise, resourceRequestCleanupFinalizer) {
		logging.Debug(o.logger, "deleting resources for finalizer", "finalizer", resourceRequestCleanupFinalizer)
		err := r.deleteResourceRequests(o, promise)
		if err != nil {
			return ctrl.Result{}, err
		}
		return fastRequeue, nil
	}

	if controllerutil.ContainsFinalizer(promise, revisionCleanupFinalizer) {
		logging.Debug(o.logger, "deleting revision for finalizer", "finalizer", revisionCleanupFinalizer)
		err := r.deleteRevisions(o, promise)
		if err != nil {
			return ctrl.Result{}, err
		}
		return fastRequeue, nil
	}

	if err := r.stopDynamicControllerForDeletedPromise(o.ctx, promise, o.logger); err != nil {
		logging.Error(o.logger, err, "failed to stop dynamic controller watch")
		return defaultRequeue, nil
	}

	if controllerutil.ContainsFinalizer(promise, dynamicControllerDependantResourcesCleanupFinalizer) {
		logging.Debug(o.logger, "deleting dependent resources for finalizer", "finalizer", dynamicControllerDependantResourcesCleanupFinalizer)
		err := r.deleteDynamicControllerAndWorkflowResources(o, promise)
		if err != nil {
			return defaultRequeue, nil //nolint:nilerr // requeue rather than exponential backoff
		}
		return fastRequeue, nil
	}

	if controllerutil.ContainsFinalizer(promise, dependenciesCleanupFinalizer) {
		logging.Debug(o.logger, "deleting work for finalizer", "finalizer", dependenciesCleanupFinalizer)
		err := r.deleteWork(o, promise)
		if err != nil {
			return ctrl.Result{}, err
		}
		return fastRequeue, nil
	}

	if controllerutil.ContainsFinalizer(promise, crdCleanupFinalizer) {
		logging.Debug(o.logger, "deleting CRDs for finalizer", "finalizer", crdCleanupFinalizer)
		err := r.deleteCRDs(o, promise)
		if err != nil {
			return ctrl.Result{}, err
		}
		return fastRequeue, nil
	}

	return fastRequeue, nil
}

func (r *PromiseReconciler) handleSuspendedDeleteWorkflow(o opts, promise *platformv1alpha1.Promise) (bool, ctrl.Result, error) {
	shouldRequeue, result, err := r.reconcileSuspendedWorkflow(o, promise, false)
	if !shouldRequeue && result == nil && err == nil {
		return false, ctrl.Result{}, nil
	}

	if err == nil && promise.GetLabels()[platformv1alpha1.WorkflowSuspendedLabel] == "true" {
		if setErr := r.setDeleteWorkflowSuspendedCondition(o, promise); setErr != nil {
			return true, ctrl.Result{}, setErr
		}
	}
	if result != nil {
		return true, *result, err
	}
	return true, ctrl.Result{}, err
}

func (r *PromiseReconciler) handlePromiseDeletePipelineFailure(o opts, promise *platformv1alpha1.Promise, err error) {
	if !stderrors.Is(err, workflow.ErrDeletePipelineFailed) {
		return
	}
	condition := metav1.Condition{
		Type:               string(resourceutil.DeleteWorkflowCompletedCondition),
		Status:             metav1.ConditionFalse,
		Message:            "The Delete Pipeline has failed",
		Reason:             resourceutil.DeleteWorkflowCompletedFailedReason,
		LastTransitionTime: metav1.NewTime(time.Now()),
	}
	if !updateConditionOnPromise(promise, condition) {
		return
	}
	r.EventRecorder.Eventf(promise, nil, "Warning", "Failed Pipeline", "Failed Pipeline", "%s", "The Delete Pipeline has failed")
	if err := r.Client.Status().Update(o.ctx, promise); err != nil {
		logging.Error(o.logger, err, "failed to update promise status", "promise", promise.GetName())
	}
}

func (r *PromiseReconciler) waitForResourceConfigureJobs(o opts, promise *platformv1alpha1.Promise) (*ctrl.Result, error) {
	jobLabels := map[string]string{
		platformv1alpha1.WorkflowTypeLabel:   string(platformv1alpha1.WorkflowTypeResource),
		platformv1alpha1.WorkflowActionLabel: string(platformv1alpha1.WorkflowActionConfigure),
		platformv1alpha1.PromiseNameLabel:    promise.GetName(),
	}
	selector, err := labels.Parse(labels.FormatLabels(jobLabels))
	if err != nil {
		return nil, err
	}

	jobs := &batchv1.JobList{}
	if err := r.Client.List(o.ctx, jobs, &client.ListOptions{LabelSelector: selector}); err != nil {
		return nil, err
	}

	logging.Debug(o.logger, "found resource configure pipelines", "count", len(jobs.Items))

	if resourceutil.IsThereAPipelineRunning(o.logger, jobs.Items) {
		logging.Info(o.logger, "resource configure pipeline still running; waiting for completion before starting promise delete workflow")
		result := defaultRequeue
		return &result, nil
	}
	return nil, nil
}

func (r *PromiseReconciler) deletePromiseWorkflowJobs(o opts, promise *platformv1alpha1.Promise, finalizer string) error {
	jobGVK := schema.GroupVersionKind{
		Group:   batchv1.SchemeGroupVersion.Group,
		Version: batchv1.SchemeGroupVersion.Version,
		Kind:    "Job",
	}

	jobLabels := map[string]string{
		platformv1alpha1.PromiseNameLabel:  promise.GetName(),
		platformv1alpha1.WorkflowTypeLabel: string(platformv1alpha1.WorkflowTypePromise),
	}

	resourcesRemaining, err := deleteAllResourcesWithKindMatchingLabel(o, &jobGVK, jobLabels)
	if err != nil {
		return err
	}

	if !resourcesRemaining {
		controllerutil.RemoveFinalizer(promise, finalizer)
		if err := r.Client.Update(o.ctx, promise); err != nil {
			return err
		}
	}

	return nil
}

func (r *PromiseReconciler) deleteDynamicControllerAndWorkflowResources(o opts, promise *platformv1alpha1.Promise) error {
	resourcesToDelete := map[schema.GroupVersion][]string{
		rbacv1.SchemeGroupVersion: {"ClusterRoleBinding", "ClusterRole", "RoleBinding", "Role"},
		v1.SchemeGroupVersion:     {"ServiceAccount", "ConfigMap"},
	}

	for gv, toDelete := range resourcesToDelete {
		for _, resource := range toDelete {
			gvk := schema.GroupVersionKind{
				Group:   gv.Group,
				Version: gv.Version,
				Kind:    resource,
			}
			resourcesRemaining, err := deleteAllResourcesWithKindMatchingLabel(o, &gvk, promise.GenerateSharedLabels())
			if err != nil {
				return err
			}

			if resourcesRemaining {
				return nil
			}
		}
	}

	controllerutil.RemoveFinalizer(promise, dynamicControllerDependantResourcesCleanupFinalizer)
	return r.Client.Update(o.ctx, promise)
}

func (r *PromiseReconciler) deleteResourceRequests(o opts, promise *platformv1alpha1.Promise) error {
	rrCRD, rrGVK, err := generateCRDAndGVK(promise, o.logger)
	if err != nil {
		return err
	}

	requestList := &unstructured.UnstructuredList{}
	requestList.SetGroupVersionKind(*rrGVK)
	if isWrittenAsV1(promise) {
		// Another Promise can share the kind, and its CRD may be gone, which a cached List would wait on forever.
		err = r.APIReader.List(o.ctx, requestList, client.MatchingLabels{platformv1alpha1.PromiseNameLabel: promise.GetName()})
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			err = nil
		}
	} else {
		err = o.client.List(o.ctx, requestList)
	}
	if err != nil {
		return err
	}

	if len(requestList.Items) == 0 {
		controllerutil.RemoveFinalizer(promise, resourceRequestCleanupFinalizer)
		return r.Client.Update(o.ctx, promise)
	}

	parentAnnotations := promise.GetAnnotations()
	for i := range requestList.Items {
		rr := &requestList.Items[i]
		if err := ensureTraceAnnotations(o.ctx, o.client, rr, parentAnnotations); err != nil {
			return err
		}
		if err := o.client.Delete(o.ctx, rr, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}

	var canCreateResources bool
	err = r.ensureDynamicControllerIsStarted(promise, rrCRD, rrGVK, &canCreateResources, o.logger)
	if err != nil {
		return err
	}

	return nil
}

func (r *PromiseReconciler) deleteCRDs(o opts, promise *platformv1alpha1.Promise) error {
	_, rrCRD, err := promise.GetAPI()
	if err != nil {
		logging.Error(o.logger, err, "Failed unmarshalling CRD, skipping deletion")
		controllerutil.RemoveFinalizer(promise, crdCleanupFinalizer)
		if err := r.Client.Update(o.ctx, promise); err != nil {
			return err
		}
		return nil
	}

	_, err = r.ApiextensionsClient.CustomResourceDefinitions().Get(o.ctx, rrCRD.GetName(), metav1.GetOptions{})

	if apierrors.IsNotFound(err) {
		controllerutil.RemoveFinalizer(promise, crdCleanupFinalizer)
		return r.Client.Update(o.ctx, promise)
	}

	return r.ApiextensionsClient.
		CustomResourceDefinitions().
		Delete(o.ctx, rrCRD.GetName(), metav1.DeleteOptions{})
}

func (r *PromiseReconciler) deleteRevisions(o opts, promise *platformv1alpha1.Promise) error {
	revisionList := &platformv1alpha1.PromiseRevisionList{}
	if err := o.client.List(o.ctx, revisionList, &client.ListOptions{
		LabelSelector: labels.SelectorFromSet(promise.GenerateSharedLabels()),
	}); err != nil {
		return err
	}

	for i := range revisionList.Items {
		revision := &revisionList.Items[i]
		if err := o.client.Delete(o.ctx, revision, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}

	controllerutil.RemoveFinalizer(promise, revisionCleanupFinalizer)
	return r.Client.Update(o.ctx, promise)
}

func (r *PromiseReconciler) deleteWork(o opts, promise *platformv1alpha1.Promise) error {
	workGVK := schema.GroupVersionKind{
		Group:   platformv1alpha1.GroupVersion.Group,
		Version: platformv1alpha1.GroupVersion.Version,
		Kind:    "Work",
	}

	workList := &unstructured.UnstructuredList{}
	workList.SetGroupVersionKind(workGVK)
	selector := labels.SelectorFromSet(promise.GenerateSharedLabels())
	if err := o.client.List(o.ctx, workList, &client.ListOptions{LabelSelector: selector}); err != nil {
		return err
	}

	if len(workList.Items) == 0 {
		controllerutil.RemoveFinalizer(promise, dependenciesCleanupFinalizer)
		return r.Client.Update(o.ctx, promise)
	}

	parentAnnotations := promise.GetAnnotations()
	for i := range workList.Items {
		work := &workList.Items[i]
		if err := ensureTraceAnnotations(o.ctx, o.client, work, parentAnnotations); err != nil {
			return err
		}
		if err := o.client.Delete(o.ctx, work, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}

	return nil
}

// PromisesRequiringRevision maps a PromiseRevision to the Promises that declare its Promise
// in spec.requiredPromises, so a compound Promise waiting on a version wakes up as soon as
// a revision for it appears. Requirements resolve against revisions, so revisions — not just
// Promises — are an input to the RequirementsFulfilled condition.
func (r *PromiseReconciler) PromisesRequiringRevision(ctx context.Context, obj client.Object) []reconcile.Request {
	promiseName := obj.GetLabels()[platformv1alpha1.PromiseNameLabel]
	if promiseName == "" {
		return nil
	}

	promise := &platformv1alpha1.Promise{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: promiseName}, promise); err != nil {
		if !apierrors.IsNotFound(err) {
			logging.Error(r.Log, err, "failed to get Promise for PromiseRevision", "promise", promiseName)
		}
		return nil
	}

	var requests []reconcile.Request
	for _, req := range promise.Status.RequiredBy {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: req.Promise.Name},
		})
	}
	return requests
}

// promiseForRevision maps a PromiseRevision to its own Promise, read from spec.promiseRef.name.
// That field is `+required` on PromiseRevisionSpec, so the API server guarantees every revision
// has one; PromiseNameLabel carries the same value but, as ordinary metadata, has no such
// guarantee. That makes the spec field the more dependable route, even though nothing - no CEL
// rule, no update check - stops either one from being repointed after creation.
func promiseForRevision(_ context.Context, obj client.Object) []reconcile.Request {
	revision, ok := obj.(*platformv1alpha1.PromiseRevision)
	if !ok {
		return nil
	}

	promiseName := revision.GetPromiseName()
	if promiseName == "" {
		return nil
	}

	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: promiseName}}}
}

// promiseRevisionAnnotationChangedPredicate reports changed reconciliation interval annotations.
func promiseRevisionAnnotationChangedPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool {
			return false
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldValue := e.ObjectOld.GetAnnotations()[platformv1alpha1.ReconciliationIntervalAnnotation]
			newValue := e.ObjectNew.GetAnnotations()[platformv1alpha1.ReconciliationIntervalAnnotation]
			oldDuration, oldErr := time.ParseDuration(oldValue)
			newDuration, newErr := time.ParseDuration(newValue)
			if oldErr != nil && newErr != nil {
				return false
			}
			return oldErr != nil || newErr != nil || oldDuration != newDuration
		},
		DeleteFunc: func(event.DeleteEvent) bool {
			return false
		},
		GenericFunc: func(event.GenericEvent) bool {
			return false
		},
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *PromiseReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1alpha1.Promise{}).
		Owns(&batchv1.Job{}).
		Watches(
			&platformv1alpha1.Promise{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				promise := obj.(*platformv1alpha1.Promise)
				var resources []reconcile.Request
				for _, req := range promise.Status.RequiredBy {
					resources = append(resources, reconcile.Request{NamespacedName: types.NamespacedName{Name: req.Promise.Name}})
				}
				return resources
			}),
		).
		Watches(
			&platformv1alpha1.PromiseRevision{},
			handler.EnqueueRequestsFromMapFunc(r.PromisesRequiringRevision),
		).
		Watches(
			&platformv1alpha1.PromiseRevision{},
			handler.EnqueueRequestsFromMapFunc(promiseForRevision),
			builder.WithPredicates(promiseRevisionAnnotationChangedPredicate()),
		).
		// Reconcile a Promise when one of its Work resources changes.
		// This triggers the Promise reconciliation when a Work resource changes to update the "Reconciled" and
		// "WorksSucceeded" conditions on the Promise's status.
		Watches(
			&platformv1alpha1.Work{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				// Read the Promise name from the Work label that links Work -> Promise.
				work := obj.(*platformv1alpha1.Work)
				promiseName, exists := work.Labels[platformv1alpha1.PromiseNameLabel]

				// Ignore Works where platformv1alpha1.PromiseNameLabel is missing or empty, i.e., Works that are not associated
				// with any Promise.
				if !exists || promiseName == "" {
					return nil
				}

				// Enqueue reconciliation for the Promise associated with the Work that changed.
				return []reconcile.Request{{
					NamespacedName: types.NamespacedName{Name: promiseName},
				}}
			}),
		).
		Complete(r)
}

func (r *PromiseReconciler) promiseFinalizers(promise *platformv1alpha1.Promise) []string {
	if promise == nil {
		return nil
	}

	desired := make(map[string]struct{}, len(promiseFinalizers))

	desired[removeAllWorkflowJobsFinalizer] = struct{}{}

	desired[dependenciesCleanupFinalizer] = struct{}{}
	desired[revisionCleanupFinalizer] = struct{}{}

	if promise.ContainsAPI() {
		desired[resourceRequestCleanupFinalizer] = struct{}{}
		desired[dynamicControllerDependantResourcesCleanupFinalizer] = struct{}{}
		desired[crdCleanupFinalizer] = struct{}{}
	}

	if isWrittenAsV1(promise) || promise.HasPipeline(platformv1alpha1.WorkflowTypePromise, platformv1alpha1.WorkflowActionDelete) {
		desired[runDeleteWorkflowsFinalizer] = struct{}{}
	}

	finalizers := make([]string, 0, len(desired))
	for _, name := range promiseFinalizers {
		if _, ok := desired[name]; ok {
			finalizers = append(finalizers, name)
		}
	}
	return finalizers
}

func generateCRDAndGVK(promise *platformv1alpha1.Promise, logger logr.Logger) (*apiextensionsv1.CustomResourceDefinition, *schema.GroupVersionKind, error) {
	rrGVK, rrCRD, err := promise.GetAPI()
	if err != nil {
		logging.Error(logger, err, "Failed unmarshalling CRD")
		return nil, nil, err
	}
	rrCRD.Labels = labels.Merge(rrCRD.Labels, promise.GenerateSharedLabels())

	setStatusFieldsOnCRD(rrCRD)
	if _, ok := promise.GetAnnotations()[platformv1alpha1.V1SpecAnnotation]; ok {
		addStepsStatusToCRD(rrCRD)
	}

	return rrCRD, rrGVK, nil
}

func setStatusFieldsOnCRD(rrCRD *apiextensionsv1.CustomResourceDefinition) {
	for i := range rrCRD.Spec.Versions {
		rrCRD.Spec.Versions[i].Subresources = &apiextensionsv1.CustomResourceSubresources{
			Status: &apiextensionsv1.CustomResourceSubresourceStatus{},
		}

		if len(rrCRD.Spec.Versions[i].AdditionalPrinterColumns) == 0 {
			rrCRD.Spec.Versions[i].AdditionalPrinterColumns = []apiextensionsv1.CustomResourceColumnDefinition{
				{
					Name:     "message",
					Type:     "string",
					JSONPath: ".status.message",
				},
				{
					Name:     "Ready",
					Type:     "string",
					JSONPath: fmt.Sprintf(".status.conditions[?(@.type==\"%s\")].status", resourceutil.ReadyCondition),
				},
			}
		}

		rrCRD.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["status"] = apiextensionsv1.JSONSchemaProps{
			Type:                   "object",
			XPreserveUnknownFields: &[]bool{true}[0], // pointer to bool
			Properties: map[string]apiextensionsv1.JSONSchemaProps{
				"message": {
					Type: "string",
				},
				"observedGeneration": {
					Type:   "integer",
					Format: "int64",
				},
				"conditions": {
					Type: "array",
					Items: &apiextensionsv1.JSONSchemaPropsOrArray{
						Schema: &apiextensionsv1.JSONSchemaProps{
							Type: "object",
							Properties: map[string]apiextensionsv1.JSONSchemaProps{
								"lastTransitionTime": {
									Type:   "string",
									Format: "datetime", //RFC3339
								},
								"message": {
									Type: "string",
								},
								"observedGeneration": {
									Type:   "integer",
									Format: "int64",
								},
								"reason": {
									Type: "string",
								},
								"status": {
									Type: "string",
								},
								"type": {
									Type: "string",
								},
							},
						},
					},
				},
				"kratix": {
					Type: "object",
					Properties: map[string]apiextensionsv1.JSONSchemaProps{
						"workflows": {
							Type: "object",
							AdditionalProperties: &apiextensionsv1.JSONSchemaPropsOrBool{Allows: true, Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
								"lastSuccessfulConfigureWorkflowTime": {
									Type: "string",
								},
								"pipelines": {
									Type: "array",
									Items: &apiextensionsv1.JSONSchemaPropsOrArray{
										Schema: &apiextensionsv1.JSONSchemaProps{
											Type: "object",
											Properties: map[string]apiextensionsv1.JSONSchemaProps{
												"name": {
													Type: "string",
												},
												"hash": {Type: "string"},
												"job":  {Type: "string"},
												"phase": {
													Type: "string",
												},
												"message": {
													Type: "string",
												},
												"nextRetryAt": {
													Type: "string",
												},
												"attempts": {
													Type:   "integer",
													Format: "int64",
												},
												"lastTransitionTime": {
													Type:   "string",
													Format: "datetime",
												},
											},
										},
									},
								},
								"suspendedGeneration": {
									Type:   "integer",
									Format: "int64",
								},
							}}},
						},
					},
				},
			},
		}
	}
}

func addStepsStatusToCRD(rrCRD *apiextensionsv1.CustomResourceDefinition) {
	stepOutputs := apiextensionsv1.JSONSchemaProps{
		Type: "object",
		Properties: map[string]apiextensionsv1.JSONSchemaProps{
			"job":  {Type: "string"},
			"work": {Type: "string"},
		},
	}
	steps := apiextensionsv1.JSONSchemaProps{
		Type: "array",
		Items: &apiextensionsv1.JSONSchemaPropsOrArray{
			Schema: &apiextensionsv1.JSONSchemaProps{
				Type: "object",
				Properties: map[string]apiextensionsv1.JSONSchemaProps{
					"id":      {Type: "string"},
					"hash":    {Type: "string"},
					"phase":   {Type: "string"},
					"message": {Type: "string"},
					"lastTransitionTime": {
						Type:   "string",
						Format: "datetime",
					},
					"pipeline":  stepOutputs,
					"manifests": stepOutputs,
				},
			},
		},
	}
	for i := range rrCRD.Spec.Versions {
		rrCRD.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["status"].Properties["kratix"].Properties["steps"] = steps
	}
}

func (r *PromiseReconciler) applyWorkForStaticDependencies(o opts, promise *platformv1alpha1.Promise) error {
	name := objectutil.GenerateObjectName(promise.GetName() + "-static-deps")
	work, err := platformv1alpha1.NewPromiseDependenciesWork(promise, name)
	if err != nil {
		return err
	}
	work.SetLabels(
		labels.Merge(
			work.GetLabels(),
			resourceutil.GetWorkLabels(promise.GetName(), "", "", "", platformv1alpha1.WorkTypeStaticDependency),
		),
	)

	existingWork, err := resourceutil.GetWork(r.Client, platformv1alpha1.SystemNamespace, work.GetLabels())
	if err != nil {
		return err
	}

	var op string
	if existingWork == nil {
		op = "created"
		setLastUpdatedAt(work)
		err = r.Client.Create(o.ctx, work)
	} else {
		// An unconditional update would bump resourceVersion and retrigger this reconcile.
		if equality.Semantic.DeepEqual(existingWork.Spec, work.Spec) {
			return nil
		}

		op = "updated"
		existingWork.Spec = work.Spec
		setLastUpdatedAt(existingWork)
		err = r.Client.Update(o.ctx, existingWork)
	}

	if err != nil {
		return err
	}

	logging.Debug(o.logger, "resource reconciled", "operation", op, "namespace", work.GetNamespace(), "name", work.GetName(), "gvk", work.GroupVersionKind().String())
	return nil
}

func setLastUpdatedAt(work *platformv1alpha1.Work) {
	ann := work.GetAnnotations()
	if ann == nil {
		ann = map[string]string{}
	}
	ann[lastUpdatedAtAnnotation] = time.Now().Local().String()
	work.SetAnnotations(ann)
}

func (r *PromiseReconciler) removeV1alpha1DependenciesWork(o opts, promise *platformv1alpha1.Promise) error {
	labels := resourceutil.GetWorkLabels(promise.GetName(), "", "", "", platformv1alpha1.WorkTypeStaticDependency)

	existingWork, err := resourceutil.GetWork(r.Client, platformv1alpha1.SystemNamespace, labels)
	if err != nil {
		return err
	}

	if existingWork == nil {
		return nil
	}

	logging.Debug(o.logger, "deleting work for static dependencies", "namespace", existingWork.GetNamespace(), "name", existingWork.GetName())
	return r.Client.Delete(o.ctx, existingWork)
}

func (r *PromiseReconciler) markRequiredPromiseAsRequired(ctx context.Context, version string, promise, requiredPromise *platformv1alpha1.Promise) {
	requiredBy := platformv1alpha1.RequiredBy{
		Promise: platformv1alpha1.PromiseSummary{
			Name:    promise.Name,
			Version: promise.Status.Version,
		},
		RequiredVersion: version,
	}

	var found bool
	for i, required := range requiredPromise.Status.RequiredBy {
		if required.Promise.Name == promise.GetName() {
			requiredPromise.Status.RequiredBy[i] = requiredBy
			found = true
		}
	}

	if !found {
		requiredPromise.Status.RequiredBy = append(requiredPromise.Status.RequiredBy, requiredBy)
	}

	err := r.Client.Status().Update(ctx, requiredPromise)
	if err != nil {
		logging.Error(r.Log, err, "error updating promise required by promise", "promise", promise.GetName(), "requiredPromise", requiredPromise.GetName())
	}
}

func (r *PromiseReconciler) updatePromiseStatus(ctx context.Context, promise *platformv1alpha1.Promise) (ctrl.Result, error) {
	logging.Debug(r.Log, "updating Promise status", "promise", promise.Name, "status", promise.Status.Kratix.Status)
	err := r.Client.Status().Update(ctx, promise)
	if apierrors.IsConflict(err) {
		logging.Debug(r.Log, "failed to update Promise status due to update conflict; requeueing")
		return fastRequeue, nil
	}
	return ctrl.Result{}, err
}

func (r *PromiseReconciler) getWorkflowsCount(promise *platformv1alpha1.Promise) int64 {
	if !promise.HasPipeline(platformv1alpha1.WorkflowTypePromise, platformv1alpha1.WorkflowActionConfigure) {
		return int64(0)
	}
	return int64(len(promise.Spec.Workflows.Promise.Configure))
}

func updateConditionNotFulfilled(condition *metav1.Condition, reason, message string) {
	if condition.Status != metav1.ConditionUnknown {
		condition.Status = metav1.ConditionFalse
	}
	condition.Reason = reason
	condition.Message = message
}

// evaluateRequirementAgainstRevisions decides whether an installed required Promise
// satisfies a requirement, returning the requirement state and, when it is not satisfied,
// the condition reason to report. An empty reason means the requirement is fulfilled.
// It uses promise revisions to resolve versions.
func (r *PromiseReconciler) evaluateRequirementAgainstRevisions(
	ctx context.Context, req platformv1alpha1.RequiredPromise, required *platformv1alpha1.Promise,
) (state, reason string) {
	exists, err := r.requiredRevisionExists(ctx, req, required)
	switch {
	case err != nil:
		logging.Error(r.Log, err, "failed to look up PromiseRevision for requirement",
			"requirement", req.Name, "version", req.Version)
		return requirementUnknownInstallationState, platformv1alpha1.PromiseRequirementsNotInstalledReason

	case !exists:
		return requirementStateNotInstalledAtSpecifiedVersion, platformv1alpha1.PromiseRequirementsNotInstalledReason

	// Availability is a property of the Promise, not of a version: an Unavailable Promise
	// cannot serve a request at any version, pinned or not, because the dynamic controller
	// refuses to fulfil requests while its Promise is Unavailable. So it gates whatever
	// version the requirement asks for.
	// TODO: we should consider adding availability status to PromiseRevisions.
	case required.Status.Status != platformv1alpha1.PromiseStatusAvailable:
		return requirementStateNotAvailable, "RequirementsNotAvailable"

	default:
		return requirementStateInstalled, ""
	}
}

// requiredRevisionExists reports whether the required Promise has a PromiseRevision
// satisfying the requirement.
func (r *PromiseReconciler) requiredRevisionExists(
	ctx context.Context, req platformv1alpha1.RequiredPromise, required *platformv1alpha1.Promise,
) (bool, error) {
	// No version pinned means any version will do, and callers only reach here if the
	// required Promise is confirmed installed, so nothing left for us to check.
	if req.Version == "" {
		return true, nil
	}

	_, err := promiseRevisionByExactVersion(ctx, r.Client, required, req.Version)
	if stderrors.Is(err, errPromiseRevisionNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func addPromiseSpanAttributes(traceCtx *reconcileTrace, promise *platformv1alpha1.Promise) {
	traceCtx.AddAttributes(
		attribute.String("kratix.promise.name", promise.GetName()),
		attribute.Int64("kratix.promise.generation", promise.GetGeneration()),
		attribute.String("kratix.action", traceCtx.Action()),
	)
}

func passedReconciliationInterval(completedCond *metav1.Condition, reconciliationInterval time.Duration, reconcileAfterFailure bool) bool {
	if completedCond == nil || time.Since(completedCond.LastTransitionTime.Time) <= reconciliationInterval {
		return false
	}
	return completedCond.Status == metav1.ConditionTrue ||
		(reconcileAfterFailure && promiseWorkflowCompletedWithFailure(completedCond))
}

func promiseWorkflowCompletedWithFailure(completedCond *metav1.Condition) bool {
	return completedCond != nil &&
		completedCond.Status == metav1.ConditionFalse &&
		completedCond.Reason == resourceutil.ConfigureWorkflowCompletedFailedReason
}

func nextRetryAt(promise platformv1alpha1.Promise) (time.Time, error) {
	var retryTime time.Time
	var err error
	workflowKey := "configure"
	if !promise.DeletionTimestamp.IsZero() {
		workflowKey = "delete"
	}
	for _, pipeline := range promise.Status.Kratix.Workflows[workflowKey].Pipelines {
		if pipeline.Phase == platformv1alpha1.WorkflowPhaseSuspended && pipeline.NextRetryAt != "" {
			retryTime, err = time.Parse(time.RFC3339, pipeline.NextRetryAt)
			if err != nil {
				return time.Time{}, fmt.Errorf("unable to parse NextRetryAt for pipeline %s", pipeline.Name)
			}
		}
	}

	return retryTime, nil
}

func (r *PromiseReconciler) restartOnReconciliationInterval(
	ctx context.Context,
	logger logr.Logger,
	promise *platformv1alpha1.Promise,
	completedCond *metav1.Condition,
	forcePipelineRun bool,
) (bool, error) {
	if forcePipelineRun && !isManualReconcile(promise) {
		logging.Trace(logger, "pipeline completed too long ago; forcing reconciliation", "lastTransitionTime", completedCond.LastTransitionTime.String())
		promise.Labels[resourceutil.ManualReconciliationLabel] = "true"
		return true, r.Client.Update(ctx, promise)
	}

	return false, nil
}
