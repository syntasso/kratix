package controller

import (
	"context"

	"github.com/go-logr/logr"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/delivery"
	"github.com/syntasso/kratix/lib/workflow"
	"github.com/syntasso/kratix/lib/writers"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func SetReconcileConfigureWorkflow(f func(workflow.Opts) (bool, error)) {
	reconcileConfigure = f
}

func SetReconcileDeleteWorkflow(f func(workflow.Opts) (bool, error)) {
	reconcileDelete = f
}

func SetNewS3Writer(f func(logger logr.Logger, stateStoreSpec v1alpha1.BucketStateStoreSpec, destinationPath string,
	creds map[string][]byte) (writers.StateStoreWriter, error)) {
	newS3Writer = f
}

func ResourceNameLabelValue(resourceName string) string {
	return resourceNameLabelValue(resourceName)
}

func SetNewGitWriter(f func(logger logr.Logger, stateStoreSpec v1alpha1.GitStateStoreSpec, destinationPath string,
	creds map[string][]byte) (writers.StateStoreWriter, error)) {
	newGitWriter = func(logger logr.Logger, stateStoreSpec v1alpha1.GitStateStoreSpec, destinationPath string,
		creds map[string][]byte, _ ...writers.GitWriterOption) (writers.StateStoreWriter, error) {
		return f(logger, stateStoreSpec, destinationPath, creds)
	}
}

func WriterForDelivery(store StateStore, base writers.StateStoreWriter, creds map[string][]byte) (delivery.Writer, *StateStoreError) {
	return writerForDelivery(store, base, creds)
}

func WorkPlacementReconcilePredicate() predicate.Funcs {
	return workPlacementReconcilePredicate()
}

func WorkPlacementStatusUpdatePredicate() predicate.Funcs {
	return workPlacementStatusUpdatePredicate()
}

func PromiseForRevision(ctx context.Context, obj client.Object) []reconcile.Request {
	return promiseForRevision(ctx, obj)
}

func PromiseRevisionAnnotationChangedPredicate() predicate.Predicate {
	return promiseRevisionAnnotationChangedPredicate()
}

func WithTrace(logger logr.Logger, reconcileFunc func() (ctrl.Result, error)) (ctrl.Result, error) {
	return withTrace(logger, reconcileFunc)
}

var DryRunWorksFailure = worksFailure

var ResourceWorksNamespaceAndLabels = resourceWorksNamespaceAndLabels

const DryRunWorksTimeout = dryRunWorksTimeout

const DryRunFinalizer = dryRunFinalizer

var DryRunRequestName = dryRunRequestName

func WorkPlacementsForStateStore(r *WorkPlacementReconciler, stateStoreKind string) func(context.Context, client.Object) []reconcile.Request {
	return r.workPlacementsForStateStore(stateStoreKind)
}

func EnsureComponentDryRuns(
	ctx context.Context,
	r *DryRunReconciler,
	dryRun *v1alpha1.DryRun,
	promise *v1alpha1.Promise,
	requestName, namespace string,
) ([]string, []v1alpha1.DryRunComponentStatus, error) {
	target := &dryRunTarget{promise: promise, request: types.NamespacedName{Name: requestName, Namespace: namespace}}
	result, err := r.ensureComponentDryRuns(ctx, logr.Discard(), dryRun, target, namespace)
	return result.ensured, result.unsupported, err
}

func WriteDryRunSummary(
	ctx context.Context, r *DryRunReconciler, dryRun *v1alpha1.DryRun, promise, versionedPromise *v1alpha1.Promise, requestName string,
) error {
	target := &dryRunTarget{
		promise:     versionedPromise,
		request:     types.NamespacedName{Name: requestName, Namespace: dryRun.Namespace},
		liveRequest: types.NamespacedName{Name: dryRun.Spec.ResourceRequestRef.Name, Namespace: liveRequestNamespace(dryRun)},
	}
	return r.writeSummary(ctx, logr.Discard(), dryRun, promise, target, dryRun.Namespace, nil, nil)
}

func EnsureDryRunSummary(
	ctx context.Context, r *DynamicResourceRequestController, rr *unstructured.Unstructured, promise *v1alpha1.Promise,
) error {
	return r.ensureDryRunSummary(ctx, logr.Discard(), rr, promise)
}

func StateStoreObservedGenerationChangedPredicate() predicate.Funcs {
	return stateStoreObservedGenerationChanged()
}

func StateStoreChangedPredicate() predicate.Funcs {
	return stateStoreChangedPredicate()
}
