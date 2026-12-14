package controller_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/lib/workflow"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/controller"
	"github.com/syntasso/kratix/lib/resourceutil"
)

var _ = Describe("DynamicResourceRequestController", Label("v1"), func() {
	var (
		reconciler          *controller.DynamicResourceRequestController
		resReq              *unstructured.Unstructured
		resReqNameNamespace types.NamespacedName
		work                *v1alpha1.Work
	)

	BeforeEach(func() {
		ctx = context.Background()
		promise = createPromise(promisePath)
		l = ctrl.Log.WithName("controllers").WithName("dynamic")
		reconciler = newResourceRequestReconciler(events.NewFakeRecorder(1024))

		resReq = createResourceRequest()
		resReqNameNamespace = client.ObjectKeyFromObject(resReq)
		createPromiseRevision(fakeK8sClient, promise, "v1.0.0")

		_, err := t.reconcileUntilCompletion(reconciler, resReq)
		Expect(err).NotTo(HaveOccurred())
		Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
		setReconcileConfigureWorkflowToReturnFinished()

		work = &v1alpha1.Work{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: resReq.GetNamespace(),
				Labels: map[string]string{
					"kratix.io/promise-name":  promise.GetName(),
					"kratix.io/resource-name": resReq.GetName(),
					"kratix.io/work-type":     "resource",
				},
			},
		}
	})

	createWorkWithConditions := func(conditions ...metav1.Condition) {
		GinkgoHelper()
		work.Status = v1alpha1.WorkStatus{Conditions: conditions}
		Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
		Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())
	}

	reconcileAndGetRequest := func() *unstructured.Unstructured {
		GinkgoHelper()
		_, err := t.reconcileUntilCompletion(reconciler, resReq)
		Expect(err).NotTo(HaveOccurred())
		Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
		return resReq
	}

	makeRequestReady := func() {
		GinkgoHelper()
		setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
		createWorkWithConditions(metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Message: "Ready"})
		request := reconcileAndGetRequest()
		Expect(resourceutil.GetCondition(request, "Ready").Status).To(Equal(metav1.ConditionTrue))
	}

	It("is Ready at the current generation once the workflow completed and the Works succeeded", func() {
		makeRequestReady()

		request := reconcileAndGetRequest()
		Expect(resourceutil.GetObservedGeneration(request)).To(Equal(request.GetGeneration()))
		Expect(resourceutil.GetCondition(request, "Ready")).To(SatisfyAll(
			HaveField("Status", metav1.ConditionTrue),
			HaveField("Reason", "ReconciliationSucceeded"),
			HaveField("ObservedGeneration", request.GetGeneration()),
		))
		Expect(resourceutil.GetCondition(request, "Reconciling")).To(SatisfyAll(
			HaveField("Status", metav1.ConditionFalse),
			HaveField("ObservedGeneration", request.GetGeneration()),
		))
		Expect(resourceutil.GetCondition(request, "Stalled")).To(SatisfyAll(
			HaveField("Status", metav1.ConditionFalse),
			HaveField("ObservedGeneration", request.GetGeneration()),
		))
	})

	When("there is a spec change", func() {
		It("is shows Reconciling for the current generation and Ready from the previous generation", func() {
			makeRequestReady()

			resReq.SetGeneration(2)
			Expect(unstructured.SetNestedField(resReq.Object, "large", "spec", "size")).To(Succeed())
			Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())
			controller.SetReconcileConfigureWorkflow(workflow.ReconcileConfigure)

			request := reconcileAndGetRequest()
			Expect(resourceutil.GetConfigureWorkflowCompletedConditionStatus(request)).To(Equal(metav1.ConditionFalse))
			Expect(resourceutil.GetObservedGeneration(request)).To(Equal(int64(2)))
			Expect(resourceutil.GetCondition(request, "Reconciling")).To(SatisfyAll(
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Reason", "WorkflowRunning"),
				HaveField("ObservedGeneration", int64(2)),
			))
			Expect(resourceutil.GetCondition(request, "Ready")).To(SatisfyAll(
				HaveField("Status", metav1.ConditionTrue),
				HaveField("ObservedGeneration", int64(1)),
			))
		})
	})

	It("is Reconciling while the request is paused", func() {
		makeRequestReady()

		resReq.SetLabels(map[string]string{"kratix.io/paused": "true"})
		Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())

		request := reconcileAndGetRequest()
		Expect(resourceutil.GetCondition(request, "Reconciling")).To(SatisfyAll(
			HaveField("Status", metav1.ConditionTrue),
			HaveField("Reason", "Paused"),
		))
		Expect(resourceutil.GetCondition(request, "Ready").Status).To(Equal(metav1.ConditionFalse))
		Expect(resourceutil.GetCondition(request, "Stalled").Status).To(Equal(metav1.ConditionFalse))
	})

	When("the configure workflow failed", func() {
		It("is Stalled and names the pipeline", func() {
			setConfigureWorkflowAsFailed(resReq, "first-pipeline")

			request := reconcileAndGetRequest()
			Expect(resourceutil.GetCondition(request, "Stalled")).To(SatisfyAll(
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Reason", "ConfigureWorkflowFailed"),
				HaveField("Message", ContainSubstring("first-pipeline")),
			))
			Expect(resourceutil.GetCondition(request, "Ready").Status).To(Equal(metav1.ConditionFalse))
			Expect(resourceutil.GetCondition(request, "Reconciling").Status).To(Equal(metav1.ConditionFalse))
		})
	})

	DescribeTable("is Stalled and names the Work when a Work",
		func(expectedReason string, workConditions ...metav1.Condition) {
			createWorkWithConditions(workConditions...)

			request := reconcileAndGetRequest()
			Expect(resourceutil.GetCondition(request, "Stalled")).To(SatisfyAll(
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Reason", expectedReason),
				HaveField("Message", ContainSubstring(work.GetName())),
			))
			Expect(resourceutil.GetCondition(request, "Ready").Status).To(Equal(metav1.ConditionFalse))
		},
		Entry("is failing", "WorksFailing",
			metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Message: "Failing"},
		),
		Entry("is misplaced", "WorksMisplaced",
			metav1.Condition{Type: "ScheduleSucceeded", Status: metav1.ConditionFalse, Reason: "DestinationSelectorMismatch"},
			metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Misplaced", Message: "Misplaced"},
		),
		Entry("could not be scheduled", "WorksUnscheduled",
			metav1.Condition{Type: "ScheduleSucceeded", Status: metav1.ConditionFalse, Reason: "UnscheduledWorkloads"},
			metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: "UnscheduledWorkloads", Message: "Pending"},
		),
	)
})
