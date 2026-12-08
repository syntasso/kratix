package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/sergi/go-diff/diffmatchpatch"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/lib/hash"
	"github.com/syntasso/kratix/lib/objectutil"
	"github.com/syntasso/kratix/lib/resourceutil"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

//+kubebuilder:rbac:groups=platform.kratix.io,resources=dryruns,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=platform.kratix.io,resources=dryruns/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=platform.kratix.io,resources=dryruns/finalizers,verbs=update
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles,verbs=get;list;create;update;delete
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;create;update;delete

const dryRunCompletedCondition = "Completed"

// dryRunComponentsSucceededCondition reports whether a compound request's preview is
// COMPLETE. Kept separate from Completed, which only says the run finished -- a
// compound run that wrote a partial summary is Completed=True but not complete.
const dryRunComponentsSucceededCondition = "ComponentsSucceeded"

// componentDryRunTimeout bounds how long a compound dry run waits for its
// component dry runs before writing a partial summary. A component whose
// pipeline crash-loops never reports a condition at all, so without a bound the
// compound dry run would wait forever.
const componentDryRunTimeout = 10 * time.Minute

// dryRunWorksTimeout bounds how long a dry run waits for its Works once its
// pipeline has completed. Works that fail to write are retried, so a dry run only
// fails on its Works if they are still not ready after this.
const dryRunWorksTimeout = 2 * time.Minute

type DryRunReconciler struct {
	Client    client.Client
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Log       logr.Logger
}

// dryRunFinalizer holds a DryRun until its throwaway request, binding, summary Works and
// read access to the live request are gone. The request and the read access can live in
// other namespaces, so owner references can't clean them up.
const dryRunFinalizer = v1alpha1.KratixPrefix + "dry-run-cleanup"

// dryRunOwnerNamespaceLabel goes with DryRunOwnerLabel: DryRun names are only unique per
// namespace, and DryRuns from many namespaces can share one dry-run pipeline namespace.
const dryRunOwnerNamespaceLabel = v1alpha1.KratixPrefix + "dry-run-owner-namespace"

const dryRunCleanupRequeue = 5 * time.Second

// dryRunRequestName names the throwaway request. In a shared dry-run pipeline namespace the
// DryRun's namespace goes into the hash, so same-named DryRuns from different namespaces
// don't share a request.
func dryRunRequestName(dryRun *v1alpha1.DryRun, requestNamespace string) string {
	name := "kratix-dry-run-" + dryRun.Name
	if requestNamespace == dryRun.Namespace {
		return objectutil.GenerateDeterministicObjectName(name)
	}
	return objectutil.GenerateDeterministicObjectName(name, dryRun.Namespace+"/"+dryRun.Name)
}

func dryRunBindingName(requestName, promiseName string) string {
	return objectutil.GenerateDeterministicObjectName(fmt.Sprintf("%s-%s", requestName, promiseName))
}

func dryRunOwnerLabels(dryRun *v1alpha1.DryRun) map[string]string {
	return map[string]string{
		v1alpha1.DryRunOwnerLabel: dryRun.Name,
		dryRunOwnerNamespaceLabel: dryRun.Namespace,
	}
}

// dryRunLiveReaderName names the Role and RoleBinding that let a DryRun's pipelines read the
// live request. DryRuns from many namespaces can preview requests in the same namespace.
func dryRunLiveReaderName(dryRun *v1alpha1.DryRun) string {
	return objectutil.GenerateDeterministicObjectName(
		"kratix-dry-run-read-"+dryRun.Name, dryRun.Namespace+"/"+dryRun.Name)
}

func liveRequestNamespace(dryRun *v1alpha1.DryRun) string {
	if ns := dryRun.Spec.ResourceRequestRef.Namespace; ns != "" {
		return ns
	}
	return dryRun.Namespace
}

func ownedByDryRun(obj metav1.Object, dryRun *v1alpha1.DryRun) bool {
	objLabels := obj.GetLabels()
	if objLabels[v1alpha1.DryRunOwnerLabel] != dryRun.Name {
		return false
	}
	if ownerNamespace, ok := objLabels[dryRunOwnerNamespaceLabel]; ok {
		return ownerNamespace == dryRun.Namespace
	}
	return obj.GetNamespace() == dryRun.Namespace
}

func (r *DryRunReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := r.Log.WithValues("dryrun", req.NamespacedName)

	dryRun := &v1alpha1.DryRun{}
	if err := r.Client.Get(ctx, req.NamespacedName, dryRun); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !dryRun.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, logger, dryRun)
	}

	if controllerutil.AddFinalizer(dryRun, dryRunFinalizer) {
		if err := r.Client.Update(ctx, dryRun); err != nil {
			return ctrl.Result{}, err
		}
	}

	if isDryRunCompleted(dryRun) {
		return ctrl.Result{}, nil
	}

	promise := &v1alpha1.Promise{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: dryRun.Spec.PromiseRef.Name}, promise); err != nil {
		return ctrl.Result{}, fmt.Errorf("fetching promise %q: %w", dryRun.Spec.PromiseRef.Name, err)
	}

	revision, err := r.promiseRevision(ctx, promise, dryRunPinnedVersion(dryRun))
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("resolving promise revision for dry run: %w", err)
	}

	versionedPromise := promise.DeepCopy()
	versionedPromise.Spec = revision.Spec.PromiseSpec
	gvk, _, err := versionedPromise.GetAPI()
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("getting GVK from promise revision %q: %w", revision.Name, err)
	}

	if dryRun.Status.PromiseVersion == "" {
		dryRun.Status.PromiseVersion = revision.Spec.Version
		return ctrl.Result{}, r.Client.Status().Update(ctx, dryRun)
	}

	if !revision.Spec.PromiseSpec.Workflows.Config.SupportsDryRun() {
		return ctrl.Result{}, r.markDryRunFailed(ctx, dryRun,
			fmt.Sprintf("Promise %s revision %s does not support dry runs", promise.Name, revision.Spec.Version))
	}

	requestNamespace := versionedPromise.ResourceWorkflowNamespaceFor(dryRun.Namespace, true)
	requestName := dryRunRequestName(dryRun, requestNamespace)
	bindingChanged, err := r.ensureDryRunBinding(ctx, promise.Name, requestName, requestNamespace, revision.Spec.Version)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create DryRun ResourceBinding: %w", err)
	}
	if bindingChanged {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	if err := r.ensureLiveRequestAccess(ctx, logger, dryRun, versionedPromise, revision.Spec.Version, requestNamespace); err != nil {
		return ctrl.Result{}, fmt.Errorf("granting dry-run pipelines read access to the live request: %w", err)
	}

	if err := r.ensureDryRunRequest(ctx, dryRun, gvk, requestName, requestNamespace); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create DryRun request: %w", err)
	}

	rrObj := &unstructured.Unstructured{}
	rrObj.SetGroupVersionKind(*gvk)
	if err := r.Client.Get(ctx, types.NamespacedName{Name: requestName, Namespace: requestNamespace}, rrObj); err != nil {
		if apierrors.IsNotFound(err) {
			return fastRequeue, nil
		}
		return ctrl.Result{}, err
	}

	// A failed pipeline writes no Works at all, so WorksSucceeded never appears -- it is
	// absent rather than False. Without this check the dry run waits forever on a
	// condition that is never coming. ConfigureWorkflowCompleted is where Kratix
	// actually reports the failure.
	configureCompleted := resourceutil.GetCondition(rrObj, resourceutil.ConfigureWorkflowCompletedCondition)
	if configureCompleted != nil && configureCompleted.Status == corev1.ConditionFalse &&
		configureCompleted.Reason == resourceutil.ConfigureWorkflowCompletedFailedReason {
		return ctrl.Result{}, r.markDryRunFailed(ctx, dryRun, configureCompleted.Message)
	}

	worksSucceeded := resourceutil.GetCondition(rrObj, resourceutil.WorksSucceededCondition)
	if worksSucceeded == nil || worksSucceeded.Status != corev1.ConditionTrue {
		if reason := worksFailure(configureCompleted, worksSucceeded, time.Now()); reason != "" {
			return ctrl.Result{}, r.markDryRunFailed(ctx, dryRun, reason)
		}
		logger.Info("waiting for Request WorksSucceeded", "requestName", requestName)
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	namespace := namespaceOrSystem(dryRun.Namespace)

	// Compound Promises: the pipeline output may contain component resource
	// requests, labelled by the compound workflow. Raise a DryRun for each so the
	// preview covers what the components would change, not just the request YAML.
	componentResult, err := r.ensureComponentDryRuns(ctx, logger, dryRun, versionedPromise, requestName, requestNamespace, namespace)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("ensuring component dry runs: %w", err)
	}

	children, err := r.componentDryRuns(ctx, dryRun, namespace)
	if err != nil {
		return ctrl.Result{}, err
	}

	// The client is cache-backed, so a component DryRun created moments ago may not
	// be listed yet. Without this the compound run would see zero components and
	// write a summary with no component sections at all.
	if len(children) < len(componentResult.ensured) {
		logger.Info("waiting for component dry runs to appear in cache",
			"expected", len(componentResult.ensured), "listed", len(children))
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	components := append(componentStatuses(children), componentResult.unsupported...)
	sort.Slice(components, func(i, j int) bool {
		if components[i].Promise == components[j].Promise {
			return components[i].Request < components[j].Request
		}
		return components[i].Promise < components[j].Promise
	})

	// Surface the component tree in status while the preview is still running, so a
	// consumer can see its shape and progress without parsing the summary markdown.
	if err := r.syncComponentStatus(ctx, dryRun, components); err != nil {
		return ctrl.Result{}, err
	}

	if pending := pendingComponentDryRuns(children); len(pending) > 0 {
		if time.Since(dryRun.CreationTimestamp.Time) < componentDryRunTimeout {
			logger.Info("waiting for component dry runs", "pending", pending)
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		// Partial results beat hanging: report what completed and flag the rest.
		logger.Info("component dry run timeout; writing partial summary", "pending", pending)
	}

	if err := r.writeSummary(ctx, logger, dryRun, promise, versionedPromise, requestName, requestNamespace, namespace, children, componentResult.unsupported); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, r.markDryRunCompleted(ctx, dryRun, components)
}

func dryRunPinnedVersion(dryRun *v1alpha1.DryRun) string {
	if dryRun.Status.PromiseVersion != "" {
		return dryRun.Status.PromiseVersion
	}
	return dryRun.Spec.PromiseRef.Version
}

// reconcileDelete deletes the throwaway request, its binding, the live-request Role and
// RoleBinding and the summary Works, one step per reconcile, and drops the finalizer once all
// of them are gone. The request goes first: its own finalizers run its delete pipelines and
// remove its Jobs, RBAC and Works, and they need the binding to pick the Promise revision.
func (r *DryRunReconciler) reconcileDelete(
	ctx context.Context, logger logr.Logger, dryRun *v1alpha1.DryRun,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(dryRun, dryRunFinalizer) {
		return ctrl.Result{}, nil
	}

	waiting, err := r.deleteDryRunObjects(ctx, logger, dryRun)
	if err != nil {
		return ctrl.Result{}, err
	}
	if waiting != "" {
		logger.Info(waiting)
		return ctrl.Result{RequeueAfter: dryRunCleanupRequeue}, nil
	}

	controllerutil.RemoveFinalizer(dryRun, dryRunFinalizer)
	return ctrl.Result{}, r.Client.Update(ctx, dryRun)
}

// deleteDryRunObjects deletes the next objects in line and returns a message saying what it is
// still waiting for, or "" once everything is gone.
func (r *DryRunReconciler) deleteDryRunObjects(
	ctx context.Context, logger logr.Logger, dryRun *v1alpha1.DryRun,
) (string, error) {
	promise := &v1alpha1.Promise{}
	err := r.Client.Get(ctx, types.NamespacedName{Name: dryRun.Spec.PromiseRef.Name}, promise)
	if err != nil && !apierrors.IsNotFound(err) {
		return "", err
	}
	// Deleting a Promise deletes its requests and their bindings, so without the Promise
	// only the summary Works are left to remove.
	if err == nil {
		waiting, err := r.deleteDryRunRequestAndBinding(ctx, logger, dryRun, promise)
		if err != nil || waiting != "" {
			return waiting, err
		}
	}

	remaining, err := r.deleteLiveRequestAccess(ctx, dryRun, "")
	if err != nil {
		return "", err
	}
	if len(remaining) > 0 {
		return fmt.Sprintf("waiting for the dry-run Roles and RoleBindings giving read access to the live request to be deleted: %s",
			strings.Join(remaining, ", ")), nil
	}

	namespace := namespaceOrSystem(dryRun.Namespace)
	summaries := &v1alpha1.WorkList{}
	if err := r.Client.List(ctx, summaries, client.InNamespace(namespace), client.MatchingLabels{
		v1alpha1.DryRunSummaryLabel: "true",
		v1alpha1.DryRunOwnerLabel:   dryRun.Name,
	}); err != nil {
		return "", err
	}
	for i := range summaries.Items {
		if err := r.deleteIfPresent(ctx, &summaries.Items[i]); err != nil {
			return "", err
		}
	}
	if len(summaries.Items) > 0 {
		return fmt.Sprintf("waiting for the dry-run summary Works in %s to be deleted", namespace), nil
	}
	return "", nil
}

func (r *DryRunReconciler) deleteDryRunRequestAndBinding(
	ctx context.Context, logger logr.Logger, dryRun *v1alpha1.DryRun, promise *v1alpha1.Promise,
) (string, error) {
	versionedPromise := promise.DeepCopy()
	revision, err := r.promiseRevision(ctx, promise, dryRunPinnedVersion(dryRun))
	switch {
	case err == nil:
		versionedPromise.Spec = revision.Spec.PromiseSpec
	case errors.Is(err, errPromiseRevisionNotFound) || errors.Is(err, errNoLatestPromiseRevisionYet):
		logger.Info("promise revision not found; looking for the dry-run request where the Promise puts it")
	default:
		return "", fmt.Errorf("resolving promise revision for dry run: %w", err)
	}

	gvk, _, err := versionedPromise.GetAPI()
	if err != nil {
		return "", fmt.Errorf("getting GVK from promise %q: %w", promise.Name, err)
	}

	requestNamespace := versionedPromise.ResourceWorkflowNamespaceFor(dryRun.Namespace, true)
	requestName := dryRunRequestName(dryRun, requestNamespace)

	request := &unstructured.Unstructured{}
	request.SetGroupVersionKind(*gvk)
	err = r.uncachedReader().Get(ctx, types.NamespacedName{Name: requestName, Namespace: requestNamespace}, request)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return "", err
	case !ownedByDryRun(request, dryRun):
		// The binding at the derived name belongs with whatever owns this request.
		return "", nil
	default:
		if err := r.deleteIfPresent(ctx, request); err != nil {
			return "", err
		}
		return fmt.Sprintf("waiting for the dry-run request %s/%s to be deleted. "+
			"If its delete pipeline failed or is suspended, fix it and re-run it, "+
			"or remove the request's finalizers by hand", requestNamespace, requestName), nil
	}

	binding := &v1alpha1.ResourceBinding{}
	err = r.uncachedReader().Get(ctx, types.NamespacedName{Name: dryRunBindingName(requestName, promise.Name), Namespace: requestNamespace}, binding)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if err := r.deleteIfPresent(ctx, binding); err != nil {
		return "", err
	}
	return fmt.Sprintf("waiting for the dry-run ResourceBinding %s/%s to be deleted", requestNamespace, binding.Name), nil
}

// deleteLiveRequestAccess deletes this DryRun's live-request Roles and RoleBindings outside
// keepNamespace, wherever an earlier reference put them, and returns those still present.
func (r *DryRunReconciler) deleteLiveRequestAccess(
	ctx context.Context, dryRun *v1alpha1.DryRun, keepNamespace string,
) ([]string, error) {
	owned := client.MatchingLabels(dryRunOwnerLabels(dryRun))
	roles := &rbacv1.RoleList{}
	if err := r.uncachedReader().List(ctx, roles, owned); err != nil {
		return nil, err
	}
	bindings := &rbacv1.RoleBindingList{}
	if err := r.uncachedReader().List(ctx, bindings, owned); err != nil {
		return nil, err
	}

	var objs []client.Object
	for i := range bindings.Items {
		objs = append(objs, &bindings.Items[i])
	}
	for i := range roles.Items {
		objs = append(objs, &roles.Items[i])
	}

	var remaining []string
	for _, obj := range objs {
		if obj.GetNamespace() == keepNamespace {
			continue
		}
		if err := r.deleteIfPresent(ctx, obj); err != nil {
			return nil, err
		}
		remaining = append(remaining, obj.GetNamespace()+"/"+obj.GetName())
	}
	return remaining, nil
}

func (r *DryRunReconciler) uncachedReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *DryRunReconciler) deleteIfPresent(ctx context.Context, obj client.Object) error {
	if !obj.GetDeletionTimestamp().IsZero() {
		return nil
	}
	return client.IgnoreNotFound(r.Client.Delete(ctx, obj))
}

func (r *DryRunReconciler) promiseRevision(
	ctx context.Context, promise *v1alpha1.Promise, version string,
) (*v1alpha1.PromiseRevision, error) {
	if version == "" || version == LatestVersion {
		return latestRevision(ctx, r.Client, promise)
	}
	return promiseRevisionByExactVersion(ctx, r.Client, promise, version)
}

// promiseUsedByRequest returns the Promise as defined by the revision a request is bound to,
// resolved the same way the resource controller resolves it, because that revision
// decided where the request's Works were written. It returns nil when the request does
// not exist, and an error when its revision does not.
func (r *DryRunReconciler) promiseUsedByRequest(
	ctx context.Context, promise *v1alpha1.Promise, requestName, namespace string,
) (*v1alpha1.Promise, error) {
	gvk, _, err := promise.GetAPI()
	if err != nil {
		return nil, err
	}
	request := &unstructured.Unstructured{}
	request.SetGroupVersionKind(*gvk)
	if err := r.Client.Get(ctx, types.NamespacedName{Name: requestName, Namespace: namespace}, request); err != nil {
		return nil, client.IgnoreNotFound(err)
	}

	binding, err := findResourceBinding(ctx, r.Client, namespace, requestName, promise.GetName())
	if err != nil && !errors.Is(err, errResourceBindingNotFound) {
		return nil, err
	}
	revision, err := fetchRevision(ctx, r.Client, promise, binding, resourceutil.GetStatus(request, resourcePromiseVersionStatus))
	if err != nil {
		return nil, err
	}

	promiseUsedByRequest := promise.DeepCopy()
	promiseUsedByRequest.Spec = revision.Spec.PromiseSpec
	return promiseUsedByRequest, nil
}

func (r *DryRunReconciler) ensureDryRunBinding(
	ctx context.Context,
	promiseName, requestName, requestNamespace, version string,
) (bool, error) {
	binding := &v1alpha1.ResourceBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dryRunBindingName(requestName, promiseName),
			Namespace: requestNamespace,
		},
	}

	op, err := controllerutil.CreateOrUpdate(ctx, r.Client, binding, func() error {
		bindingLabels := binding.GetLabels()
		if bindingLabels == nil {
			bindingLabels = map[string]string{}
		}
		for key, value := range resourceBindingLabelsFor(requestName, promiseName) {
			bindingLabels[key] = value
		}
		binding.SetLabels(bindingLabels)
		binding.Spec = v1alpha1.ResourceBindingSpec{
			Version:    version,
			PromiseRef: v1alpha1.PromiseRef{Name: promiseName},
			ResourceRef: v1alpha1.ResourceRef{
				Name:      requestName,
				Namespace: requestNamespace,
			},
		}
		return nil
	})
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			return true, nil
		}
		return false, err
	}
	return op != controllerutil.OperationResultNone, nil
}

// ensureLiveRequestAccess lets the DryRun's resource pipelines get the live request they
// preview, so the pipeline sees the live request's metadata. Pipelines running in another
// namespace have no access to it otherwise. Access granted for an earlier reference is removed.
func (r *DryRunReconciler) ensureLiveRequestAccess(
	ctx context.Context,
	logger logr.Logger,
	dryRun *v1alpha1.DryRun,
	versionedPromise *v1alpha1.Promise,
	version, requestNamespace string,
) error {
	liveName := dryRun.Spec.ResourceRequestRef.Name
	liveNamespace := liveRequestNamespace(dryRun)

	var subjects []rbacv1.Subject
	gvk, crd, err := versionedPromise.GetAPI()
	if err != nil {
		return err
	}
	if liveName != "" && liveNamespace != requestNamespace {
		subjects, err = dryRunPipelineSubjects(logger, versionedPromise, version, gvk, requestNamespace)
		if err != nil {
			return err
		}
	}
	keepNamespace := ""
	if len(subjects) > 0 {
		keepNamespace = liveNamespace
	}
	if _, err := r.deleteLiveRequestAccess(ctx, dryRun, keepNamespace); err != nil {
		return err
	}
	if keepNamespace == "" {
		return nil
	}

	objLabels := labels.Merge(dryRunOwnerLabels(dryRun), map[string]string{
		v1alpha1.PromiseNameLabel: versionedPromise.GetName(),
	})
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: dryRunLiveReaderName(dryRun), Namespace: liveNamespace}}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, role, func() error {
		if role.ResourceVersion != "" && !ownedByDryRun(role, dryRun) {
			return fmt.Errorf("role %s/%s belongs to another dry run", role.Namespace, role.Name)
		}
		role.Labels = labels.Merge(role.Labels, objLabels)
		role.Rules = []rbacv1.PolicyRule{{
			APIGroups:     []string{gvk.Group},
			Resources:     []string{crd.Spec.Names.Plural},
			Verbs:         []string{"get"},
			ResourceNames: []string{liveName},
		}}
		return nil
	})
	// A create only fails with NotFound when the namespace is missing. Then there is no live
	// request to read, and the pipeline falls back to the throwaway request's metadata.
	if apierrors.IsNotFound(err) {
		logger.Info("live request namespace does not exist; not granting read access", "namespace", liveNamespace)
		return nil
	}
	if err != nil {
		return err
	}

	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role.Name, Namespace: liveNamespace}}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, binding, func() error {
		if binding.ResourceVersion != "" && !ownedByDryRun(binding, dryRun) {
			return fmt.Errorf("role binding %s/%s belongs to another dry run", binding.Namespace, binding.Name)
		}
		binding.Labels = labels.Merge(binding.Labels, objLabels)
		binding.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name}
		binding.Subjects = subjects
		return nil
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// dryRunPipelineSubjects returns the ServiceAccounts the DryRun's resource configure and delete
// pipelines run as, named the way the pipeline factory names them. Delete pipelines read the
// live request too, when the throwaway request is deleted.
func dryRunPipelineSubjects(
	logger logr.Logger, versionedPromise *v1alpha1.Promise, version string,
	gvk *schema.GroupVersionKind, requestNamespace string,
) ([]rbacv1.Subject, error) {
	pipelines, err := v1alpha1.NewPipelinesMap(versionedPromise, logger)
	if err != nil {
		return nil, err
	}

	request := &unstructured.Unstructured{}
	request.SetGroupVersionKind(*gvk)
	request.SetNamespace(requestNamespace)
	request.SetLabels(map[string]string{v1alpha1.DryRunLabel: "true"})

	var subjects []rbacv1.Subject
	seen := map[rbacv1.Subject]bool{}
	for _, action := range []v1alpha1.Action{v1alpha1.WorkflowActionConfigure, v1alpha1.WorkflowActionDelete} {
		for _, pipeline := range pipelines[v1alpha1.WorkflowTypeResource][action] {
			factory := pipeline.ForResource(versionedPromise, version, action, request, true)
			subject := rbacv1.Subject{
				Kind:      rbacv1.ServiceAccountKind,
				Name:      factory.ServiceAccountName(),
				Namespace: factory.Namespace,
			}
			if !seen[subject] {
				seen[subject] = true
				subjects = append(subjects, subject)
			}
		}
	}
	return subjects, nil
}

func (r *DryRunReconciler) ensureDryRunRequest(
	ctx context.Context,
	dryRun *v1alpha1.DryRun,
	gvk *schema.GroupVersionKind,
	requestName, requestNamespace string,
) error {
	rrObj := &unstructured.Unstructured{}
	rrObj.SetGroupVersionKind(*gvk)
	rrObj.SetName(requestName)
	rrObj.SetNamespace(requestNamespace)

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, rrObj, func() error {
		if rrObj.GetResourceVersion() != "" && !ownedByDryRun(rrObj, dryRun) {
			return fmt.Errorf("request %s/%s belongs to another dry run", requestNamespace, requestName)
		}
		existing := rrObj.GetLabels()
		if existing == nil {
			existing = map[string]string{}
		}
		existing[v1alpha1.DryRunLabel] = "true"
		for key, value := range dryRunOwnerLabels(dryRun) {
			existing[key] = value
		}
		rrObj.SetLabels(existing)

		// Annotate with real resource coordinates so the reader can fetch it
		// and give the pipeline correct metadata (name, namespace, labels, etc.).
		ref := dryRun.Spec.ResourceRequestRef
		if ref.Name != "" {
			annotations := rrObj.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			realNamespace := ref.Namespace
			if realNamespace == "" {
				realNamespace = dryRun.Namespace
			}
			annotations[v1alpha1.DryRunResourceNameAnnotation] = ref.Name
			annotations[v1alpha1.DryRunResourceNamespaceAnnotation] = realNamespace
			rrObj.SetAnnotations(annotations)
		}

		spec := map[string]interface{}{}
		if err := json.Unmarshal(dryRun.Spec.Resource.Raw, &spec); err != nil {
			return fmt.Errorf("unmarshalling resource spec: %w", err)
		}
		rrObj.Object["spec"] = spec
		return nil
	})
	return err
}

// componentRequests returns the component resource requests found in the compound
// Promise's dry-run output. A document is a component request if it carries
// ParentResourceNameLabel -- the label the compound workflow stamps on the
// requests it emits. Kratix has no other way to tell a component request apart
// from an ordinary workload, so this label is the whole contract.
func (r *DryRunReconciler) componentRequests(
	ctx context.Context,
	promise *v1alpha1.Promise,
	requestName, requestNamespace string,
) ([]*unstructured.Unstructured, error) {
	workList := &v1alpha1.WorkList{}
	if err := r.Client.List(ctx, workList, requestWorksListOptions(promise, requestName, requestNamespace, true)); err != nil {
		return nil, err
	}

	var requests []*unstructured.Unstructured
	for i := range workList.Items {
		work := &workList.Items[i]
		if work.GetLabels()[v1alpha1.DryRunSummaryLabel] == "true" {
			continue
		}
		files, err := dryRunExtractWorkFiles(work)
		if err != nil {
			return nil, err
		}
		for _, path := range sortedKeys(files) {
			docs, err := decodeYAMLDocs(files[path])
			if err != nil {
				// A non-Kubernetes file in the output is normal; skip it rather than
				// failing the whole dry run.
				continue
			}
			for _, doc := range docs {
				if doc.GetLabels()[v1alpha1.ParentResourceNameLabel] == "" {
					continue
				}
				requests = append(requests, doc)
			}
		}
	}
	return requests, nil
}

// ensureComponentDryRuns creates one DryRun per component request found in the
// compound Promise's output, owned by the compound DryRun so they cascade-delete.
// It returns the names it ensured and any unsupported components, so the caller can
// distinguish cache lag from components that were deliberately not created.
type componentDryRunResult struct {
	ensured     []string
	unsupported []v1alpha1.DryRunComponentStatus
}

func (r *DryRunReconciler) ensureComponentDryRuns(
	ctx context.Context,
	logger logr.Logger,
	dryRun *v1alpha1.DryRun,
	promise *v1alpha1.Promise,
	requestName, requestNamespace, namespace string,
) (componentDryRunResult, error) {
	result := componentDryRunResult{}
	requests, err := r.componentRequests(ctx, promise, requestName, requestNamespace)
	if err != nil {
		return result, err
	}
	if len(requests) == 0 {
		return result, nil
	}

	promisesByGVK, err := r.promisesByGVK(ctx)
	if err != nil {
		return result, err
	}

	for _, req := range requests {
		gvk := req.GroupVersionKind().String()
		componentPromise, ok := promisesByGVK[gvk]
		if !ok {
			// The component's Promise isn't installed, so there is no pipeline to
			// preview. Skip rather than fail; the request still shows in the diff as a
			// file, which is the best available answer.
			logger.Info("no installed Promise serves component request; skipping",
				"gvk", gvk, "name", req.GetName())
			continue
		}

		componentNamespace := req.GetNamespace()
		if componentNamespace == "" {
			componentNamespace = namespace
		}
		childName := objectutil.GenerateDeterministicObjectName(
			fmt.Sprintf("%s-%s-%s", dryRun.Name, componentPromise, req.GetName()))
		componentVersion := LatestVersion
		existingChild := &v1alpha1.DryRun{}
		if err := r.Client.Get(ctx, client.ObjectKey{Name: childName, Namespace: dryRun.Namespace}, existingChild); err == nil {
			if existingChild.Spec.PromiseRef.Version != "" {
				componentVersion = existingChild.Spec.PromiseRef.Version
			}
		} else if !apierrors.IsNotFound(err) {
			return result, fmt.Errorf("getting component dry run %s: %w", childName, err)
		}

		componentPromiseObj := &v1alpha1.Promise{}
		if err := r.Client.Get(ctx, client.ObjectKey{Name: componentPromise}, componentPromiseObj); err != nil {
			return result, fmt.Errorf("getting component Promise %s: %w", componentPromise, err)
		}
		componentRevision, err := r.promiseRevision(ctx, componentPromiseObj, componentVersion)
		if err != nil {
			return result, fmt.Errorf("resolving component Promise %s: %w", componentPromise, err)
		}
		if !componentRevision.Spec.PromiseSpec.Workflows.Config.SupportsDryRun() {
			message := fmt.Sprintf("Promise %s revision %s does not support dry runs", componentPromise, componentRevision.Spec.Version)
			logger.Info("component Promise does not support dry runs; skipping", "promise", componentPromise, "request", req.GetName())
			result.unsupported = append(result.unsupported, v1alpha1.DryRunComponentStatus{
				Promise:   componentPromise,
				Request:   req.GetName(),
				Namespace: componentNamespace,
				Phase:     v1alpha1.DryRunComponentFailed,
				Message:   message,
			})
			continue
		}

		spec, _, err := unstructured.NestedMap(req.Object, "spec")
		if err != nil {
			return result, fmt.Errorf("reading spec of component request %s: %w", req.GetName(), err)
		}
		rawSpec, err := json.Marshal(spec)
		if err != nil {
			return result, fmt.Errorf("marshalling spec of component request %s: %w", req.GetName(), err)
		}

		child := &v1alpha1.DryRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      childName,
				Namespace: dryRun.Namespace,
			},
		}
		_, err = controllerutil.CreateOrUpdate(ctx, r.Client, child, func() error {
			if child.Labels == nil {
				child.Labels = map[string]string{}
			}
			child.Labels[v1alpha1.DryRunParentLabel] = dryRun.Name
			child.Labels[v1alpha1.PromiseNameLabel] = componentPromise
			if err := controllerutil.SetControllerReference(dryRun, child, r.Scheme); err != nil {
				return err
			}
			child.Spec = v1alpha1.DryRunSpec{
				PromiseRef: v1alpha1.DryRunPromiseRef{Name: componentPromise, Version: componentRevision.Spec.Version},
				ResourceRequestRef: v1alpha1.DryRunResourceRequestRef{
					Name:      req.GetName(),
					Namespace: componentNamespace,
				},
				Resource: runtime.RawExtension{Raw: rawSpec},
			}
			return nil
		})
		if err != nil {
			return result, fmt.Errorf("upserting component dry run for %s: %w", req.GetName(), err)
		}
		result.ensured = append(result.ensured, child.Name)
	}
	return result, nil
}

// componentDryRuns lists the DryRuns raised by this compound DryRun.
func (r *DryRunReconciler) componentDryRuns(
	ctx context.Context, dryRun *v1alpha1.DryRun, namespace string,
) ([]v1alpha1.DryRun, error) {
	list := &v1alpha1.DryRunList{}
	if err := r.Client.List(ctx, list, &client.ListOptions{
		LabelSelector: labels.SelectorFromSet(labels.Set{v1alpha1.DryRunParentLabel: dryRun.Name}),
		Namespace:     namespace,
	}); err != nil {
		return nil, err
	}
	sort.Slice(list.Items, func(i, j int) bool { return list.Items[i].Name < list.Items[j].Name })
	return list.Items, nil
}

func pendingComponentDryRuns(children []v1alpha1.DryRun) []string {
	var pending []string
	for i := range children {
		if !isDryRunCompleted(&children[i]) {
			pending = append(pending, children[i].Name)
		}
	}
	return pending
}

// promisesByGVK maps each installed Promise's resource GVK to its Promise name, so
// a component request can be matched to the Promise that serves it.
func (r *DryRunReconciler) promisesByGVK(ctx context.Context) (map[string]string, error) {
	promiseList := &v1alpha1.PromiseList{}
	if err := r.Client.List(ctx, promiseList); err != nil {
		return nil, err
	}
	byGVK := map[string]string{}
	for i := range promiseList.Items {
		gvk, _, err := promiseList.Items[i].GetAPI()
		if err != nil || gvk == nil {
			continue
		}
		byGVK[gvk.String()] = promiseList.Items[i].GetName()
	}
	return byGVK, nil
}

func decodeYAMLDocs(content string) ([]*unstructured.Unstructured, error) {
	decoder := k8syaml.NewYAMLOrJSONDecoder(strings.NewReader(content), 2048)
	var docs []*unstructured.Unstructured
	for {
		doc := &unstructured.Unstructured{}
		err := decoder.Decode(doc)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}
		if err != nil {
			return docs, err
		}
		if len(doc.Object) == 0 || doc.GetKind() == "" {
			continue
		}
		docs = append(docs, doc)
	}
}

// componentSummaryBody returns the diff a component DryRun produced, ready to nest
// under a component heading. Components that failed or never finished report their
// state instead of a diff, so a partial summary is explicit about what is missing
// rather than silently omitting it.
func (r *DryRunReconciler) componentSummaryBody(
	ctx context.Context, child *v1alpha1.DryRun, namespace string,
) (string, error) {
	for _, c := range child.Status.Conditions {
		if c.Type == dryRunCompletedCondition && c.Status == metav1.ConditionFalse {
			return fmt.Sprintf("> **Dry run failed.** %s\n", c.Message), nil
		}
	}
	if !isDryRunCompleted(child) {
		return "> **Dry run did not complete** within the timeout. " +
			"No diff available for this component.\n", nil
	}

	workList := &v1alpha1.WorkList{}
	if err := r.Client.List(ctx, workList, &client.ListOptions{
		LabelSelector: labels.SelectorFromSet(labels.Set{
			v1alpha1.DryRunSummaryLabel: "true",
			v1alpha1.DryRunOwnerLabel:   child.Name,
		}),
		Namespace: namespace,
	}); err != nil {
		return "", err
	}
	if len(workList.Items) == 0 {
		return "> No changes.\n", nil
	}

	files, err := dryRunExtractWorkFiles(&workList.Items[0])
	if err != nil {
		return "", err
	}
	for _, path := range sortedKeys(files) {
		body := files[path]
		body = strings.TrimPrefix(body, "# Kratix Dry Run Summary\n\n")
		// Nest the component's pipeline headings under the component heading.
		body = strings.ReplaceAll(body, "## Pipeline: ", "### Pipeline: ")
		return body, nil
	}
	return "> No changes.\n", nil
}

// dryRunSummaryFilepath keeps the top-level summary at a stable, predictable path
// while giving component summaries distinct ones. On a Destination using
// filepath.mode: none every summary would otherwise land on the same file and the
// components would clobber the aggregate.
func dryRunSummaryFilepath(dryRun *v1alpha1.DryRun) string {
	if parent := dryRun.GetLabels()[v1alpha1.DryRunParentLabel]; parent != "" {
		return fmt.Sprintf("kratix-dry-run-summary-%s.md", dryRun.Name)
	}
	return "kratix-dry-run-summary.md"
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// liveWorksByPipeline returns the Works of the live request the DryRun compares against,
// keyed by pipeline name. It is empty when there is no live request.
func (r *DryRunReconciler) liveWorksByPipeline(
	ctx context.Context, dryRun *v1alpha1.DryRun, promise *v1alpha1.Promise,
) (map[string]*v1alpha1.Work, error) {
	worksByPipeline := map[string]*v1alpha1.Work{}
	ref := dryRun.Spec.ResourceRequestRef
	if ref.Name == "" {
		return worksByPipeline, nil
	}
	liveNS := ref.Namespace
	if liveNS == "" {
		liveNS = dryRun.Namespace
	}
	promiseUsedByRequest, err := r.promiseUsedByRequest(ctx, promise, ref.Name, liveNS)
	if err != nil {
		return nil, fmt.Errorf("resolving promise revision for request %s/%s: %w", liveNS, ref.Name, err)
	}
	if promiseUsedByRequest == nil {
		return worksByPipeline, nil
	}
	liveWorkList := &v1alpha1.WorkList{}
	if err := r.Client.List(ctx, liveWorkList, requestWorksListOptions(promiseUsedByRequest, ref.Name, liveNS, false)); err != nil {
		return nil, err
	}
	for i := range liveWorkList.Items {
		pipelineName := liveWorkList.Items[i].GetLabels()[v1alpha1.PipelineNameLabel]
		worksByPipeline[pipelineName] = &liveWorkList.Items[i]
	}
	return worksByPipeline, nil
}

func (r *DryRunReconciler) writeSummary(
	ctx context.Context,
	logger logr.Logger,
	dryRun *v1alpha1.DryRun,
	promise, versionedPromise *v1alpha1.Promise,
	requestName, requestNamespace, namespace string,
	children []v1alpha1.DryRun,
	unsupported []v1alpha1.DryRunComponentStatus,
) error {
	promiseName := promise.GetName()
	dryWorkList := &v1alpha1.WorkList{}
	if err := r.Client.List(ctx, dryWorkList, requestWorksListOptions(versionedPromise, requestName, requestNamespace, true)); err != nil {
		return err
	}

	liveWorksByPipeline, err := r.liveWorksByPipeline(ctx, dryRun, promise)
	if err != nil {
		return err
	}

	type section struct {
		pipeline string
		content  string
	}
	var sections []section

	for i := range dryWorkList.Items {
		dryWork := &dryWorkList.Items[i]
		if dryWork.GetLabels()[v1alpha1.DryRunSummaryLabel] == "true" {
			continue
		}
		pipelineName := dryWork.GetLabels()[v1alpha1.PipelineNameLabel]

		dryFiles, err := dryRunExtractWorkFiles(dryWork)
		if err != nil {
			return fmt.Errorf("extracting dry-run work files for pipeline %q: %w", pipelineName, err)
		}
		liveFiles := map[string]string{}
		if liveWork, ok := liveWorksByPipeline[pipelineName]; ok {
			liveFiles, err = dryRunExtractWorkFiles(liveWork)
			if err != nil {
				return fmt.Errorf("extracting live work files for pipeline %q: %w", pipelineName, err)
			}
		}

		sections = append(sections, section{pipeline: pipelineName, content: dryRunRenderDiff(liveFiles, dryFiles)})
	}

	if len(sections) == 0 && len(children) == 0 && len(unsupported) == 0 {
		return nil
	}

	sort.Slice(sections, func(i, j int) bool { return sections[i].pipeline < sections[j].pipeline })

	var sb strings.Builder
	sb.WriteString("# Kratix Dry Run Summary\n\n")

	// Without components this is a plain resource dry run: keep the output byte
	// identical to what it has always been. Component sections only appear, and the
	// pipeline headings only nest a level deeper, for compound requests.
	if len(children) == 0 && len(unsupported) == 0 {
		for i, s := range sections {
			if i > 0 {
				sb.WriteString("\n---\n\n")
			}
			fmt.Fprintf(&sb, "## Pipeline: `%s`\n\n%s", s.pipeline, s.content)
		}
	} else {
		ref := dryRun.Spec.ResourceRequestRef
		fmt.Fprintf(&sb, "## Compound request: `%s` / `%s`\n\n", promiseName, ref.Name)
		for _, s := range sections {
			fmt.Fprintf(&sb, "### Pipeline: `%s`\n\n%s\n", s.pipeline, s.content)
		}
		for i := range children {
			body, err := r.componentSummaryBody(ctx, &children[i], namespace)
			if err != nil {
				return err
			}
			sb.WriteString("\n---\n\n")
			fmt.Fprintf(&sb, "## Component request: `%s` / `%s`\n\n",
				children[i].Spec.PromiseRef.Name, children[i].Spec.ResourceRequestRef.Name)
			sb.WriteString(body)
		}
		for _, component := range unsupported {
			sb.WriteString("\n---\n\n")
			fmt.Fprintf(&sb, "## Component request: `%s` / `%s`\n\n%s\n",
				component.Promise, component.Request, component.Message)
		}
	}

	compressed, err := compression.CompressContent([]byte(sb.String()))
	if err != nil {
		return fmt.Errorf("compressing dry-run summary: %w", err)
	}

	summaryWork := &v1alpha1.Work{
		ObjectMeta: metav1.ObjectMeta{
			Name:      objectutil.GenerateDeterministicObjectName(fmt.Sprintf("%s-%s-dry-run-summary", promiseName, dryRun.Name)),
			Namespace: namespace,
		},
	}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, summaryWork, func() error {
		summaryWork.Labels = map[string]string{
			v1alpha1.PromiseNameLabel:   promiseName,
			v1alpha1.ResourceNameLabel:  requestName,
			v1alpha1.WorkTypeLabel:      string(v1alpha1.WorkflowTypeResource),
			v1alpha1.DryRunLabel:        "true",
			v1alpha1.DryRunSummaryLabel: "true",
			v1alpha1.DryRunOwnerLabel:   dryRun.Name,
		}
		summaryWork.Spec = v1alpha1.WorkSpec{
			PromiseName:  promiseName,
			ResourceName: requestName,
			WorkloadGroups: []v1alpha1.WorkloadGroup{{
				ID:        hash.ComputeHash("dry-run-summary"),
				Directory: v1alpha1.DefaultWorkloadGroupDirectory,
				Workloads: []v1alpha1.Workload{{
					Filepath: dryRunSummaryFilepath(dryRun),
					Content:  string(compressed),
				}},
			}},
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("upserting dry-run summary work: %w", err)
	}
	logger.Info("dry-run summary written", "pipelines", len(sections))
	return nil
}

func (r *DryRunReconciler) markDryRunFailed(ctx context.Context, dryRun *v1alpha1.DryRun, message string) error {
	apiMeta.SetStatusCondition(&dryRun.Status.Conditions, metav1.Condition{
		Type:               dryRunCompletedCondition,
		Status:             metav1.ConditionFalse,
		Reason:             "PipelineFailed",
		Message:            message,
		LastTransitionTime: metav1.Now(),
	})
	return r.Client.Status().Update(ctx, dryRun)
}

func (r *DryRunReconciler) markDryRunCompleted(
	ctx context.Context, dryRun *v1alpha1.DryRun, components []v1alpha1.DryRunComponentStatus,
) error {
	apiMeta.SetStatusCondition(&dryRun.Status.Conditions, metav1.Condition{
		Type:               dryRunCompletedCondition,
		Status:             metav1.ConditionTrue,
		Reason:             "SummaryWritten",
		Message:            "Dry run completed; summary written to output repository",
		LastTransitionTime: metav1.Now(),
	})

	// Completed stays True even when a component failed, because a partial summary is
	// still worth reading. ComponentsSucceeded is what tells a consumer whether the
	// preview is COMPLETE -- gating on Completed alone would approve a preview that
	// silently omits a component.
	if len(components) > 0 {
		dryRun.Status.Components = components
		apiMeta.SetStatusCondition(&dryRun.Status.Conditions, componentsSucceededCondition(components))
	}

	return r.Client.Status().Update(ctx, dryRun)
}

// syncComponentStatus keeps status.components current while the preview runs, writing
// only when something actually changed so a pending compound run does not update its
// status every requeue.
func (r *DryRunReconciler) syncComponentStatus(
	ctx context.Context, dryRun *v1alpha1.DryRun, components []v1alpha1.DryRunComponentStatus,
) error {
	if len(components) == 0 {
		return nil
	}
	if reflect.DeepEqual(dryRun.Status.Components, components) {
		return nil
	}
	dryRun.Status.Components = components
	return r.Client.Status().Update(ctx, dryRun)
}

func componentStatuses(children []v1alpha1.DryRun) []v1alpha1.DryRunComponentStatus {
	components := make([]v1alpha1.DryRunComponentStatus, 0, len(children))
	for i := range children {
		child := &children[i]
		component := v1alpha1.DryRunComponentStatus{
			Promise:   child.Spec.PromiseRef.Name,
			Request:   child.Spec.ResourceRequestRef.Name,
			Namespace: child.Spec.ResourceRequestRef.Namespace,
			DryRun:    child.Name,
			Phase:     v1alpha1.DryRunComponentPending,
		}
		for _, c := range child.Status.Conditions {
			if c.Type != dryRunCompletedCondition {
				continue
			}
			if c.Status == metav1.ConditionTrue {
				component.Phase = v1alpha1.DryRunComponentSucceeded
			} else {
				component.Phase = v1alpha1.DryRunComponentFailed
				component.Message = c.Message
			}
			break
		}
		components = append(components, component)
	}
	return components
}

func componentsSucceededCondition(components []v1alpha1.DryRunComponentStatus) metav1.Condition {
	var failed, incomplete []string
	for _, c := range components {
		switch c.Phase {
		case v1alpha1.DryRunComponentFailed:
			failed = append(failed, c.Promise+"/"+c.Request)
		case v1alpha1.DryRunComponentPending:
			incomplete = append(incomplete, c.Promise+"/"+c.Request)
		}
	}

	switch {
	case len(failed) > 0:
		return metav1.Condition{
			Type:               dryRunComponentsSucceededCondition,
			Status:             metav1.ConditionFalse,
			Reason:             "ComponentDryRunFailed",
			Message:            "Preview is incomplete; these components failed: " + strings.Join(failed, ", "),
			LastTransitionTime: metav1.Now(),
		}
	case len(incomplete) > 0:
		return metav1.Condition{
			Type:   dryRunComponentsSucceededCondition,
			Status: metav1.ConditionFalse,
			Reason: "ComponentDryRunIncomplete",
			Message: "Preview is incomplete; these components did not finish within " +
				componentDryRunTimeout.String() + ": " + strings.Join(incomplete, ", "),
			LastTransitionTime: metav1.Now(),
		}
	default:
		return metav1.Condition{
			Type:               dryRunComponentsSucceededCondition,
			Status:             metav1.ConditionTrue,
			Reason:             "AllComponentsSucceeded",
			Message:            "All component dry runs completed",
			LastTransitionTime: metav1.Now(),
		}
	}
}

// worksFailure returns why the dry run's Works failed, or "" while they may still
// become ready.
func worksFailure(configureCompleted, worksSucceeded *clusterv1.Condition, now time.Time) string {
	if configureCompleted == nil || configureCompleted.Status != corev1.ConditionTrue {
		return ""
	}
	if now.Sub(configureCompleted.LastTransitionTime.Time) < dryRunWorksTimeout {
		return ""
	}
	reason := fmt.Sprintf("works not ready %s after the pipeline completed", dryRunWorksTimeout)
	if worksSucceeded != nil && worksSucceeded.Message != "" {
		reason += ": " + worksSucceeded.Message
	}
	return reason
}

func isDryRunCompleted(dryRun *v1alpha1.DryRun) bool {
	for _, c := range dryRun.Status.Conditions {
		if c.Type == dryRunCompletedCondition {
			return true
		}
	}
	return false
}

func (r *DryRunReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.DryRun{}).
		// Component DryRuns are owned by the compound one, so completing a component
		// wakes the compound reconcile instead of waiting out the requeue interval.
		Owns(&v1alpha1.DryRun{}).
		Complete(r)
}

func dryRunExtractWorkFiles(work *v1alpha1.Work) (map[string]string, error) {
	files := map[string]string{}
	if work == nil {
		return files, nil
	}
	for _, group := range work.Spec.WorkloadGroups {
		for _, wl := range group.Workloads {
			content, err := compression.DecompressContent([]byte(wl.Content))
			if err != nil {
				return nil, fmt.Errorf("decompressing %s: %w", wl.Filepath, err)
			}
			files[wl.Filepath] = string(content)
		}
	}
	return files, nil
}

func dryRunRenderDiff(prev, next map[string]string) string {
	var added, removed, modified []string
	for path := range next {
		if _, exists := prev[path]; !exists {
			added = append(added, path)
		} else if prev[path] != next[path] {
			modified = append(modified, path)
		}
	}
	for path := range prev {
		if _, exists := next[path]; !exists {
			removed = append(removed, path)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	sort.Strings(modified)

	var b strings.Builder
	fmt.Fprintf(&b, "**%d added · %d modified · %d removed**\n", len(added), len(modified), len(removed))

	if len(added)+len(modified)+len(removed) == 0 {
		b.WriteString("\nNo changes.\n")
		return b.String()
	}

	for _, path := range added {
		fmt.Fprintf(&b, "\n---\n\n## ➕ Added: `%s`\n\n```yaml\n%s\n```\n", path, strings.TrimRight(next[path], "\n"))
	}
	for _, path := range modified {
		diff := fmt.Sprintf("--- a/%s\n+++ b/%s\n%s", path, path, dryRunLineDiff(prev[path], next[path]))
		fmt.Fprintf(&b, "\n---\n\n## ✏️ Modified: `%s`\n\n```diff\n%s```\n", path, diff)
	}
	for _, path := range removed {
		fmt.Fprintf(&b, "\n---\n\n## 🗑️ Removed: `%s`\n\n```yaml\n%s\n```\n", path, strings.TrimRight(prev[path], "\n"))
	}

	return b.String()
}

func dryRunLineDiff(old, updated string) string {
	dmp := diffmatchpatch.New()
	a, b, lineArray := dmp.DiffLinesToChars(old, updated)
	diffs := dmp.DiffMain(a, b, false)
	diffs = dmp.DiffCharsToLines(diffs, lineArray)

	var sb strings.Builder
	for _, d := range diffs {
		lines := strings.Split(strings.TrimSuffix(d.Text, "\n"), "\n")
		prefix := " "
		switch d.Type {
		case diffmatchpatch.DiffInsert:
			prefix = "+"
		case diffmatchpatch.DiffDelete:
			prefix = "-"
		case diffmatchpatch.DiffEqual:
			// Unchanged context lines keep the leading space.
		}
		for _, line := range lines {
			fmt.Fprintf(&sb, "%s%s\n", prefix, line)
		}
	}
	return sb.String()
}
