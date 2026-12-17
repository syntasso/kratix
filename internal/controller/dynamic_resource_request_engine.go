package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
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
	graph, err := steps.Build(promise, promiseRevisionUsed.Spec.Version, platformv1alpha1.WorkflowTypeResource)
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

	decision, err := steps.Decide(graph, rr, steps.Seen{Jobs: jobs.Items}, time.Now())
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := apply.Objects(ctx, r.Client, decision.Objects); err != nil {
		return ctrl.Result{}, err
	}

	written, err := apply.Status(ctx, r.Client, rr, func(latest *unstructured.Unstructured) (bool, error) {
		return setStepsStatus(logger, latest, decision)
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

	if !allStepsSucceeded(decision.Steps) {
		return ctrl.Result{}, nil
	}
	return r.reconcileAfterConfigure(ctx, logger, opts, rr, promise, bindingVersion, promiseRevisionUsed)
}

// setStepsStatus writes the steps, the ConfigureWorkflowCompleted condition and, when a Job is
// started, the observed generation onto rr, and reports whether anything changed.
func setStepsStatus(logger logr.Logger, rr *unstructured.Unstructured, decision steps.Decision) (bool, error) {
	changed, err := setStepEntries(rr, decision.Steps)
	if err != nil {
		return false, err
	}

	if startsJob(decision.Objects) && resourceutil.GetObservedGeneration(rr) != rr.GetGeneration() {
		resourceutil.SetStatus(rr, logger, "observedGeneration", rr.GetGeneration())
		changed = true
	}

	if len(decision.Steps) > 0 && setConfigureWorkflowCompleted(rr, decision.Steps) {
		changed = true
	}
	return changed, nil
}

func setStepEntries(rr *unstructured.Unstructured, stepStatuses []platformv1alpha1.StepStatus) (bool, error) {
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

func workflowCompletedCondition(conditionType, failedReason, failedMessage string, stepStatuses []platformv1alpha1.StepStatus) metav1.Condition {
	condition := metav1.Condition{
		Type:    conditionType,
		Status:  metav1.ConditionTrue,
		Reason:  resourceutil.PipelinesExecutedSuccessfully,
		Message: "Pipelines completed",
	}
	if failed, ok := firstFailedStep(stepStatuses); ok {
		condition.Status = metav1.ConditionFalse
		condition.Reason = failedReason
		condition.Message = failedMessage + failed
	} else if !allStepsSucceeded(stepStatuses) {
		condition.Status = metav1.ConditionFalse
		condition.Reason = resourceutil.PipelinesInProgressReason
		condition.Message = "Pipelines are still in progress"
	}
	return condition
}

func firstFailedStep(stepStatuses []platformv1alpha1.StepStatus) (string, bool) {
	for _, step := range stepStatuses {
		if step.Phase != platformv1alpha1.StepPhaseFailed {
			continue
		}
		if step.Message == "" {
			return step.ID, true
		}
		return fmt.Sprintf("%s: %s", step.ID, step.Message), true
	}
	return "", false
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

// deleteV1 runs the request's delete step, then removes its Works, Jobs and ResourceBinding, then its
// finalizers. It reads through the API reader, so a deleted kind never leaves it waiting on the cache.
func (r *DynamicResourceRequestController) deleteV1(o opts, promise *platformv1alpha1.Promise, promiseVersion string,
	rr *unstructured.Unstructured,
) (ctrl.Result, error) {
	if resourceutil.FinalizersAreDeleted(rr, v1RRCleanupFinalizers) {
		return ctrl.Result{}, nil
	}

	finished, err := r.runDeleteSteps(o, promise, promiseVersion, rr)
	if err != nil {
		if apierrors.IsConflict(err) {
			return fastRequeue, nil
		}
		return ctrl.Result{}, err
	}
	if !finished {
		return ctrl.Result{}, nil
	}

	works, remaining, err := r.removeRequestObjects(o, promise, rr)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(works) > 0 {
		return r.reportWorkRemovalDelivery(o, rr, works)
	}
	if remaining {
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

// runDeleteSteps reports whether every delete step has succeeded. A failed delete step holds the
// request until its spec changes or its finalizer is removed.
func (r *DynamicResourceRequestController) runDeleteSteps(o opts, promise *platformv1alpha1.Promise, promiseVersion string,
	rr *unstructured.Unstructured,
) (bool, error) {
	graph, err := steps.Build(promise, promiseVersion, platformv1alpha1.WorkflowTypeResource)
	if err != nil {
		return false, err
	}

	jobs := &batchv1.JobList{}
	if err := r.APIReader.List(o.ctx, jobs,
		client.InNamespace(promise.ResourceWorkflowNamespaceFor(rr.GetNamespace(), false)),
		requestJobLabels(promise, rr),
		client.HasLabels{steps.StepLabel},
	); err != nil {
		return false, err
	}

	decision, err := steps.DecideDelete(graph, rr, steps.Seen{Jobs: jobs.Items}, time.Now())
	if err != nil {
		return false, err
	}
	if len(decision.Steps) == 0 {
		return true, nil
	}
	if err := apply.Objects(o.ctx, r.Client, decision.Objects); err != nil {
		return false, err
	}

	written, err := apply.Status(o.ctx, r.Client, rr, func(latest *unstructured.Unstructured) (bool, error) {
		changed, err := setStepEntries(latest, decision.Steps)
		if err != nil {
			return false, err
		}
		condition := deleteWorkflowCompletedCondition(decision.Steps)
		return resourceutil.SetConditionWithTransitionTime(latest, &condition) || changed, nil
	})
	if err != nil || written {
		return false, err
	}
	return allStepsSucceeded(decision.Steps), nil
}

// removeRequestObjects deletes the request's Works, Jobs and ResourceBinding. It returns the Works
// still to be removed, and whether any of the others were still there.
func (r *DynamicResourceRequestController) removeRequestObjects(o opts, promise *platformv1alpha1.Promise,
	rr *unstructured.Unstructured,
) ([]platformv1alpha1.Work, bool, error) {
	// A request labelled as a dry run after it ran live has Works in both places.
	worksNamespaces := []string{
		promise.ResourceWorkflowNamespaceFor(rr.GetNamespace(), false),
		promise.ResourceWorkflowNamespaceFor(rr.GetNamespace(), r.DryRunEnabled),
	}
	var works []platformv1alpha1.Work
	for _, namespace := range slices.Compact(slices.Sorted(slices.Values(worksNamespaces))) {
		found, err := resourceutil.GetAllWorksForResource(r.APIReader, namespace, promise.GetName(), rr.GetName(), rr.GetNamespace())
		if err != nil {
			return nil, false, err
		}
		works = append(works, found...)
	}
	for i := range works {
		if err := r.Client.Delete(o.ctx, &works[i]); client.IgnoreNotFound(err) != nil {
			return nil, false, err
		}
	}

	jobLabels := requestJobLabels(promise, rr)
	jobLabels[platformv1alpha1.WorkflowTypeLabel] = string(platformv1alpha1.WorkflowTypeResource)
	jobs := &batchv1.JobList{}
	if err := r.APIReader.List(o.ctx, jobs,
		client.InNamespace(promise.ResourceWorkflowNamespaceFor(rr.GetNamespace(), false)),
		jobLabels,
	); err != nil {
		return nil, false, err
	}
	for i := range jobs.Items {
		err := r.Client.Delete(o.ctx, &jobs.Items[i], client.PropagationPolicy(metav1.DeletePropagationBackground))
		if client.IgnoreNotFound(err) != nil {
			return nil, false, err
		}
	}

	binding, err := findResourceBinding(o.ctx, r.APIReader, rr.GetNamespace(), rr.GetName(), promise.GetName())
	if err != nil && !errors.Is(err, errResourceBindingNotFound) {
		return nil, false, err
	}
	if binding != nil {
		if err := r.Client.Delete(o.ctx, binding); client.IgnoreNotFound(err) != nil {
			return nil, false, err
		}
	}

	return works, len(jobs.Items) > 0 || binding != nil, nil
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
