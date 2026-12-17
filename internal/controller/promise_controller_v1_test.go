package controller_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/resourceutil"
)

var _ = Describe("PromiseController", Label("v1"), func() {
	BeforeEach(func() {
		setUpPromiseReconciler()
	})

	setPromiseGenerationToOne := func() {
		Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
		promise.SetGeneration(1)
		Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
	}

	setPromiseCondition := func(condition metav1.Condition) {
		Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
		apimeta.SetStatusCondition(&promise.Status.Conditions, condition)
		Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())
	}

	When("the workflow has completed and the requirements are fulfilled", func() {
		BeforeEach(func() {
			installRequiredPromise("kafka", "v1.2.0", "Available")
			promise = createPromise(promiseWithWorkflowPath)
			promise.Spec.RequiredPromises = []platformv1alpha1.RequiredPromise{{Name: "kafka", Version: "v1.2.0"}}
			promise.SetGeneration(1)
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

			setReconcileConfigureWorkflowToReturnFinished()
			setPromiseCondition(metav1.Condition{
				Type:    string(resourceutil.ConfigureWorkflowCompletedCondition),
				Status:  metav1.ConditionTrue,
				Reason:  "PipelinesExecutedSuccessfully",
				Message: "Pipelines completed",
			})

			_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
				funcs: []func(client.Object) error{autoMarkCRDAsEstablished, markAllWorksAsReady},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
		})

		It("is Ready at the current generation", func() {
			Expect(promise.Status.ObservedGeneration).To(Equal(int64(1)))

			ready := apimeta.FindStatusCondition(promise.Status.Conditions, "Ready")
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			Expect(ready.ObservedGeneration).To(Equal(int64(1)))

			reconciling := apimeta.FindStatusCondition(promise.Status.Conditions, "Reconciling")
			Expect(reconciling).NotTo(BeNil())
			Expect(reconciling.Status).To(Equal(metav1.ConditionFalse))

			stalled := apimeta.FindStatusCondition(promise.Status.Conditions, "Stalled")
			Expect(stalled).NotTo(BeNil())
			Expect(stalled.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	When("a required Promise is not installed", func() {
		BeforeEach(func() {
			promiseResourceName = "namespaces"
			expectedCRDName = promiseResourceName + "." + promiseGroup
			promise = createPromise(promiseWithRequirements)
			setPromiseGenerationToOne()

			_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
				funcs:           []func(client.Object) error{autoMarkCRDAsEstablished},
				requeueExpected: true,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
		})

		It("is Stalled and not Ready", func() {
			Expect(promise.Status.ObservedGeneration).To(Equal(int64(1)))

			stalled := apimeta.FindStatusCondition(promise.Status.Conditions, "Stalled")
			Expect(stalled).NotTo(BeNil())
			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal("RequirementsNotInstalled"))

			ready := apimeta.FindStatusCondition(promise.Status.Conditions, "Ready")
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	When("the Promise workflow has failed", func() {
		BeforeEach(func() {
			promise = createPromise(promiseWithWorkflowPath)
			setPromiseGenerationToOne()
			setReconcileConfigureWorkflowToReturnFinished()

			_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
				funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
			})
			Expect(err).NotTo(HaveOccurred())

			setPromiseCondition(metav1.Condition{
				Type:    string(resourceutil.ConfigureWorkflowCompletedCondition),
				Status:  metav1.ConditionFalse,
				Reason:  resourceutil.ConfigureWorkflowCompletedFailedReason,
				Message: "A Configure Pipeline has failed: promise-configure",
			})

			_, err = t.reconcileUntilCompletion(reconciler, promise, &opts{
				funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
		})

		It("is Stalled and not Ready", func() {
			stalled := apimeta.FindStatusCondition(promise.Status.Conditions, "Stalled")
			Expect(stalled).NotTo(BeNil())
			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal("ConfigureWorkflowFailed"))
			Expect(stalled.Message).To(ContainSubstring("promise-configure"))

			ready := apimeta.FindStatusCondition(promise.Status.Conditions, "Ready")
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	When("a Work is failing", func() {
		BeforeEach(func() {
			promise = createPromise(promisePath)
			setPromiseGenerationToOne()
			setReconcileConfigureWorkflowToReturnFinished()

			_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
				funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
			})
			Expect(err).NotTo(HaveOccurred())

			createAndUpdateWork(&platformv1alpha1.Work{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "failing-work",
					Namespace: platformv1alpha1.SystemNamespace,
					Labels: map[string]string{
						"kratix.io/promise-name": promise.GetName(),
						"kratix.io/work-type":    "promise",
					},
				},
			}, metav1.ConditionFalse, "Failing")

			_, err = t.reconcileUntilCompletion(reconciler, promise)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
		})

		It("is Stalled, names the Work and is not Ready", func() {
			stalled := apimeta.FindStatusCondition(promise.Status.Conditions, "Stalled")
			Expect(stalled).NotTo(BeNil())
			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal("WorksFailing"))
			Expect(stalled.Message).To(ContainSubstring("failing-work"))

			reconciling := apimeta.FindStatusCondition(promise.Status.Conditions, "Reconciling")
			Expect(reconciling).NotTo(BeNil())
			Expect(reconciling.Status).To(Equal(metav1.ConditionFalse))

			ready := apimeta.FindStatusCondition(promise.Status.Conditions, "Ready")
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	When("the Promise is paused", func() {
		BeforeEach(func() {
			promise = createPromise(promisePath)
			setPromiseGenerationToOne()

			_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
				funcs: []func(client.Object) error{autoMarkCRDAsEstablished, markAllWorksAsReady},
			})
			Expect(err).NotTo(HaveOccurred())

			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			promise.Labels["kratix.io/paused"] = "true"
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

			_, err = t.reconcileUntilCompletion(reconciler, promise)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
		})

		It("is Reconciling and not Ready", func() {
			reconciling := apimeta.FindStatusCondition(promise.Status.Conditions, "Reconciling")
			Expect(reconciling).NotTo(BeNil())
			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("Paused"))

			ready := apimeta.FindStatusCondition(promise.Status.Conditions, "Ready")
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		})

		It("is Ready again once unpaused", func() {
			delete(promise.Labels, "kratix.io/paused")
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

			_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
				funcs: []func(client.Object) error{autoMarkCRDAsEstablished, markAllWorksAsReady},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

			ready := apimeta.FindStatusCondition(promise.Status.Conditions, "Ready")
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		})
	})

	Describe("the request CRD's status.kratix", func() {
		kratixStatusSchema := func() apiextensionsv1.JSONSchemaProps {
			_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
				funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
			})
			Expect(err).NotTo(HaveOccurred())
			crd, err := fakeApiExtensionsClient.CustomResourceDefinitions().Get(ctx, expectedCRDName, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			return crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties["kratix"]
		}

		It("has steps when the Promise has a v1 spec", func() {
			promise = createPromise(promisePath)
			v1Promise := &platformv1.Promise{ObjectMeta: promise.ObjectMeta, Spec: platformv1.PromiseSpec{API: promise.Spec.API}}
			Expect(convertPromiseFromV1(v1Promise, promise)).To(Succeed())
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

			steps, ok := kratixStatusSchema().Properties["steps"]
			Expect(ok).To(BeTrue())
			Expect(steps.Type).To(Equal("array"))
			Expect(steps.Items).NotTo(BeNil())
			Expect(steps.Items.Schema).NotTo(BeNil())
			Expect(steps.Items.Schema.Type).To(Equal("object"))
			Expect(steps.Items.Schema.Properties).To(SatisfyAll(
				HaveKey("id"), HaveKey("hash"), HaveKey("phase"), HaveKey("message"), HaveKey("lastTransitionTime"),
				HaveKeyWithValue("pipeline", HaveField("Properties", SatisfyAll(HaveKey("job"), HaveKey("work")))),
				HaveKeyWithValue("manifests", HaveField("Properties", SatisfyAll(HaveKey("job"), HaveKey("work")))),
			))
		})

		It("has no steps when the Promise has no v1 spec", func() {
			promise = createPromise(promisePath)

			kratix := kratixStatusSchema()
			Expect(kratix.Properties).To(HaveKey("workflows"))
			Expect(kratix.Properties).NotTo(HaveKey("steps"))
		})
	})
})
