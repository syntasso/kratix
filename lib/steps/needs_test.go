package steps_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/steps"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("DesiredForConfigure for steps with needs", func() {
	readPromiseSteps := func(specSteps ...platformv1.Step) steps.ResourceOrPromiseSteps {
		resourceOrPromiseSteps, err := steps.ReadResourceOrPromiseSteps(storedPromise(specSteps...), "v1.2.0", platformv1alpha1.WorkflowTypeResource)
		Expect(err).NotTo(HaveOccurred())
		return resourceOrPromiseSteps
	}

	desiredFor := func(resourceOrPromiseSteps steps.ResourceOrPromiseSteps, jobs ...batchv1.Job) steps.Desired {
		desired, err := steps.DesiredForConfigure(resourceOrPromiseSteps, request("my-db", map[string]any{"size": "small"}), steps.Observed{Jobs: jobs}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		return desired
	}

	jobsIn := func(objects []client.Object) []*batchv1.Job {
		var jobs []*batchv1.Job
		for _, object := range objects {
			if job, ok := object.(*batchv1.Job); ok {
				jobs = append(jobs, job)
			}
		}
		return jobs
	}

	jobOfStep := func(desired steps.Desired, stepID string) *batchv1.Job {
		for _, job := range jobsIn(desired.Objects) {
			if job.Labels[steps.StepLabel] == stepID {
				return job
			}
		}
		Fail("no Job for step " + stepID)
		return nil
	}

	finished := func(job *batchv1.Job, condition batchv1.JobConditionType) batchv1.Job {
		job.Status.Conditions = []batchv1.JobCondition{{Type: condition, Status: corev1.ConditionTrue}}
		return *job
	}

	stepStatusOf := func(desired steps.Desired, stepID string) platformv1alpha1.StepStatus {
		for _, stepStatus := range desired.Steps {
			if stepStatus.ID == stepID {
				return stepStatus
			}
		}
		Fail("no status for step " + stepID)
		return platformv1alpha1.StepStatus{}
	}

	It("runs steps that need nothing at the same time", func() {
		desired := desiredFor(readPromiseSteps(pipelineStepNamed("network"), pipelineStepNamed("cache")))

		Expect(jobsIn(desired.Objects)).To(HaveLen(2))
		Expect(desired.Steps).To(ConsistOf(
			HaveField("Phase", platformv1alpha1.StepPhaseRunning),
			HaveField("Phase", platformv1alpha1.StepPhaseRunning),
		))
	})

	It("keeps a step Pending, with no Job, until the step it needs has succeeded", func() {
		desired := desiredFor(readPromiseSteps(pipelineStepNamed("db", "network"), pipelineStepNamed("network")))

		Expect(jobsIn(desired.Objects)).To(ConsistOf(HaveField("Labels", HaveKeyWithValue(steps.StepLabel, "network"))))
		Expect(stepStatusOf(desired, "db")).To(SatisfyAll(
			HaveField("Phase", platformv1alpha1.StepPhasePending),
			HaveField("Message", "waiting for network"),
		))
	})

	It("names every step it is still waiting for", func() {
		desired := desiredFor(readPromiseSteps(pipelineStepNamed("network"), pipelineStepNamed("cache"), pipelineStepNamed("db", "network", "cache")))

		Expect(stepStatusOf(desired, "db").Message).To(Equal("waiting for network, cache"))
	})

	It("runs the step once the step it needs has succeeded", func() {
		resourceOrPromiseSteps := readPromiseSteps(pipelineStepNamed("network"), pipelineStepNamed("db", "network"))
		networkJob := jobOfStep(desiredFor(resourceOrPromiseSteps), "network")

		desired := desiredFor(resourceOrPromiseSteps, finished(networkJob, batchv1.JobComplete))

		Expect(jobOfStep(desired, "db")).NotTo(BeNil())
		Expect(stepStatusOf(desired, "db").Phase).To(Equal(platformv1alpha1.StepPhaseRunning))
	})

	It("keeps the step Pending when the step it needs fails", func() {
		resourceOrPromiseSteps := readPromiseSteps(pipelineStepNamed("network"), pipelineStepNamed("db", "network"))
		networkJob := jobOfStep(desiredFor(resourceOrPromiseSteps), "network")

		desired := desiredFor(resourceOrPromiseSteps, finished(networkJob, batchv1.JobFailed))

		Expect(jobsIn(desired.Objects)).To(BeEmpty())
		Expect(stepStatusOf(desired, "network").Phase).To(Equal(platformv1alpha1.StepPhaseFailed))
		Expect(stepStatusOf(desired, "db")).To(SatisfyAll(
			HaveField("Phase", platformv1alpha1.StepPhasePending),
			HaveField("Message", "waiting for network"),
		))
	})

	It("does not wait for a step that only has a delete pipeline", func() {
		cleanup := stepWithDeletePipeline("cleanup")
		cleanup.Pipeline.Configure = nil

		desired := desiredFor(readPromiseSteps(cleanup, pipelineStepNamed("db", "cleanup")))

		Expect(jobOfStep(desired, "db")).NotTo(BeNil())
		Expect(stepStatusOf(desired, "db").Phase).To(Equal(platformv1alpha1.StepPhaseRunning))
	})

	It("gives a step a new hash when a step it needs changes, so it runs again after it", func() {
		before := desiredFor(readPromiseSteps(pipelineStepNamed("network"), pipelineStepNamed("db", "network")))

		changedNetwork := pipelineStepNamed("network")
		changedNetwork.Pipeline.Configure.Containers[0].Image = "acme/network:2.0"
		after := desiredFor(readPromiseSteps(changedNetwork, pipelineStepNamed("db", "network")))

		Expect(stepStatusOf(after, "db").Hash).NotTo(Equal(stepStatusOf(before, "db").Hash))
	})

	It("keeps the hash of a step that needs nothing when another step changes", func() {
		before := desiredFor(readPromiseSteps(pipelineStepNamed("network"), pipelineStepNamed("cache")))

		changedNetwork := pipelineStepNamed("network")
		changedNetwork.Pipeline.Configure.Containers[0].Image = "acme/network:2.0"
		after := desiredFor(readPromiseSteps(changedNetwork, pipelineStepNamed("cache")))

		Expect(stepStatusOf(after, "cache").Hash).To(Equal(stepStatusOf(before, "cache").Hash))
	})

	Describe("a manifests step", func() {
		manifestsStepNeeding := func(needs ...string) platformv1.Step {
			step := manifestsStep()
			step.Needs = needs
			return step
		}

		It("writes no Work while it waits for the step it needs", func() {
			desired := desiredFor(readPromiseSteps(pipelineStepNamed("network"), manifestsStepNeeding("network")))

			Expect(desired.Objects).NotTo(ContainElement(BeAssignableToTypeOf(&platformv1alpha1.Work{})))
			Expect(stepStatusOf(desired, "dependencies")).To(SatisfyAll(
				HaveField("Phase", platformv1alpha1.StepPhasePending),
				HaveField("Message", "waiting for network"),
			))
		})

		It("writes its Work once the step it needs has succeeded", func() {
			resourceOrPromiseSteps := readPromiseSteps(pipelineStepNamed("network"), manifestsStepNeeding("network"))
			networkJob := jobOfStep(desiredFor(resourceOrPromiseSteps), "network")

			desired := desiredFor(resourceOrPromiseSteps, finished(networkJob, batchv1.JobComplete))

			Expect(desired.Objects).To(ContainElement(BeAssignableToTypeOf(&platformv1alpha1.Work{})))
			Expect(stepStatusOf(desired, "dependencies").Phase).To(Equal(platformv1alpha1.StepPhaseSucceeded))
		})

		It("lets a step that needs it run straight away, as its Work is written in the same pass", func() {
			desired := desiredFor(readPromiseSteps(manifestsStep(), pipelineStepNamed("db", "dependencies")))

			Expect(jobOfStep(desired, "db")).NotTo(BeNil())
		})

		It("gets a new hash when a step it needs changes", func() {
			before := desiredFor(readPromiseSteps(pipelineStepNamed("network"), manifestsStepNeeding("network")))

			changedNetwork := pipelineStepNamed("network")
			changedNetwork.Pipeline.Configure.Containers[0].Image = "acme/network:2.0"
			after := desiredFor(readPromiseSteps(changedNetwork, manifestsStepNeeding("network")))

			Expect(stepStatusOf(after, "dependencies").Hash).NotTo(Equal(stepStatusOf(before, "dependencies").Hash))
		})
	})
})
