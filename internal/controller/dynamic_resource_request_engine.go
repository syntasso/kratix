package controller

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/logging"
	"github.com/syntasso/kratix/lib/apply"
	"github.com/syntasso/kratix/lib/steps"
)

func isWrittenAsV1(promise *v1alpha1.Promise) bool {
	_, ok := promise.GetAnnotations()[v1alpha1.V1SpecAnnotation]
	return ok
}

// reconcileWithEngine needs no requeue: the controller watches the Jobs it owns.
func (r *DynamicResourceRequestController) reconcileWithEngine(ctx context.Context, logger logr.Logger,
	promise *v1alpha1.Promise, rr *unstructured.Unstructured, promiseVersion string,
) (ctrl.Result, error) {
	graph, err := steps.Build(promise, promiseVersion)
	if err != nil {
		logging.Error(logger, err, "failed to read the Promise's steps")
		return ctrl.Result{}, err
	}

	jobs := &batchv1.JobList{}
	if err := r.Client.List(ctx, jobs,
		client.InNamespace(promise.ResourceWorkflowNamespaceFor(rr.GetNamespace(), false)),
		client.MatchingLabels{
			v1alpha1.PromiseNameLabel:  promise.GetName(),
			v1alpha1.ResourceNameLabel: rr.GetName(),
		},
		client.HasLabels{steps.StepLabel},
	); err != nil {
		return ctrl.Result{}, err
	}

	decision, err := steps.Decide(graph, rr, steps.Seen{Jobs: jobs.Items}, time.Now())
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, apply.Objects(ctx, r.Client, decision.Objects)
}
