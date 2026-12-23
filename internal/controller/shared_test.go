package controller_test

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/controller"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	kubebuilder "sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	promisePath                    = "assets/redis-simple-promise.yaml"
	promiseWithWorkflowPath        = "assets/promise-with-workflow.yaml"
	promiseWithDeleteWorkflowPath  = "assets/promise-with-delete-workflow.yaml"
	promiseWithOnlyDepsPath        = "assets/promise-with-deps-only.yaml"
	promiseWithOnlyDepsUpdatedPath = "assets/promise-with-deps-only-updated.yaml"
	promiseWithRequirements        = "assets/promise-with-requirements.yaml"
	resourceRequestPath            = "assets/redis-request.yaml"
	resourceRequestOtherPath       = "assets/redis-request-other.yaml"
	updatedPromisePath             = "assets/redis-simple-promise-updated.yaml"
)

// resourcePipelineNamespaceFields are the Promise fields that move resource workflows,
// and the Works they write, out of the request namespace. Each setter also creates the
// namespace it configures: the controller holds the run when the configured namespace
// does not exist, so a spec that wants the workflow to proceed must have it present.
var resourcePipelineNamespaceFields = []struct {
	name string
	set  func(promise *v1alpha1.Promise, namespace string)
}{
	{"config.pipelineNamespace", func(p *v1alpha1.Promise, ns string) {
		p.Spec.Workflows.Config.PipelineNamespace = ns
		ensureNamespace(ns)
	}},
	{"config.resource.pipelineNamespace", func(p *v1alpha1.Promise, ns string) {
		p.Spec.Workflows.Config.Resource = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: ns}
		ensureNamespace(ns)
	}},
}

// ensureNamespace creates the named namespace in the fake client, tolerating one that
// already exists, so tests can make a configured pipeline namespace present.
func ensureNamespace(name string) {
	GinkgoHelper()
	err := fakeK8sClient.Create(context.Background(), &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})
	if err != nil && !errors.IsAlreadyExists(err) {
		Expect(err).NotTo(HaveOccurred())
	}
}

func promiseFromFile(path string) *v1alpha1.Promise {
	promiseBody, err := os.Open(path)
	Expect(err).ToNot(HaveOccurred())

	decoder := yaml.NewYAMLOrJSONDecoder(promiseBody, 2048)
	promise := &v1alpha1.Promise{}
	err = decoder.Decode(promise)
	Expect(err).ToNot(HaveOccurred())
	promiseBody.Close()

	return promise
}

func fetchPromise(namespacedName types.NamespacedName) *v1alpha1.Promise {
	promise := &v1alpha1.Promise{}
	err := fakeK8sClient.Get(context.TODO(), namespacedName, promise)
	Expect(err).ToNot(HaveOccurred())
	return promise
}

func deletePromise(namespacedName types.NamespacedName) {
	// The fakeClient will return 404 if the object has deletionTimestamp and no Finalizers
	promise := fetchPromise(namespacedName)

	promise.SetFinalizers([]string{})
	Expect(fakeK8sClient.Update(context.TODO(), promise)).To(Succeed())

	fakeK8sClient.Delete(context.TODO(), promise)
}

// requeueInAbout matches a result that requeues within ten seconds of d.
func requeueInAbout(d time.Duration) OmegaMatcher {
	return HaveField("RequeueAfter", BeNumerically("~", d, 10*time.Second))
}

type opts struct {
	//Reconcile only once
	singleReconcile bool
	// Functions to run on the object before each reconcile
	funcs []func(client.Object) error
	// Number of errors to tolerate before failing
	errorBudget int
	// Expecting requeues
	requeueExpected bool
}

type testReconciler struct {
	// Number of errors that have occurred, not to be set by the caller
	errorCount int
	// Number of times to reconcile
	reconcileCount int
}

// Run the reconciler until all these are satisfied:
// - reconciler is not returning a requeuing result and no error (e.g. `ctrl.Result{}, nil`)
// - the resource is not updated after a reconcile
// TODO: We watch for various other resources to trigger reconciliaton loop,
// e.g. changes to jobs owned by a promise trigger the promise. Need to improve
// this to handle that

func (t *testReconciler) reconcileUntilCompletion(r kubebuilder.Reconciler, obj client.Object, opts ...*opts) (ctrl.Result, error) {
	t.reconcileCount++

	// Derive the GVK from the scheme rather than the object's TypeMeta: the fake
	// client clears TypeMeta on structured objects when they are created, so
	// obj.GetObjectKind().GroupVersionKind() is empty by the time it reaches here.
	gvk, err := apiutil.GVKForObject(obj, fakeK8sClient.Scheme())
	if err != nil {
		return ctrl.Result{}, err
	}

	k8sObj := &unstructured.Unstructured{}
	k8sObj.SetGroupVersionKind(gvk)

	namespacedName := types.NamespacedName{
		Name:      obj.GetName(),
		Namespace: obj.GetNamespace(),
	}

	err = fakeK8sClient.Get(context.Background(), namespacedName, k8sObj)
	if err != nil {
		GinkgoWriter.Write([]byte("resource doesn't exist, reconciling 1 last time"))
		return r.Reconcile(context.Background(), ctrl.Request{NamespacedName: namespacedName})
	}

	if len(opts) > 0 {
		for _, f := range opts[0].funcs {
			err := f(k8sObj)
			if err != nil {
				fmt.Fprintf(GinkgoWriter, "error in func: %v\n", err)
			}
		}
	}

	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: namespacedName})
	if err != nil {
		if len(opts) > 0 && t.errorCount <= opts[0].errorBudget {
			// Some errors can naturally occur, e.g. race conditions between gets/deletes is okay.
			t.errorCount++
			return t.reconcileUntilCompletion(r, obj, opts...)
		}
		return result, err
	}

	if len(opts) > 0 && opts[0].singleReconcile {
		return result, err
	}

	if t.reconcileCount > 30 { // arbitrary number to stop infinite loops
		//reset so func can be run again
		t.reconcileCount = 0
		t.errorCount = 0
		if len(opts) > 0 && opts[0].requeueExpected && result.RequeueAfter > 0 {
			return result, nil
		}
		return result, fmt.Errorf("reconcile loop detected")
	}

	newK8sObj := &unstructured.Unstructured{}
	newK8sObj.SetGroupVersionKind(gvk)
	err = fakeK8sClient.Get(context.Background(), namespacedName, newK8sObj)
	if err != nil {
		if errors.IsNotFound(err) {
			// The object was deleted, so we need to requeue one last time to mimic
			// the k8s api behaviour
			return r.Reconcile(context.Background(), ctrl.Request{NamespacedName: namespacedName})
		}
		return ctrl.Result{}, err
	}

	waitingForInterval := result.RequeueAfter > controller.DefaultReconciliationInterval/2
	if (result.RequeueAfter == 0 || waitingForInterval) && k8sObj.GetResourceVersion() == newK8sObj.GetResourceVersion() {
		return result, nil
	}

	return t.reconcileUntilCompletion(r, obj, opts...)
}

// bindingHealthConflictClient fails the next `conflicts` ResourceBinding status updates that
// change healthStatus, as the API server does when another writer got there first.
type bindingHealthConflictClient struct {
	client.Client
	conflicts int
}

func (c *bindingHealthConflictClient) Status() client.SubResourceWriter {
	return &bindingHealthConflictWriter{SubResourceWriter: c.Client.Status(), parent: c}
}

type bindingHealthConflictWriter struct {
	client.SubResourceWriter
	parent *bindingHealthConflictClient
}

func (w *bindingHealthConflictWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	binding, ok := obj.(*v1alpha1.ResourceBinding)
	if ok && w.parent.conflicts > 0 {
		stored := &v1alpha1.ResourceBinding{}
		if err := w.parent.Get(ctx, client.ObjectKeyFromObject(binding), stored); err != nil {
			return err
		}
		if !reflect.DeepEqual(stored.Status.HealthStatus, binding.Status.HealthStatus) {
			w.parent.conflicts--
			return errors.NewConflict(v1alpha1.GroupVersion.WithResource("resourcebindings").GroupResource(),
				binding.GetName(), fmt.Errorf("the object has been modified"))
		}
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func newStateStoreDestination(name, storeKind, storeName, cleanup string) *v1alpha1.Destination {
	return &v1alpha1.Destination{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.DestinationSpec{
			Path:          name,
			StateStoreRef: &v1alpha1.StateStoreReference{Kind: storeKind, Name: storeName},
			Cleanup:       cleanup,
		},
	}
}

// bumpGeneration does what the API server does when deletion starts on an
// object with finalizers; the fake client does not.
func bumpGeneration(obj client.Object) {
	Expect(fakeK8sClient.Get(context.Background(), client.ObjectKeyFromObject(obj), obj)).To(Succeed())
	obj.SetGeneration(obj.GetGeneration() + 1)
	Expect(fakeK8sClient.Update(context.Background(), obj)).To(Succeed())
}

func setDestinationCleanup(name, cleanup string) {
	destination := &v1alpha1.Destination{}
	Expect(fakeK8sClient.Get(context.Background(), client.ObjectKey{Name: name}, destination)).To(Succeed())
	destination.Spec.Cleanup = cleanup
	Expect(fakeK8sClient.Update(context.Background(), destination)).To(Succeed())
}
