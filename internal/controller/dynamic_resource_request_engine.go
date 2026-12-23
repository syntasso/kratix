package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/logging"
	"github.com/syntasso/kratix/lib/apply"
	"github.com/syntasso/kratix/lib/resourceutil"
	"github.com/syntasso/kratix/lib/steps"
)

func isWrittenAsV1(promise *platformv1alpha1.Promise) bool {
	_, ok := promise.GetAnnotations()[platformv1alpha1.V1SpecAnnotation]
	return ok
}

// reconcileV1 never asks for a requeue: the controller watches the Jobs it owns, and a status write
// brings the request back through its own watch.
func (r *DynamicResourceRequestController) reconcileV1(ctx context.Context, logger logr.Logger, opts opts,
	promise *platformv1alpha1.Promise, rr *unstructured.Unstructured, bindingVersion string, promiseRevisionUsed *platformv1alpha1.PromiseRevision,
) (ctrl.Result, error) {
	// The Promise sets this label to bring its requests back when it changes. Left in place, setting
	// it again on the next change would not update the request, and the request would not come back.
	if _, ok := rr.GetLabels()[resourceutil.WorkflowRunFromStartLabel]; ok {
		labels := rr.GetLabels()
		delete(labels, resourceutil.WorkflowRunFromStartLabel)
		rr.SetLabels(labels)
		if err := r.Client.Update(ctx, rr); err != nil {
			return ctrl.Result{}, err
		}
	}

	resourceSteps, err := steps.BuildWorkflowSteps(promise, promiseRevisionUsed.Spec.Version, platformv1alpha1.WorkflowTypeResource)
	if err != nil {
		logging.Error(logger, err, "failed to read the Promise's steps")
		return ctrl.Result{}, err
	}

	jobs := &batchv1.JobList{}
	if err := r.Client.List(ctx, jobs,
		client.InNamespace(promise.ResourceWorkflowNamespaceFor(rr.GetNamespace(), false)),
		requestJobLabels(promise, rr),
		client.HasLabels{steps.StepLabel},
	); err != nil {
		return ctrl.Result{}, err
	}

	worksNamespace, workLabels := resourceWorksNamespaceAndLabels(promise, rr, false)
	works := &platformv1alpha1.WorkList{}
	if err := r.Client.List(ctx, works, client.InNamespace(namespaceOrSystem(worksNamespace)), client.MatchingLabels(workLabels)); err != nil {
		return ctrl.Result{}, err
	}

	desiredState, err := steps.GenerateDesiredState(resourceSteps, rr, steps.Observed{Jobs: jobs.Items, Works: works.Items}, platformv1alpha1.WorkflowActionConfigure, time.Now())
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := apply.Objects(ctx, r.Client, desiredState.Objects); err != nil {
		return ctrl.Result{}, err
	}
	if err := removeWorksOfRemovedManifestsSteps(ctx, r.Client, resourceSteps, works.Items); err != nil {
		return ctrl.Result{}, err
	}

	written, err := apply.Status(ctx, r.Client, rr, func(latest *unstructured.Unstructured) (bool, error) {
		return setStepsStatus(logger, latest, desiredState)
	})
	if err != nil {
		if apierrors.IsConflict(err) {
			return fastRequeue, nil
		}
		return ctrl.Result{}, err
	}
	if written {
		return ctrl.Result{}, nil
	}

	if !allStepsSucceeded(desiredState.Steps) {
		return ctrl.Result{}, nil
	}
	if err := removeWorksOfRemovedPipelineSteps(ctx, r.Client, resourceSteps, works.Items); err != nil {
		return ctrl.Result{}, err
	}
	return r.reconcileAfterConfigure(ctx, logger, opts, rr, promise, bindingVersion, promiseRevisionUsed)
}

// setStepsStatus writes the steps, the ConfigureWorkflowCompleted condition and, until every step has
// succeeded, the observed generation onto rr, and reports whether anything changed. Without that generation,
// a step that waits or has failed would show as Kratix not having started on it.
func setStepsStatus(logger logr.Logger, rr *unstructured.Unstructured, desiredState steps.DesiredState) (bool, error) {
	changed, err := setStepEntries(rr, desiredState.Steps)
	if err != nil {
		return false, err
	}

	if !allStepsSucceeded(desiredState.Steps) && resourceutil.GetObservedGeneration(rr) != rr.GetGeneration() {
		resourceutil.SetStatus(rr, logger, "observedGeneration", rr.GetGeneration())
		changed = true
	}

	if setConfigureWorkflowCompleted(rr, desiredState.Steps) {
		changed = true
	}

	if allStepsSucceeded(desiredState.Steps) && resourceutil.GetStatus(rr, "message") == "Pending" {
		resourceutil.SetStatus(rr, logger, "message", "Resource requested")
		changed = true
	}
	return changed, nil
}

func setStepEntries(rr *unstructured.Unstructured, stepStatuses []platformv1alpha1.StepStatus) (bool, error) {
	if len(stepStatuses) == 0 {
		_, found, _ := unstructured.NestedFieldNoCopy(rr.Object, "status", "kratix", "steps")
		unstructured.RemoveNestedField(rr.Object, "status", "kratix", "steps")
		return found, nil
	}

	raw, err := json.Marshal(stepStatuses)
	if err != nil {
		return false, err
	}
	var desired []any
	if err := json.Unmarshal(raw, &desired); err != nil {
		return false, err
	}

	existing, _, err := unstructured.NestedSlice(rr.Object, "status", "kratix", "steps")
	if err != nil {
		return false, err
	}
	if reflect.DeepEqual(existing, desired) {
		return false, nil
	}
	return true, unstructured.SetNestedSlice(rr.Object, desired, "status", "kratix", "steps")
}

func setConfigureWorkflowCompleted(rr *unstructured.Unstructured, stepStatuses []platformv1alpha1.StepStatus) bool {
	condition := configureWorkflowCompletedCondition(stepStatuses)
	return resourceutil.SetConditionWithTransitionTime(rr, &condition)
}

func configureWorkflowCompletedCondition(stepStatuses []platformv1alpha1.StepStatus) metav1.Condition {
	return workflowCompletedCondition(resourceutil.ConfigureWorkflowCompletedCondition,
		resourceutil.ConfigureWorkflowCompletedFailedReason, "A Configure Pipeline has failed: ", stepStatuses)
}

func deleteWorkflowCompletedCondition(stepStatuses []platformv1alpha1.StepStatus) metav1.Condition {
	return workflowCompletedCondition(resourceutil.DeleteWorkflowCompletedCondition,
		resourceutil.DeleteWorkflowCompletedFailedReason, "A Delete Pipeline has failed: ", stepStatuses)
}

func workflowCompletedCondition(conditionType, failedReason, failedPipelineMessage string, stepStatuses []platformv1alpha1.StepStatus) metav1.Condition {
	condition := metav1.Condition{
		Type:    conditionType,
		Status:  metav1.ConditionTrue,
		Reason:  resourceutil.PipelinesExecutedSuccessfully,
		Message: "Pipelines completed",
	}
	if failed, ok := firstFailedStep(stepStatuses); ok {
		condition.Status = metav1.ConditionFalse
		condition.Reason = failedReason
		condition.Message = failedStepMessage(failed, failedPipelineMessage)
	} else if !allStepsSucceeded(stepStatuses) {
		condition.Status = metav1.ConditionFalse
		condition.Reason = resourceutil.PipelinesInProgressReason
		condition.Message = "Pipelines are still in progress"
	}
	return condition
}

func firstFailedStep(stepStatuses []platformv1alpha1.StepStatus) (platformv1alpha1.StepStatus, bool) {
	for _, step := range stepStatuses {
		if step.Phase == platformv1alpha1.StepPhaseFailed {
			return step, true
		}
	}
	return platformv1alpha1.StepStatus{}, false
}

func failedStepMessage(step platformv1alpha1.StepStatus, failedPipelineMessage string) string {
	message := failedPipelineMessage + step.ID
	if step.Manifests != nil {
		message = "A manifests step has failed: " + step.ID
	}
	if step.Message == "" {
		return message
	}
	return fmt.Sprintf("%s: %s", message, step.Message)
}

func allStepsSucceeded(stepStatuses []platformv1alpha1.StepStatus) bool {
	for _, step := range stepStatuses {
		if step.Phase != platformv1alpha1.StepPhaseSucceeded {
			return false
		}
	}
	return true
}

func startsJob(objects []client.Object) bool {
	for _, obj := range objects {
		if _, ok := obj.(*batchv1.Job); ok {
			return true
		}
	}
	return false
}

func (r *DynamicResourceRequestController) deleteV1(o opts, promise *platformv1alpha1.Promise, promiseVersion string,
	rr *unstructured.Unstructured,
) (ctrl.Result, error) {
	if resourceutil.FinalizersAreDeleted(rr, v1RRCleanupFinalizers) {
		return ctrl.Result{}, nil
	}

	resourceSteps, err := steps.BuildWorkflowSteps(promise, promiseVersion, platformv1alpha1.WorkflowTypeResource)
	if err != nil {
		return ctrl.Result{}, err
	}

	works, err := r.listRequestWorks(promise, rr)
	if err != nil {
		return ctrl.Result{}, err
	}

	desiredState, statusWritten, err := r.runDeleteSteps(o, resourceSteps, promise, rr, works)
	if err != nil {
		if apierrors.IsConflict(err) {
			return fastRequeue, nil
		}
		return ctrl.Result{}, err
	}
	if statusWritten {
		return ctrl.Result{}, nil
	}
	if len(desiredState.WorksToRemove) > 0 {
		return r.updateReconciledConditionWhileWorksAreRemoved(o, rr, desiredState.WorksToRemove)
	}
	if !allStepsSucceeded(desiredState.Steps) {
		return ctrl.Result{}, nil
	}

	// Works of a step removed from the Promise are only cleaned up by configure, so a request
	// deleted before configure runs again can still have them.
	if len(works) > 0 {
		if err := r.removeWorks(o, works); err != nil {
			return ctrl.Result{}, err
		}
		return r.updateReconciledConditionWhileWorksAreRemoved(o, rr, works)
	}

	jobsStillExist, err := r.removeRequestJobs(o, promise, rr)
	if err != nil {
		return ctrl.Result{}, err
	}
	bindingStillExists, err := r.removeResourceBinding(o, promise, rr)
	if err != nil {
		return ctrl.Result{}, err
	}
	if jobsStillExist || bindingStillExists {
		return fastRequeue, nil
	}

	for _, finalizer := range v1RRCleanupFinalizers {
		controllerutil.RemoveFinalizer(rr, finalizer)
	}
	return ctrl.Result{}, r.Client.Update(o.ctx, rr)
}

// v1RRCleanupFinalizers includes the workflow finalizers, which a request keeps when its Promise
// is re-applied as v1; the engine's cleanup covers what they guarded.
var v1RRCleanupFinalizers = append([]string{stepsCleanupFinalizer}, workflowRRFinalizers...)

func (r *DynamicResourceRequestController) runDeleteSteps(o opts, resourceSteps steps.WorkflowSteps, promise *platformv1alpha1.Promise,
	rr *unstructured.Unstructured, works []platformv1alpha1.Work,
) (steps.DesiredState, bool, error) {
	jobs := &batchv1.JobList{}
	if err := r.APIReader.List(o.ctx, jobs,
		client.InNamespace(promise.ResourceWorkflowNamespaceFor(rr.GetNamespace(), false)),
		requestJobLabels(promise, rr),
		client.HasLabels{steps.StepLabel},
	); err != nil {
		return steps.DesiredState{}, false, err
	}

	desiredState, err := steps.GenerateDesiredState(resourceSteps, rr, steps.Observed{Jobs: jobs.Items, Works: works}, platformv1alpha1.WorkflowActionDelete, time.Now())
	if err != nil {
		return steps.DesiredState{}, false, err
	}
	if len(desiredState.Steps) == 0 {
		return desiredState, false, nil
	}
	if err := apply.Objects(o.ctx, r.Client, desiredState.Objects); err != nil {
		return steps.DesiredState{}, false, err
	}
	if err := r.removeWorks(o, desiredState.WorksToRemove); err != nil {
		return steps.DesiredState{}, false, err
	}

	written, err := apply.Status(o.ctx, r.Client, rr, func(latest *unstructured.Unstructured) (bool, error) {
		changed, err := setStepEntries(latest, desiredState.Steps)
		if err != nil {
			return false, err
		}
		condition := deleteWorkflowCompletedCondition(desiredState.Steps)
		return resourceutil.SetConditionWithTransitionTime(latest, &condition) || changed, nil
	})
	return desiredState, written, err
}

func (r *DynamicResourceRequestController) listRequestWorks(promise *platformv1alpha1.Promise,
	rr *unstructured.Unstructured,
) ([]platformv1alpha1.Work, error) {
	liveWorksNamespace := promise.ResourceWorkflowNamespaceFor(rr.GetNamespace(), false)
	dryRunWorksNamespace := promise.ResourceWorkflowNamespaceFor(rr.GetNamespace(), r.DryRunEnabled)
	worksNamespaces := []string{liveWorksNamespace}
	// A request labelled as a dry run after it ran live has Works in both places.
	if dryRunWorksNamespace != liveWorksNamespace {
		worksNamespaces = append(worksNamespaces, dryRunWorksNamespace)
	}

	var works []platformv1alpha1.Work
	for _, namespace := range worksNamespaces {
		worksInNamespace, err := resourceutil.GetAllWorksForResource(r.APIReader, namespace, promise.GetName(), rr.GetName(), rr.GetNamespace())
		if err != nil {
			return nil, err
		}
		works = append(works, worksInNamespace...)
	}
	return works, nil
}

func (r *DynamicResourceRequestController) removeWorks(o opts, works []platformv1alpha1.Work) error {
	for i := range works {
		if err := r.Client.Delete(o.ctx, &works[i]); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func (r *DynamicResourceRequestController) removeRequestJobs(o opts, promise *platformv1alpha1.Promise,
	rr *unstructured.Unstructured,
) (bool, error) {
	jobLabels := requestJobLabels(promise, rr)
	jobLabels[platformv1alpha1.WorkflowTypeLabel] = string(platformv1alpha1.WorkflowTypeResource)
	jobs := &batchv1.JobList{}
	if err := r.APIReader.List(o.ctx, jobs,
		client.InNamespace(promise.ResourceWorkflowNamespaceFor(rr.GetNamespace(), false)),
		jobLabels,
	); err != nil {
		return false, err
	}
	for i := range jobs.Items {
		err := r.Client.Delete(o.ctx, &jobs.Items[i], client.PropagationPolicy(metav1.DeletePropagationBackground))
		if client.IgnoreNotFound(err) != nil {
			return false, err
		}
	}
	return len(jobs.Items) > 0, nil
}

func (r *DynamicResourceRequestController) removeResourceBinding(o opts, promise *platformv1alpha1.Promise,
	rr *unstructured.Unstructured,
) (bool, error) {
	binding, err := findResourceBinding(o.ctx, r.APIReader, rr.GetNamespace(), rr.GetName(), promise.GetName())
	if errors.Is(err, errResourceBindingNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := r.Client.Delete(o.ctx, binding); client.IgnoreNotFound(err) != nil {
		return false, err
	}
	return true, nil
}

func requestJobLabels(promise *platformv1alpha1.Promise, rr *unstructured.Unstructured) client.MatchingLabels {
	jobLabels := client.MatchingLabels{
		platformv1alpha1.PromiseNameLabel:  promise.GetName(),
		platformv1alpha1.ResourceNameLabel: rr.GetName(),
	}
	if promise.ResourceWorkflowNamespaceSetFor(false) {
		jobLabels[platformv1alpha1.ResourceNamespaceLabel] = rr.GetNamespace()
	}
	return jobLabels
}
