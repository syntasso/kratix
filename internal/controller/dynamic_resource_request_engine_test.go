package controller_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/syntasso/kratix/api/v1"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/controller"
	"github.com/syntasso/kratix/lib/steps"
	"github.com/syntasso/kratix/lib/workflow"
)

var _ = Describe("DynamicResourceRequestController with a Promise written as v1", Label("v1"), func() {
	const (
		stepID    = "make-redis"
		stepImage = "ghcr.io/syntasso/make-redis:v1"
	)

	var (
		reconciler             *controller.DynamicResourceRequestController
		resReq                 *unstructured.Unstructured
		oldPathReconcileCalled bool
	)

	writePromiseAsV1 := func() {
		GinkgoHelper()
		v1Promise := &platformv1.Promise{
			ObjectMeta: promise.ObjectMeta,
			Spec: platformv1.PromiseSpec{
				API: promise.Spec.API,
				Resource: platformv1.ResourceSpec{Steps: []platformv1.Step{{
					ID: stepID,
					Pipeline: &platformv1.PipelineStep{Configure: &platformv1.PipelineSpec{
						Containers: []platformv1.Container{{Name: "main", Image: stepImage}},
					}},
				}}},
			},
		}
		Expect(promise.ConvertFrom(v1Promise)).To(Succeed())
		Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
		Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(promise), promise)).To(Succeed())
	}

	stepJobs := func() []batchv1.Job {
		GinkgoHelper()
		jobs := &batchv1.JobList{}
		Expect(fakeK8sClient.List(ctx, jobs, client.HasLabels{steps.StepLabel})).To(Succeed())
		return jobs.Items
	}

	reconcile := func() {
		GinkgoHelper()
		_, err := t.reconcileUntilCompletion(reconciler, resReq)
		Expect(err).NotTo(HaveOccurred())
	}

	BeforeEach(func() {
		ctx = context.Background()
		promise = createPromise(promisePath)
		l = ctrl.Log.WithName("controllers").WithName("dynamic")

		oldPathReconcileCalled = false
		controller.SetReconcileConfigureWorkflow(func(workflow.Opts) (bool, error) {
			oldPathReconcileCalled = true
			return false, nil
		})
	})

	When("the Promise is written as v1", func() {
		BeforeEach(func() {
			writePromiseAsV1()
			reconciler = newResourceRequestReconciler(events.NewFakeRecorder(1024))
			resReq = createResourceRequest()
			createPromiseRevision(fakeK8sClient, promise, "v1.0.0")
		})

		It("runs the step as a Job instead of the workflow", func() {
			reconcile()

			jobs := stepJobs()
			Expect(jobs).To(HaveLen(1))
			job := jobs[0]
			Expect(job.Labels).To(HaveKeyWithValue(steps.StepLabel, stepID))
			Expect(job.Name).To(HavePrefix(resReq.GetName() + "-" + stepID + "-"))
			Expect(job.Spec.Template.Spec.InitContainers).To(ContainElement(HaveField("Image", stepImage)))
			Expect(oldPathReconcileCalled).To(BeFalse())
		})

		It("does not create a second Job when reconciled again", func() {
			reconcile()
			reconcile()

			Expect(stepJobs()).To(HaveLen(1))
		})

		It("removes the step's Job and the request's Works when the request is deleted", func() {
			reconcile()
			Expect(stepJobs()).To(HaveLen(1))

			work := &v1alpha1.Work{ObjectMeta: metav1.ObjectMeta{
				Name:      "example-work",
				Namespace: resReq.GetNamespace(),
				Labels: map[string]string{
					v1alpha1.PromiseNameLabel:  promise.GetName(),
					v1alpha1.ResourceNameLabel: resReq.GetName(),
					v1alpha1.WorkTypeLabel:     v1alpha1.WorkTypeResource,
				},
			}}
			Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())

			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(resReq), resReq)).To(Succeed())
			Expect(resReq.GetFinalizers()).NotTo(BeEmpty())
			Expect(fakeK8sClient.Delete(ctx, resReq)).To(Succeed())
			setReconcileDeleteWorkflowToReturnFinished(resReq)
			reconcile()

			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(resReq), resReq)).To(MatchError(ContainSubstring("not found")))
			Expect(stepJobs()).To(BeEmpty())
			works := &v1alpha1.WorkList{}
			Expect(fakeK8sClient.List(ctx, works)).To(Succeed())
			Expect(works.Items).To(BeEmpty())
		})
	})

	When("the Promise is not written as v1", func() {
		BeforeEach(func() {
			reconciler = newResourceRequestReconciler(events.NewFakeRecorder(1024))
			resReq = createResourceRequest()
			createPromiseRevision(fakeK8sClient, promise, "v1.0.0")
		})

		It("runs the workflow", func() {
			reconcile()

			Expect(oldPathReconcileCalled).To(BeTrue())
			Expect(stepJobs()).To(BeEmpty())
		})
	})
})
