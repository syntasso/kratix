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

var _ = Describe("Decide for steps with needs", func() {
	buildGraph := func(specSteps ...platformv1.Step) steps.Graph {
		graph, err := steps.Build(storedPromise(specSteps...), "v1.2.0", platformv1alpha1.WorkflowTypeResource)
		Expect(err).NotTo(HaveOccurred())
		return graph
	}

	decide := func(graph steps.Graph, jobs ...batchv1.Job) steps.Decision {
		decision, err := steps.Decide(graph, request("my-db", map[string]any{"size": "small"}), steps.Seen{Jobs: jobs}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		return decision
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

	jobOfStep := func(decision steps.Decision, stepID string) *batchv1.Job {
		for _, job := range jobsIn(decision.Objects) {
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

	stepStatusOf := func(decision steps.Decision, stepID string) platformv1alpha1.StepStatus {
		for _, stepStatus := range decision.Steps {
			if stepStatus.ID == stepID {
				return stepStatus
			}
		}
		Fail("no status for step " + stepID)
		return platformv1alpha1.StepStatus{}
	}

	It("runs steps that need nothing at the same time", func() {
		decision := decide(buildGraph(pipelineStepNamed("network"), pipelineStepNamed("cache")))

		Expect(jobsIn(decision.Objects)).To(HaveLen(2))
		Expect(decision.Steps).To(ConsistOf(
			HaveField("Phase", platformv1alpha1.StepPhaseRunning),
			HaveField("Phase", platformv1alpha1.StepPhaseRunning),
		))
	})

	It("keeps a step Pending, with no Job, until the step it needs has succeeded", func() {
		decision := decide(buildGraph(pipelineStepNamed("db", "network"), pipelineStepNamed("network")))

		Expect(jobsIn(decision.Objects)).To(ConsistOf(HaveField("Labels", HaveKeyWithValue(steps.StepLabel, "network"))))
		Expect(stepStatusOf(decision, "db")).To(SatisfyAll(
			HaveField("Phase", platformv1alpha1.StepPhasePending),
			HaveField("Message", "waiting for network"),
		))
	})

	It("names every step it is still waiting for", func() {
		decision := decide(buildGraph(pipelineStepNamed("network"), pipelineStepNamed("cache"), pipelineStepNamed("db", "network", "cache")))

		Expect(stepStatusOf(decision, "db").Message).To(Equal("waiting for network, cache"))
	})

	It("runs the step once the step it needs has succeeded", func() {
		graph := buildGraph(pipelineStepNamed("network"), pipelineStepNamed("db", "network"))
		networkJob := jobOfStep(decide(graph), "network")

		decision := decide(graph, finished(networkJob, batchv1.JobComplete))

		Expect(jobOfStep(decision, "db")).NotTo(BeNil())
		Expect(stepStatusOf(decision, "db").Phase).To(Equal(platformv1alpha1.StepPhaseRunning))
	})

	It("keeps the step Pending when the step it needs fails", func() {
		graph := buildGraph(pipelineStepNamed("network"), pipelineStepNamed("db", "network"))
		networkJob := jobOfStep(decide(graph), "network")

		decision := decide(graph, finished(networkJob, batchv1.JobFailed))

		Expect(jobsIn(decision.Objects)).To(BeEmpty())
		Expect(stepStatusOf(decision, "network").Phase).To(Equal(platformv1alpha1.StepPhaseFailed))
		Expect(stepStatusOf(decision, "db")).To(SatisfyAll(
			HaveField("Phase", platformv1alpha1.StepPhasePending),
			HaveField("Message", "waiting for network"),
		))
	})

	It("does not wait for a step that only has a delete pipeline", func() {
		cleanup := stepWithDeletePipeline("cleanup")
		cleanup.Pipeline.Configure = nil

		decision := decide(buildGraph(cleanup, pipelineStepNamed("db", "cleanup")))

		Expect(jobOfStep(decision, "db")).NotTo(BeNil())
		Expect(stepStatusOf(decision, "db").Phase).To(Equal(platformv1alpha1.StepPhaseRunning))
	})

	It("gives a step a new hash when a step it needs changes, so it runs again after it", func() {
		before := decide(buildGraph(pipelineStepNamed("network"), pipelineStepNamed("db", "network")))

		changedNetwork := pipelineStepNamed("network")
		changedNetwork.Pipeline.Configure.Containers[0].Image = "acme/network:2.0"
		after := decide(buildGraph(changedNetwork, pipelineStepNamed("db", "network")))

		Expect(stepStatusOf(after, "db").Hash).NotTo(Equal(stepStatusOf(before, "db").Hash))
	})

	It("keeps the hash of a step that needs nothing when another step changes", func() {
		before := decide(buildGraph(pipelineStepNamed("network"), pipelineStepNamed("cache")))

		changedNetwork := pipelineStepNamed("network")
		changedNetwork.Pipeline.Configure.Containers[0].Image = "acme/network:2.0"
		after := decide(buildGraph(changedNetwork, pipelineStepNamed("cache")))

		Expect(stepStatusOf(after, "cache").Hash).To(Equal(stepStatusOf(before, "cache").Hash))
	})

	Describe("a manifests step", func() {
		manifestsStepNeeding := func(needs ...string) platformv1.Step {
			step := manifestsStep()
			step.Needs = needs
			return step
		}

		It("writes no Work while it waits for the step it needs", func() {
			decision := decide(buildGraph(pipelineStepNamed("network"), manifestsStepNeeding("network")))

			Expect(decision.Objects).NotTo(ContainElement(BeAssignableToTypeOf(&platformv1alpha1.Work{})))
			Expect(stepStatusOf(decision, "dependencies")).To(SatisfyAll(
				HaveField("Phase", platformv1alpha1.StepPhasePending),
				HaveField("Message", "waiting for network"),
			))
		})

		It("writes its Work once the step it needs has succeeded", func() {
			graph := buildGraph(pipelineStepNamed("network"), manifestsStepNeeding("network"))
			networkJob := jobOfStep(decide(graph), "network")

			decision := decide(graph, finished(networkJob, batchv1.JobComplete))

			Expect(decision.Objects).To(ContainElement(BeAssignableToTypeOf(&platformv1alpha1.Work{})))
			Expect(stepStatusOf(decision, "dependencies").Phase).To(Equal(platformv1alpha1.StepPhaseSucceeded))
		})

		It("lets a step that needs it run straight away, as its Work is written in the same pass", func() {
			decision := decide(buildGraph(manifestsStep(), pipelineStepNamed("db", "dependencies")))

			Expect(jobOfStep(decision, "db")).NotTo(BeNil())
		})

		It("gets a new hash when a step it needs changes", func() {
			before := decide(buildGraph(pipelineStepNamed("network"), manifestsStepNeeding("network")))

			changedNetwork := pipelineStepNamed("network")
			changedNetwork.Pipeline.Configure.Containers[0].Image = "acme/network:2.0"
			after := decide(buildGraph(changedNetwork, manifestsStepNeeding("network")))

			Expect(stepStatusOf(after, "dependencies").Hash).NotTo(Equal(stepStatusOf(before, "dependencies").Hash))
		})
	})
})
