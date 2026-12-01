package controller

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/go-logr/logr"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/logging"
	v1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	waitForDestinationsFinalizer                     = v1alpha1.KratixPrefix + "wait-for-destinations"
	StateStoreDestinationsDeletedConditionType       = "DestinationsDeleted"
	StateStoreWaitingForDestinationsConditionReason  = "WaitingForDestinations"
	stateStoreWaitingForDestinationsConditionMessage = "Waiting for Destinations to be deleted: "
)

type StateStore interface {
	client.Object
	GetName() string
	GetStatus() *v1alpha1.StateStoreStatus
	SetStatus(status v1alpha1.StateStoreStatus)
	GetSecretRef() *v1.SecretReference
	GetDelivery() *v1alpha1.Delivery
	GetGeneration() int64
	GetObservedGeneration() int64
	SetObservedGeneration(generation int64) bool
	Ready() bool
}

func fetchSecret(ctx context.Context, logger logr.Logger, client client.Client, stateStore StateStore) (v1.Secret, *StateStoreError) {
	secretRef := stateStore.GetSecretRef()

	if secretRef == nil {
		return v1.Secret{}, nil
	}
	secret := v1.Secret{}
	if secretRef.Namespace == "" {
		secretRef.Namespace = "default"
	}

	secretName := types.NamespacedName{
		Name:      secretRef.Name,
		Namespace: secretRef.Namespace,
	}

	if err := client.Get(ctx, secretName, &secret); err != nil {
		if kerrors.IsNotFound(err) {
			logging.Error(
				logger, err, "secret not found",
				"secretName", secretRef.Name,
				"secretNamespace", secretRef.Namespace,
			)
			return v1.Secret{}, NewSecretNotFoundError(secretRef)
		}
		return v1.Secret{}, NewStateStoreError(err)
	}
	return secret, nil
}

func secretRefIndexKey(secretName, secretNamespace string) string {
	return fmt.Sprintf("%s.%s", secretNamespace, secretName)
}

func constructRequestsForStateStoresReferencingSecret(ctx context.Context, k8sclient client.Client, logger logr.Logger, secret client.Object, stateStoreList client.ObjectList) []reconcile.Request {
	if err := k8sclient.List(ctx, stateStoreList, client.MatchingFields{
		secretRefFieldName: secretRefIndexKey(secret.GetName(), secret.GetNamespace()),
	}); err != nil {
		logging.Error(logger, err, "error listing bucket state stores for secret")
		return nil
	}

	items, err := meta.ExtractList(stateStoreList)
	if err != nil {
		logging.Error(logger, err, "error extracting list items")
		return nil
	}

	var requests []reconcile.Request
	for _, stateStore := range items {
		stateStore := stateStore.(StateStore)
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: stateStore.GetNamespace(),
				Name:      stateStore.GetName(),
			},
		})
	}
	return requests
}

type stateStoreReconcileContext struct {
	ctx        context.Context
	controller string

	logger        logr.Logger
	client        client.Client
	eventRecorder events.EventRecorder

	stateStore       StateStore
	stateStoreSecret v1.Secret
	secretErr        *StateStoreError
	repositoryCache  RepositoryCache
}

func (reconcileCtx *stateStoreReconcileContext) Reconcile() (ctrl.Result, error) {
	if !reconcileCtx.stateStore.GetDeletionTimestamp().IsZero() {
		return reconcileCtx.reconcileDeletion()
	}

	if err := reconcileCtx.updateFinalizer(); err != nil {
		return ctrl.Result{}, err
	}

	if reconcileCtx.stateStore.GetGeneration() != reconcileCtx.stateStore.GetObservedGeneration() {
		if err := reconcileCtx.repositoryCache.Cleanup(reconcileCtx.stateStore); err != nil {
			return ctrl.Result{}, err
		}
	}

	repository, err := reconcileCtx.repositoryCache.InitRepository(
		reconcileCtx.logger,
		reconcileCtx.stateStore,
		reconcileCtx.stateStoreSecret,
	)
	if err != nil {
		logging.Error(reconcileCtx.logger, err, "unable to get repository")
		if err := reconcileCtx.setNotReadyStatus(err); err != nil {
			return ctrl.Result{}, err
		}
		return defaultRequeue, nil
	}
	repository.Lock()
	defer repository.Unlock()

	if err := repository.Writer.ValidatePermissions(); err != nil {
		logging.Error(reconcileCtx.logger, err, "unable to validate permissions")
		_ = reconcileCtx.repositoryCache.Cleanup(reconcileCtx.stateStore)
		if err := reconcileCtx.setNotReadyStatus(NewValidatePermissionsError(err)); err != nil {
			return ctrl.Result{}, err
		}
		return defaultRequeue, nil
	}

	if err := reconcileCtx.setReadyStatus(); err != nil {
		if kerrors.IsConflict(err) {
			return fastRequeue, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// updateFinalizer does not end the reconcile, because the controller ignores
// changes that only touch metadata and would not reconcile again.
func (reconcileCtx *stateStoreReconcileContext) updateFinalizer() error {
	waitingFor, err := reconcileCtx.destinationsToWaitFor()
	if err != nil {
		return err
	}
	store := reconcileCtx.stateStore
	var changed bool
	if len(waitingFor) > 0 {
		changed = controllerutil.AddFinalizer(store, waitForDestinationsFinalizer)
	} else {
		changed = controllerutil.RemoveFinalizer(store, waitForDestinationsFinalizer)
	}
	if !changed {
		return nil
	}
	return reconcileCtx.update()
}

// update keeps the GVK, which the client clears on typed objects and the
// repository cache and Destination lookup need.
func (reconcileCtx *stateStoreReconcileContext) update() error {
	gvk := reconcileCtx.stateStore.GetObjectKind().GroupVersionKind()
	err := reconcileCtx.client.Update(reconcileCtx.ctx, reconcileCtx.stateStore)
	reconcileCtx.stateStore.GetObjectKind().SetGroupVersionKind(gvk)
	return err
}

func (reconcileCtx *stateStoreReconcileContext) reconcileDeletion() (ctrl.Result, error) {
	store := reconcileCtx.stateStore
	if !controllerutil.ContainsFinalizer(store, waitForDestinationsFinalizer) {
		return ctrl.Result{}, reconcileCtx.repositoryCache.Cleanup(store)
	}

	// The generation changes when deletion starts, so the repository is not
	// cleaned up here: Destinations and WorkPlacements still need it to remove
	// their files.
	initErr := reconcileCtx.secretErr
	if initErr == nil {
		_, initErr = reconcileCtx.repositoryCache.InitRepository(reconcileCtx.logger, store, reconcileCtx.stateStoreSecret)
	}
	waitResult := ctrl.Result{}
	if initErr != nil {
		logging.Error(reconcileCtx.logger, initErr, "unable to get repository")
		waitResult = defaultRequeue
		if err := reconcileCtx.setNotReadyStatus(initErr); err != nil {
			return ctrl.Result{}, err
		}
	}

	waitingFor, err := reconcileCtx.destinationsToWaitFor()
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(waitingFor) > 0 {
		if err := reconcileCtx.setWaitingForDestinationsStatus(waitingFor); err != nil {
			if kerrors.IsConflict(err) {
				return fastRequeue, nil
			}
			return ctrl.Result{}, err
		}
		return waitResult, nil
	}

	return ctrl.Result{}, reconcileCtx.release()
}

func (reconcileCtx *stateStoreReconcileContext) release() error {
	controllerutil.RemoveFinalizer(reconcileCtx.stateStore, waitForDestinationsFinalizer)
	if err := reconcileCtx.update(); err != nil {
		return err
	}
	return reconcileCtx.repositoryCache.Cleanup(reconcileCtx.stateStore)
}

func (reconcileCtx *stateStoreReconcileContext) destinationsToWaitFor() ([]string, error) {
	store := reconcileCtx.stateStore
	return cleanupAllDestinations(reconcileCtx.ctx, reconcileCtx.client, store.GetObjectKind().GroupVersionKind().Kind, store.GetName())
}

// cleanupAllDestinations leaves out Destinations with cleanup none, as they
// do not remove anything from the store when they are deleted.
func cleanupAllDestinations(ctx context.Context, c client.Client, storeKind, storeName string) ([]string, error) {
	destinations := &v1alpha1.DestinationList{}
	if err := c.List(ctx, destinations, client.MatchingFields{
		v1alpha1.DestinationStateStoreRefIndex: stateStoreRefKey(storeKind, storeName),
	}); err != nil {
		return nil, err
	}

	var names []string
	for _, destination := range destinations.Items {
		if destination.GetCleanup() == v1alpha1.DestinationCleanupAll {
			names = append(names, destination.GetName())
		}
	}
	sort.Strings(names)
	return names, nil
}

func (reconcileCtx *stateStoreReconcileContext) setWaitingForDestinationsStatus(destinationNames []string) error {
	return reconcileCtx.setStatus(reconcileCtx.stateStore.GetStatus().Status, metav1.Condition{
		Type:    StateStoreDestinationsDeletedConditionType,
		Reason:  StateStoreWaitingForDestinationsConditionReason,
		Message: stateStoreWaitingForDestinationsConditionMessage + strings.Join(destinationNames, ", "),
		Status:  metav1.ConditionFalse,
	}, func() {})
}

// stateStoreRequestsForDestination asks for a store only when it is being
// deleted or its finalizer needs to change, so changes to Destinations do not
// make every store validate its permissions again.
func stateStoreRequestsForDestination(c client.Client, kind string, newStore func() client.Object) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		ref := obj.(*v1alpha1.Destination).Spec.StateStoreRef
		if ref == nil || ref.Kind != kind {
			return nil
		}
		store := newStore()
		if err := c.Get(ctx, client.ObjectKey{Name: ref.Name}, store); err != nil {
			return nil
		}
		request := []reconcile.Request{{NamespacedName: types.NamespacedName{Name: ref.Name}}}
		if !store.GetDeletionTimestamp().IsZero() {
			return request
		}
		waitingFor, err := cleanupAllDestinations(ctx, c, kind, ref.Name)
		if err != nil {
			return request
		}
		if controllerutil.ContainsFinalizer(store, waitForDestinationsFinalizer) == (len(waitingFor) > 0) {
			return nil
		}
		return request
	}
}

func (reconcileCtx *stateStoreReconcileContext) setNotReadyStatus(err *StateStoreError) error {
	return reconcileCtx.setStatus(StatusNotReady, metav1.Condition{
		Type:    StateStoreReadyConditionType,
		Reason:  err.Reason,
		Message: err.Message,
		Status:  metav1.ConditionFalse,
	}, func() { reconcileCtx.recordNotReadyEvent(err) })
}

func (reconcileCtx *stateStoreReconcileContext) setReadyStatus() error {
	return reconcileCtx.setStatus(StatusReady, metav1.Condition{
		Type:    StateStoreReadyConditionType,
		Reason:  StateStoreReadyConditionReason,
		Message: StateStoreReadyConditionMessage,
		Status:  metav1.ConditionTrue,
	}, reconcileCtx.recordReadyEvent)
}

func (reconcileCtx *stateStoreReconcileContext) setStatus(status string, condition metav1.Condition, recordEvent func()) error {
	genChanged := reconcileCtx.stateStore.SetObservedGeneration(reconcileCtx.stateStore.GetGeneration())
	stateStoreStatus := reconcileCtx.stateStore.GetStatus().DeepCopy()
	stateStoreStatus.Status = status

	if !meta.SetStatusCondition(&stateStoreStatus.Conditions, condition) && !genChanged {
		return nil
	}

	reconcileCtx.stateStore.SetStatus(*stateStoreStatus)
	recordEvent()
	gvk := reconcileCtx.stateStore.GetObjectKind().GroupVersionKind()
	err := reconcileCtx.client.Status().Update(reconcileCtx.ctx, reconcileCtx.stateStore)
	reconcileCtx.stateStore.GetObjectKind().SetGroupVersionKind(gvk)
	return err
}

func (reconcileCtx *stateStoreReconcileContext) recordReadyEvent() {
	eventMessage := fmt.Sprintf("%s %q is ready",
		reconcileCtx.stateStore.GetObjectKind().GroupVersionKind().Kind,
		reconcileCtx.stateStore.GetName(),
	)
	reconcileCtx.eventRecorder.Eventf(reconcileCtx.stateStore, nil, v1.EventTypeNormal, "Ready", "Ready", "%s", eventMessage)
}

func (reconcileCtx *stateStoreReconcileContext) recordNotReadyEvent(err *StateStoreError) {
	reconcileCtx.eventRecorder.Eventf(reconcileCtx.stateStore, nil, v1.EventTypeWarning, "NotReady", "NotReady", "%s", err.Message)
}

type StateStoreError struct {
	error
	Reason  string
	Message string
}

func (e *StateStoreError) Error() string {
	return e.error.Error()
}

func NewInitialiseWriterError(err error) *StateStoreError {
	return &StateStoreError{
		error:   err,
		Reason:  StateStoreNotReadyErrorInitialisingWriterReason,
		Message: err.Error(),
	}
}

func NewValidatePermissionsError(err error) *StateStoreError {
	return &StateStoreError{
		error:   err,
		Reason:  StateStoreNotReadyErrorValidatingPermissionsReason,
		Message: fmt.Sprintf("%s: %s", StateStoreNotReadyErrorValidatingPermissionsMessage, err.Error()),
	}
}

func NewSecretNotFoundError(secretRef *v1.SecretReference) *StateStoreError {
	message := fmt.Sprintf("Secret %s not found in namespace %s", secretRef.Name, secretRef.Namespace)
	return &StateStoreError{
		error:   errors.New(message),
		Reason:  "SecretNotFound",
		Message: message,
	}
}

func NewStateStoreError(err error) *StateStoreError {
	return &StateStoreError{
		error:   err,
		Reason:  "StateStoreError",
		Message: err.Error(),
	}
}
