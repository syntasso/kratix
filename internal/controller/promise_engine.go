package controller

import (
	"context"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/apply"
	"github.com/syntasso/kratix/lib/resourceutil"
	"github.com/syntasso/kratix/lib/steps"
)

// reconcilePromiseSteps takes the status as it was stored, as Reconcile marks promise unavailable in memory
// before it gets here.
func (r *PromiseReconciler) reconcilePromiseSteps(o opts, promise *platformv1alpha1.Promise, usPromise *unstructured.Unstructured,
	storedStatus *platformv1alpha1.PromiseStatus,
) (stop bool, err error) {
	storedPromise := promise.DeepCopy()
	storedPromise.Status = *storedStatus
	promiseSteps, err := steps.BuildWorkflowSteps(storedPromise, "", platformv1alpha1.WorkflowTypePromise)
	if err != nil {
		return false, err
	}

	jobs, err := promiseStepJobs(o, r.Client, promise)
	if err != nil {
		return false, err
	}

	workLabels := client.MatchingLabels(resourceutil.GetWorkLabels(promise.GetName(), "", "", "", platformv1alpha1.WorkTypePromise))
	works := &platformv1alpha1.WorkList{}
	if err := r.Client.List(o.ctx, works, client.InNamespace(platformv1alpha1.SystemNamespace), workLabels); err != nil {
		return false, err
	}

	desiredState, err := steps.GenerateDesiredState(promiseSteps, usPromise, steps.Observed{Jobs: jobs, Works: works.Items}, platformv1alpha1.WorkflowActionConfigure, time.Now())
	if err != nil {
		return false, err
	}
	if err := apply.Objects(o.ctx, r.Client, desiredState.Objects); err != nil {
		return false, err
	}
	if err := removeWorksOfRemovedManifestsSteps(o.ctx, r.Client, promiseSteps, works.Items); err != nil {
		return false, err
	}

	written, err := apply.Status(o.ctx, r.Client, promise, func(latest *platformv1alpha1.Promise) (bool, error) {
		return setPromiseStepsStatus(latest, desiredState, storedStatus), nil
	})
	if err != nil || written {
		return true, err
	}
	if !allStepsSucceeded(desiredState.Steps) {
		return true, nil
	}
	return false, removeWorksOfRemovedPipelineSteps(o.ctx, r.Client, promiseSteps, works.Items)
}

func promiseStepJobs(o opts, reader client.Reader, promise *platformv1alpha1.Promise) ([]batchv1.Job, error) {
	jobs := &batchv1.JobList{}
	if err := reader.List(o.ctx, jobs,
		client.InNamespace(promise.PromiseWorkflowNamespace()),
		client.MatchingLabels{
			platformv1alpha1.PromiseNameLabel:  promise.GetName(),
			platformv1alpha1.WorkflowTypeLabel: string(platformv1alpha1.WorkflowTypePromise),
		},
		client.HasLabels{steps.StepLabel},
	); err != nil {
		return nil, err
	}
	return jobs.Items, nil
}

// setPromiseStepsStatus also records the generation until every step has succeeded, so a step that waits or
// fails on the Promise's first run shows as such for that generation.
//
// An available Promise stays available while its steps have all succeeded. Otherwise, a step that reads whether
// the Promise is available would change with each write, and never settle.
func setPromiseStepsStatus(promise *platformv1alpha1.Promise, desiredState steps.DesiredState, storedStatus *platformv1alpha1.PromiseStatus) bool {
	changed := false
	if !equality.Semantic.DeepEqual(promise.Status.Kratix.Steps, desiredState.Steps) {
		promise.Status.Kratix.Steps = desiredState.Steps
		changed = true
	}
	if !allStepsSucceeded(desiredState.Steps) && promise.Status.ObservedGeneration != promise.GetGeneration() {
		promise.Status.ObservedGeneration = promise.GetGeneration()
		changed = true
	}
	if updateConditionOnPromise(promise, configureWorkflowCompletedCondition(desiredState.Steps)) {
		changed = true
	}
	if changed && allStepsSucceeded(desiredState.Steps) && storedStatus.Status == platformv1alpha1.PromiseStatusAvailable {
		promise.Status.Status = storedStatus.Status
		promise.Status.Kratix.Status = storedStatus.Kratix.Status
		if available := meta.FindStatusCondition(storedStatus.Conditions, platformv1alpha1.PromiseAvailableConditionType); available != nil {
			updateConditionOnPromise(promise, *available)
		}
	}
	return changed
}

// deleteV1PromiseSteps deletes the Promise's requests before its steps, as the requests may still use
// what the steps made.
func (r *PromiseReconciler) deleteV1PromiseSteps(o opts, promise *platformv1alpha1.Promise) (ctrl.Result, error) {
	if controllerutil.ContainsFinalizer(promise, resourceRequestCleanupFinalizer) {
		if err := r.deleteResourceRequests(o, promise); err != nil {
			return ctrl.Result{}, err
		}
		return fastRequeue, nil
	}

	stepsGone, worksBeingRemoved, err := r.runPromiseDeleteSteps(o, promise)
	if err != nil {
		return ctrl.Result{}, err
	}
	if worksBeingRemoved {
		return fastRequeue, nil
	}
	if !stepsGone {
		return ctrl.Result{}, nil
	}
	controllerutil.RemoveFinalizer(promise, runDeleteWorkflowsFinalizer)
	return ctrl.Result{}, r.Client.Update(o.ctx, promise)
}

func (r *PromiseReconciler) runPromiseDeleteSteps(o opts, promise *platformv1alpha1.Promise) (stepsGone bool, worksBeingRemoved bool, err error) {
	promiseSteps, err := steps.BuildWorkflowSteps(promise, "", platformv1alpha1.WorkflowTypePromise)
	if err != nil {
		return false, false, err
	}

	jobs, err := promiseStepJobs(o, r.APIReader, promise)
	if err != nil {
		return false, false, err
	}

	workLabels := client.MatchingLabels(resourceutil.GetWorkLabels(promise.GetName(), "", "", "", platformv1alpha1.WorkTypePromise))
	works := &platformv1alpha1.WorkList{}
	if err := r.APIReader.List(o.ctx, works, client.InNamespace(platformv1alpha1.SystemNamespace), workLabels); err != nil {
		return false, false, err
	}

	usPromise, err := promise.ToUnstructured()
	if err != nil {
		return false, false, err
	}
	desiredState, err := steps.GenerateDesiredState(promiseSteps, usPromise, steps.Observed{Jobs: jobs, Works: works.Items}, platformv1alpha1.WorkflowActionDelete, time.Now())
	if err != nil {
		return false, false, err
	}
	if len(desiredState.Steps) == 0 {
		return true, false, nil
	}
	if err := apply.Objects(o.ctx, r.Client, desiredState.Objects); err != nil {
		return false, false, err
	}
	for i := range desiredState.WorksToRemove {
		if err := r.Client.Delete(o.ctx, &desiredState.WorksToRemove[i]); client.IgnoreNotFound(err) != nil {
			return false, false, err
		}
	}

	written, err := apply.Status(o.ctx, r.Client, promise, func(latest *platformv1alpha1.Promise) (bool, error) {
		changed := !equality.Semantic.DeepEqual(latest.Status.Kratix.Steps, desiredState.Steps)
		latest.Status.Kratix.Steps = desiredState.Steps
		return updateConditionOnPromise(latest, deleteWorkflowCompletedCondition(desiredState.Steps)) || changed, nil
	})
	if err != nil || written {
		return false, false, err
	}
	return allStepsSucceeded(desiredState.Steps), len(desiredState.WorksToRemove) > 0, nil
}

// removeWorksOfRemovedManifestsSteps deletes the Works of manifests
// steps that are no longer in workflowSteps.
func removeWorksOfRemovedManifestsSteps(ctx context.Context, c client.Client, workflowSteps steps.WorkflowSteps, works []platformv1alpha1.Work) error {
	manifestsSteps := map[string]bool{}
	for _, step := range workflowSteps.StepsInTraversalOrder {
		if step.Pipeline == nil {
			manifestsSteps[step.ID] = true
		}
	}

	for i := range works {
		stepID, isManifestsStepWork := works[i].Labels[steps.StepLabel]
		if !isManifestsStepWork || manifestsSteps[stepID] {
			continue
		}
		if err := c.Delete(ctx, &works[i]); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func removeWorksOfRemovedPipelineSteps(ctx context.Context, c client.Client, workflowSteps steps.WorkflowSteps, works []platformv1alpha1.Work) error {
	pipelineSteps := map[string]bool{}
	for _, step := range workflowSteps.StepsInTraversalOrder {
		if step.Pipeline != nil {
			pipelineSteps[step.ID] = true
		}
	}

	for i := range works {
		if _, isManifestsStepWork := works[i].Labels[steps.StepLabel]; isManifestsStepWork {
			continue
		}
		if works[i].Labels[platformv1alpha1.DryRunSummaryLabel] == "true" {
			continue
		}
		if pipelineSteps[works[i].Labels[platformv1alpha1.PipelineNameLabel]] {
			continue
		}
		if err := c.Delete(ctx, &works[i]); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}
