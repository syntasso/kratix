package controller

import (
	"context"
	"encoding/json"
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
		client.MatchingLabels{
			platformv1alpha1.PromiseNameLabel:  promise.GetName(),
			platformv1alpha1.ResourceNameLabel: rr.GetName(),
		},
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
	condition := metav1.Condition{
		Type:    resourceutil.ConfigureWorkflowCompletedCondition,
		Status:  metav1.ConditionTrue,
		Reason:  resourceutil.PipelinesExecutedSuccessfully,
		Message: "Pipelines completed",
	}
	if failed, ok := firstFailedStep(stepStatuses); ok {
		condition.Status = metav1.ConditionFalse
		condition.Reason = resourceutil.ConfigureWorkflowCompletedFailedReason
		condition.Message = "A Configure Pipeline has failed: " + failed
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
