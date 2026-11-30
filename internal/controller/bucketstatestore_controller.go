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

	"github.com/go-logr/logr"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/logging"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// BucketStateStoreReconciler reconciles a BucketStateStore object
type BucketStateStoreReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	Log             logr.Logger
	EventRecorder   events.EventRecorder
	RepositoryCache RepositoryCache
}

//+kubebuilder:rbac:groups=platform.kratix.io,resources=bucketstatestores,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=platform.kratix.io,resources=bucketstatestores/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=platform.kratix.io,resources=bucketstatestores/finalizers,verbs=update
//+kubebuilder:rbac:groups=platform.kratix.io,resources=destinations,verbs=get;list;watch

// Reconcile reconciles a BucketStateStore object.
func (r *BucketStateStoreReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	logger := r.Log.WithValues(
		"controller", "bucketStateStore",
		"name", req.Name,
	)

	return withTrace(logger, func() (ctrl.Result, error) {
		bucketStateStoreCtx, err := r.newReconcileContext(ctx, logger, req)
		if err != nil {
			logging.Error(logger, err, "unable to setup resources for reconciliation")
			return ctrl.Result{}, err
		}
		if bucketStateStoreCtx == nil {
			return ctrl.Result{}, nil
		}

		return bucketStateStoreCtx.Reconcile()
	})
}

func (r *BucketStateStoreReconciler) newReconcileContext(ctx context.Context, logger logr.Logger, req ctrl.Request) (*stateStoreReconcileContext, error) { //nolint:dupl
	bucketStateStore := &v1alpha1.BucketStateStore{}
	if err := r.Get(ctx, client.ObjectKey{Name: req.Name}, bucketStateStore); err != nil {
		if errors.IsNotFound(err) {
			deleted := &v1alpha1.BucketStateStore{ObjectMeta: metav1.ObjectMeta{Name: req.Name}}
			deleted.GetObjectKind().SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("BucketStateStore"))
			return nil, r.RepositoryCache.Cleanup(deleted)
		}
		return nil, NewInitialiseWriterError(err)
	}
	// Typed objects are not guaranteed to carry TypeMeta: a known upstream
	// controller-runtime behaviour leaves the GVK unset on objects returned from
	// some client operations. Downstream logic keys off the Kind for the
	// repository cache lookup, so set the GVK explicitly.
	bucketStateStore.GetObjectKind().SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("BucketStateStore"))

	stateStoreCtx := &stateStoreReconcileContext{
		ctx:             ctx,
		controller:      "BucketStateStore",
		logger:          logger.WithValues("generation", bucketStateStore.GetGeneration()),
		client:          r.Client,
		stateStore:      bucketStateStore,
		repositoryCache: r.RepositoryCache,
		eventRecorder:   r.EventRecorder,
	}

	secret, err := fetchSecret(ctx, logger, r.Client, bucketStateStore)
	if err != nil {
		if r.RepositoryCache.Cleanup(bucketStateStore) != nil {
			logging.Debug(logger, "failed to clean up repository cache")
		}
		if !bucketStateStore.GetDeletionTimestamp().IsZero() {
			stateStoreCtx.secretErr = err
			return stateStoreCtx, nil
		}
		if updateErr := stateStoreCtx.updateFinalizer(); updateErr != nil {
			return nil, updateErr
		}
		return nil, stateStoreCtx.setNotReadyStatus(err)
	}

	stateStoreCtx.stateStoreSecret = secret

	return stateStoreCtx, nil
}

func (r *BucketStateStoreReconciler) findStateStoresReferencingSecret() handler.MapFunc {
	return func(ctx context.Context, secret client.Object) []reconcile.Request {
		stateStoreList := &v1alpha1.BucketStateStoreList{}
		return constructRequestsForStateStoresReferencingSecret(ctx, r.Client, r.Log, secret, stateStoreList)
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *BucketStateStoreReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Create an index on the secret reference if auth method is access key
	err := mgr.GetFieldIndexer().IndexField(context.Background(), &v1alpha1.BucketStateStore{}, secretRefFieldName,
		func(rawObj client.Object) []string {
			stateStore := rawObj.(*v1alpha1.BucketStateStore)
			if stateStore.Spec.AuthMethod == v1alpha1.AuthMethodAccessKey {
				if validateErr := stateStore.ValidateSecretRef(); validateErr != nil {
					return nil
				}
				return []string{secretRefIndexKey(stateStore.Spec.SecretRef.Name, stateStore.Spec.SecretRef.Namespace)}
			}
			return nil
		},
	)
	if err != nil {
		return err
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.BucketStateStore{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.findStateStoresReferencingSecret()),
		).
		Watches(
			&v1alpha1.Destination{},
			handler.EnqueueRequestsFromMapFunc(stateStoreRequestsForDestination(
				r.Client, "BucketStateStore", func() client.Object { return &v1alpha1.BucketStateStore{} },
			)),
		).
		Complete(r)
}
