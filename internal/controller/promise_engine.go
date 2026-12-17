package controller

import (
	"time"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/apply"
	"github.com/syntasso/kratix/lib/steps"
)

func (r *PromiseReconciler) reconcilePromiseSteps(o opts, promise *platformv1alpha1.Promise, usPromise *unstructured.Unstructured) (bool, error) {
	graph, err := steps.Build(promise, "", platformv1alpha1.WorkflowTypePromise)
	if err != nil {
		return false, err
	}

	jobs, err := promiseStepJobs(o, r.Client, promise)
	if err != nil {
		return false, err
	}

	decision, err := steps.Decide(graph, usPromise, steps.Seen{Jobs: jobs}, time.Now())
	if err != nil {
		return false, err
	}
	if err := apply.Objects(o.ctx, r.Client, decision.Objects); err != nil {
		return false, err
	}

	written, err := apply.Status(o.ctx, r.Client, promise, func(latest *platformv1alpha1.Promise) (bool, error) {
		return setPromiseStepsStatus(latest, decision), nil
	})
	if err != nil || written {
		return true, err
	}
	return !allStepsSucceeded(decision.Steps), nil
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
func setPromiseStepsStatus(promise *platformv1alpha1.Promise, decision steps.Decision) bool {
	changed := false
	if !equality.Semantic.DeepEqual(promise.Status.Kratix.Steps, decision.Steps) {
		promise.Status.Kratix.Steps = decision.Steps
		changed = true
	}
	if startsJob(decision.Objects) && promise.Status.ObservedGeneration != promise.GetGeneration() {
		promise.Status.ObservedGeneration = promise.GetGeneration()
		changed = true
	}
	if len(decision.Steps) > 0 && updateConditionOnPromise(promise, configureWorkflowCompletedCondition(decision.Steps)) {
		changed = true
	}
	return changed
}

func (r *PromiseReconciler) runPromiseDeleteSteps(o opts, promise *platformv1alpha1.Promise) (bool, error) {
	graph, err := steps.Build(promise, "", platformv1alpha1.WorkflowTypePromise)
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
	decision, err := steps.DecideDelete(graph, usPromise, steps.Seen{Jobs: jobs}, time.Now())
	if err != nil {
		return false, err
	}
	if len(decision.Steps) == 0 {
		return true, nil
	}
	if err := apply.Objects(o.ctx, r.Client, decision.Objects); err != nil {
		return false, err
	}

	written, err := apply.Status(o.ctx, r.Client, promise, func(latest *platformv1alpha1.Promise) (bool, error) {
		changed := !equality.Semantic.DeepEqual(latest.Status.Kratix.Steps, decision.Steps)
		latest.Status.Kratix.Steps = decision.Steps
		return updateConditionOnPromise(latest, deleteWorkflowCompletedCondition(decision.Steps)) || changed, nil
	})
	if err != nil || written {
		return false, err
	}
	return allStepsSucceeded(decision.Steps), nil
}
