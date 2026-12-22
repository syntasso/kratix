package controller

import (
	"context"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/apply"
	"github.com/syntasso/kratix/lib/resourceutil"
	"github.com/syntasso/kratix/lib/steps"
)

func (r *PromiseReconciler) reconcilePromiseSteps(o opts, promise *platformv1alpha1.Promise, usPromise *unstructured.Unstructured) (stop bool, err error) {
	resourceOrPromiseSteps, err := steps.ReadResourceOrPromiseSteps(promise, "", platformv1alpha1.WorkflowTypePromise)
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

	desired, err := steps.DesiredForConfigure(resourceOrPromiseSteps, usPromise, steps.Observed{Jobs: jobs, Works: works.Items}, time.Now())
	if err != nil {
		return false, err
	}
	if err := apply.Objects(o.ctx, r.Client, desired.Objects); err != nil {
		return false, err
	}
	if err := removeWorksOfRemovedManifestsSteps(o.ctx, r.Client, resourceOrPromiseSteps, works.Items); err != nil {
		return false, err
	}

	written, err := apply.Status(o.ctx, r.Client, promise, func(latest *platformv1alpha1.Promise) (bool, error) {
		return setPromiseStepsStatus(latest, desired), nil
	})
	if err != nil || written {
		return true, err
	}
	return !allStepsSucceeded(desired.Steps), nil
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

// setPromiseStepsStatus also records the generation a starting Job runs for, so a step that fails on
// the Promise's first run shows as Stalled for that generation.
func setPromiseStepsStatus(promise *platformv1alpha1.Promise, desired steps.Desired) bool {
	changed := false
	if !equality.Semantic.DeepEqual(promise.Status.Kratix.Steps, desired.Steps) {
		promise.Status.Kratix.Steps = desired.Steps
		changed = true
	}
	if startsJob(desired.Objects) && promise.Status.ObservedGeneration != promise.GetGeneration() {
		promise.Status.ObservedGeneration = promise.GetGeneration()
		changed = true
	}
	if updateConditionOnPromise(promise, configureWorkflowCompletedCondition(desired.Steps)) {
		changed = true
	}
	return changed
}

func (r *PromiseReconciler) runPromiseDeleteSteps(o opts, promise *platformv1alpha1.Promise) (bool, error) {
	resourceOrPromiseSteps, err := steps.ReadResourceOrPromiseSteps(promise, "", platformv1alpha1.WorkflowTypePromise)
	if err != nil {
		return false, err
	}

	jobs, err := promiseStepJobs(o, r.APIReader, promise)
	if err != nil {
		return false, err
	}

	usPromise, err := promise.ToUnstructured()
	if err != nil {
		return false, err
	}
	desired, err := steps.DesiredForDelete(resourceOrPromiseSteps, usPromise, steps.Observed{Jobs: jobs}, time.Now())
	if err != nil {
		return false, err
	}
	if len(desired.Steps) == 0 {
		return true, nil
	}
	if err := apply.Objects(o.ctx, r.Client, desired.Objects); err != nil {
		return false, err
	}

	written, err := apply.Status(o.ctx, r.Client, promise, func(latest *platformv1alpha1.Promise) (bool, error) {
		changed := !equality.Semantic.DeepEqual(latest.Status.Kratix.Steps, desired.Steps)
		latest.Status.Kratix.Steps = desired.Steps
		return updateConditionOnPromise(latest, deleteWorkflowCompletedCondition(desired.Steps)) || changed, nil
	})
	if err != nil || written {
		return false, err
	}
	return allStepsSucceeded(desired.Steps), nil
}

// removeWorksOfRemovedManifestsSteps deletes the Works of manifests
// steps that are no longer in resourceOrPromiseSteps.
func removeWorksOfRemovedManifestsSteps(ctx context.Context, c client.Client, resourceOrPromiseSteps steps.ResourceOrPromiseSteps, works []platformv1alpha1.Work) error {
	manifestsSteps := map[string]bool{}
	for _, step := range resourceOrPromiseSteps.StepsInTraversalOrder {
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
