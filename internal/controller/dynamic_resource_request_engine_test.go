package controller_test

import (
	"time"

	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/syntasso/kratix/api/conversion"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/controller"
	"github.com/syntasso/kratix/lib/resourceutil"
	"github.com/syntasso/kratix/lib/steps"
	"github.com/syntasso/kratix/lib/workflow"
)

var _ = Describe("DynamicResourceRequestController with a Promise written as v1", Label("v1"), func() {
	const (
		stepID    = "make-redis"
		stepImage = "ghcr.io/syntasso/make-redis:v1"
	)

	var (
		reconciler              *controller.DynamicResourceRequestController
		resReq                  *unstructured.Unstructured
		workflowReconcileCalled bool
	)

	writePromiseAsV1 := func() {
		GinkgoHelper()
		v1Promise := &platformv1.Promise{
			ObjectMeta: promise.ObjectMeta,
			Spec: platformv1.PromiseSpec{
				API: promise.Spec.API,
				Resource: platformv1.StepsSpec{Steps: []platformv1.Step{{
					ID: stepID,
					Pipeline: &platformv1.PipelineStep{Configure: &platformv1alpha1.PipelineSpec{
						Containers: []platformv1alpha1.Container{{Name: "main", Image: stepImage}},
					}},
				}}},
			},
		}
		Expect(convertPromiseFromV1(v1Promise, promise)).To(Succeed())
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

	finishJob := func(conditionType batchv1.JobConditionType, message string) {
		GinkgoHelper()
		jobs := stepJobs()
		Expect(jobs).To(HaveLen(1))
		job := jobs[0]
		job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{
			Type:    conditionType,
			Status:  corev1.ConditionTrue,
			Message: message,
		})
		Expect(fakeK8sClient.Status().Update(ctx, &job)).To(Succeed())
	}

	latestRequest := func() *unstructured.Unstructured {
		GinkgoHelper()
		Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(resReq), resReq)).To(Succeed())
		return resReq
	}

	stepStatuses := func() []any {
		GinkgoHelper()
		entries, _, err := unstructured.NestedSlice(latestRequest().Object, "status", "kratix", "steps")
		Expect(err).NotTo(HaveOccurred())
		return entries
	}

	condition := func(conditionType string) *metav1.Condition {
		GinkgoHelper()
		return resourceutil.GetCondition(latestRequest(), conditionType)
	}

	BeforeEach(func() {
		ctx = context.Background()
		promise = createPromise(promisePath)
		l = ctrl.Log.WithName("controllers").WithName("dynamic")

		workflowReconcileCalled = false
		controller.SetReconcileConfigureWorkflow(func(workflow.Opts) (bool, error) {
			workflowReconcileCalled = true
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
			Expect(workflowReconcileCalled).To(BeFalse())
		})

		It("does not create a second Job when reconciled again", func() {
			reconcile()
			reconcile()

			Expect(stepJobs()).To(HaveLen(1))
		})

		It("records the step as Running while its Job runs", func() {
			reconcile()

			job := stepJobs()[0]
			Expect(stepStatuses()).To(ConsistOf(SatisfyAll(
				HaveKeyWithValue("id", stepID),
				HaveKeyWithValue("job", job.Name),
				HaveKeyWithValue("phase", string(platformv1alpha1.StepPhaseRunning)),
				HaveKeyWithValue("hash", Not(BeEmpty())),
			)))
			Expect(condition(resourceutil.ConfigureWorkflowCompletedCondition)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", resourceutil.PipelinesInProgressReason),
			))
			Expect(latestRequest().Object["status"]).To(HaveKeyWithValue("observedGeneration", BeNumerically("==", resReq.GetGeneration())))
		})

		It("becomes Ready once the step's Job completes", func() {
			reconcile()
			finishJob(batchv1.JobComplete, "")
			reconcile()

			Expect(stepStatuses()).To(ConsistOf(HaveKeyWithValue("phase", string(platformv1alpha1.StepPhaseSucceeded))))
			Expect(condition(resourceutil.ConfigureWorkflowCompletedCondition)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Reason", resourceutil.PipelinesExecutedSuccessfully),
			))
			Expect(condition(resourceutil.ReadyCondition)).To(HaveField("Status", metav1.ConditionTrue))
			Expect(stepJobs()).To(HaveLen(1))
		})

		It("is Stalled and not retried when the step's Job fails", func() {
			reconcile()
			finishJob(batchv1.JobFailed, "BackoffLimitExceeded")
			reconcile()

			Expect(stepStatuses()).To(ConsistOf(SatisfyAll(
				HaveKeyWithValue("phase", string(platformv1alpha1.StepPhaseFailed)),
				HaveKeyWithValue("message", ContainSubstring("BackoffLimitExceeded")),
			)))
			Expect(condition(resourceutil.ConfigureWorkflowCompletedCondition)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", resourceutil.ConfigureWorkflowCompletedFailedReason),
			))
			Expect(condition(resourceutil.ReadyCondition)).To(HaveField("Status", metav1.ConditionFalse))
			Expect(condition(resourceutil.StalledCondition)).To(HaveField("Status", metav1.ConditionTrue))
			Expect(stepJobs()).To(HaveLen(1))
		})

		It("does not mark the request for a rerun when the reconciliation interval passes", func() {
			reconcile()
			finishJob(batchv1.JobComplete, "")
			reconcile()

			request := latestRequest()
			setConfigureWorkflowStatus(request, metav1.ConditionTrue, time.Now().Add(-reconciler.ReconciliationInterval-time.Hour))
			Expect(fakeK8sClient.Status().Update(ctx, request)).To(Succeed())
			reconcile()

			Expect(latestRequest().GetLabels()).NotTo(HaveKey(resourceutil.ManualReconciliationLabel))
			Expect(stepJobs()).To(HaveLen(1))
		})

		It("gives each request its own Job", func() {
			other := resReq.DeepCopy()
			other.SetName(resReq.GetName() + "-other")
			other.SetResourceVersion("")
			other.SetUID("")
			other.Object["status"] = nil
			Expect(fakeK8sClient.Create(ctx, other)).To(Succeed())

			reconcile()
			_, err := t.reconcileUntilCompletion(reconciler, other)
			Expect(err).NotTo(HaveOccurred())

			jobs := stepJobs()
			Expect(jobs).To(HaveLen(2))
			Expect(jobs).To(ContainElements(
				HaveField("Labels", HaveKeyWithValue(platformv1alpha1.ResourceNameLabel, resReq.GetName())),
				HaveField("Labels", HaveKeyWithValue(platformv1alpha1.ResourceNameLabel, other.GetName())),
			))
		})

		It("returns the error when a Job cannot be created", func() {
			reconciler.Client = interceptor.NewClient(fakeK8sClient.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, isJob := obj.(*batchv1.Job); isJob {
						return errors.New("cannot create job")
					}
					return c.Create(ctx, obj, opts...)
				},
			})

			_, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(err).To(MatchError(ContainSubstring("cannot create job")))
		})

		It("removes the step's Job and the request's Works when the request is deleted", func() {
			reconcile()
			Expect(stepJobs()).To(HaveLen(1))

			work := &platformv1alpha1.Work{ObjectMeta: metav1.ObjectMeta{
				Name:      "example-work",
				Namespace: resReq.GetNamespace(),
				Labels: map[string]string{
					platformv1alpha1.PromiseNameLabel:  promise.GetName(),
					platformv1alpha1.ResourceNameLabel: resReq.GetName(),
					platformv1alpha1.WorkTypeLabel:     platformv1alpha1.WorkTypeResource,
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
			works := &platformv1alpha1.WorkList{}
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

			Expect(workflowReconcileCalled).To(BeTrue())
			Expect(stepJobs()).To(BeEmpty())
		})
	})
})

func convertPromiseFromV1(src *platformv1.Promise, dst *platformv1alpha1.Promise) error {
	promiseScheme := runtime.NewScheme()
	if err := platformv1alpha1.AddToScheme(promiseScheme); err != nil {
		return err
	}
	if err := platformv1.AddToScheme(promiseScheme); err != nil {
		return err
	}
	converter, err := conversion.NewPromiseConverter()(promiseScheme)
	if err != nil {
		return err
	}
	src = src.DeepCopy()
	src.TypeMeta = metav1.TypeMeta{APIVersion: platformv1.SchemeGroupVersion.String(), Kind: "Promise"}
	dst.TypeMeta = metav1.TypeMeta{APIVersion: platformv1alpha1.GroupVersion.String(), Kind: "Promise"}
	return converter.ConvertObject(context.Background(), src, dst)
}
