package controller_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/controller"
	"github.com/syntasso/kratix/lib/resourceutil"
	"github.com/syntasso/kratix/lib/steps"
	"github.com/syntasso/kratix/lib/workflow"
)

var _ = Describe("PromiseController with a Promise written as v1", Label("v1"), func() {
	const (
		stepID    = "setup"
		stepImage = "ghcr.io/syntasso/setup:v1"
	)

	var workflowReconcileCalled bool

	setupStep := func() platformv1.Step {
		return platformv1.Step{ID: stepID, Pipeline: &platformv1.PipelineStep{
			Configure: &platformv1alpha1.PipelineSpec{
				Containers: []platformv1alpha1.Container{{Name: "main", Image: stepImage}},
			},
		}}
	}

	dependenciesStep := func() platformv1.Step {
		return platformv1.Step{ID: "dependencies", Manifests: []runtime.RawExtension{{
			Raw: []byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"redis-operator"}}`),
		}}}
	}

	writePromiseAsV1 := func(promiseSteps ...platformv1.Step) {
		GinkgoHelper()
		Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
		v1Promise := &platformv1.Promise{
			ObjectMeta: promise.ObjectMeta,
			Spec: platformv1.PromiseSpec{
				API:     promise.Spec.API,
				Promise: platformv1.StepsSpec{Steps: promiseSteps},
			},
		}
		Expect(convertPromiseFromV1(v1Promise, promise)).To(Succeed())
		promise.SetGeneration(1)
		Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
	}

	stepJobs := func() []batchv1.Job {
		GinkgoHelper()
		jobs := &batchv1.JobList{}
		Expect(fakeK8sClient.List(ctx, jobs, client.HasLabels{steps.StepLabel})).To(Succeed())
		return jobs.Items
	}

	finishJob := func(conditionType batchv1.JobConditionType) {
		GinkgoHelper()
		jobs := stepJobs()
		Expect(jobs).To(HaveLen(1))
		job := jobs[0]
		job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{Type: conditionType, Status: corev1.ConditionTrue})
		Expect(fakeK8sClient.Status().Update(ctx, &job)).To(Succeed())
	}

	reconcile := func() {
		GinkgoHelper()
		_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
			funcs: []func(client.Object) error{autoMarkCRDAsEstablished, markAllWorksAsReady},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
	}

	BeforeEach(func() {
		setUpPromiseReconciler()
		promise = createPromise(promisePath)

		workflowReconcileCalled = false
		controller.SetReconcileConfigureWorkflow(func(workflow.Opts) (bool, error) {
			workflowReconcileCalled = true
			return false, nil
		})
	})

	When("the Promise has a step of its own", func() {
		BeforeEach(func() {
			writePromiseAsV1(setupStep())
			reconcile()
		})

		It("runs the step as a Job named after the Promise, instead of the workflow", func() {
			jobs := stepJobs()
			Expect(jobs).To(HaveLen(1))
			Expect(jobs[0].Name).To(MatchRegexp("^" + promise.GetName() + "-" + stepID + "-[0-9a-f]{10}$"))
			Expect(jobs[0].Labels).To(HaveKeyWithValue(platformv1alpha1.WorkflowTypeLabel, string(platformv1alpha1.WorkflowTypePromise)))
			Expect(jobs[0].Spec.Template.Spec.InitContainers).To(ContainElement(HaveField("Image", stepImage)))
			Expect(workflowReconcileCalled).To(BeFalse())
		})

		It("records the step as Running and is not Ready while its Job runs", func() {
			Expect(promise.Status.Kratix.Steps).To(ConsistOf(SatisfyAll(
				HaveField("ID", stepID),
				HaveField("Job", stepJobs()[0].Name),
				HaveField("Phase", platformv1alpha1.StepPhaseRunning),
			)))
			Expect(apimeta.FindStatusCondition(promise.Status.Conditions, resourceutil.ConfigureWorkflowCompletedCondition)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", resourceutil.PipelinesInProgressReason),
			))
			Expect(apimeta.IsStatusConditionTrue(promise.Status.Conditions, "Ready")).To(BeFalse())
		})

		It("does not start a second Job when reconciled again", func() {
			reconcile()
			Expect(stepJobs()).To(HaveLen(1))
		})

		It("becomes Ready once the step's Job has finished", func() {
			finishJob(batchv1.JobComplete)
			reconcile()

			Expect(promise.Status.Kratix.Steps).To(ConsistOf(HaveField("Phase", platformv1alpha1.StepPhaseSucceeded)))
			Expect(apimeta.IsStatusConditionTrue(promise.Status.Conditions, resourceutil.ConfigureWorkflowCompletedCondition)).To(BeTrue())
			Expect(promise.Status.Status).To(Equal(platformv1alpha1.PromiseStatusAvailable))
			Expect(apimeta.FindStatusCondition(promise.Status.Conditions, "Ready")).To(SatisfyAll(
				HaveField("Status", metav1.ConditionTrue),
				HaveField("ObservedGeneration", promise.GetGeneration()),
			))
			Expect(stepJobs()).To(HaveLen(1))
		})

		It("is Stalled and does not run the step again when its Job fails", func() {
			finishJob(batchv1.JobFailed)
			reconcile()

			Expect(promise.Status.Kratix.Steps).To(ConsistOf(HaveField("Phase", platformv1alpha1.StepPhaseFailed)))
			Expect(apimeta.IsStatusConditionTrue(promise.Status.Conditions, "Stalled")).To(BeTrue())
			Expect(apimeta.IsStatusConditionTrue(promise.Status.Conditions, "Ready")).To(BeFalse())
			Expect(stepJobs()).To(HaveLen(1))
		})
	})

	When("the Promise has dependencies", func() {
		BeforeEach(func() {
			writePromiseAsV1(dependenciesStep(), setupStep())
			reconcile()
		})

		It("schedules them as a Work, as for a Promise not written as v1", func() {
			works := &platformv1alpha1.WorkList{}
			Expect(fakeK8sClient.List(ctx, works, client.MatchingLabels{platformv1alpha1.PromiseNameLabel: promise.GetName()})).To(Succeed())
			Expect(works.Items).To(HaveLen(1))
			Expect(works.Items[0].Spec.WorkloadGroups[0].Workloads).To(HaveLen(1))
			Expect(inCompressedContents(works.Items[0].Spec.WorkloadGroups[0].Workloads[0].Content, []byte("redis-operator"))).To(BeTrue())
		})

		It("runs only the pipeline step as a Job", func() {
			Expect(stepJobs()).To(ConsistOf(HaveField("Labels", HaveKeyWithValue(steps.StepLabel, stepID))))
		})
	})
})
