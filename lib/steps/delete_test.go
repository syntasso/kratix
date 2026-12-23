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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("GenerateDesiredState to delete, for steps with needs", func() {
	var rr *unstructured.Unstructured

	BeforeEach(func() {
		rr = request("my-db", map[string]any{"size": "small"})
	})

	readResourceSteps := func(specSteps ...platformv1.Step) steps.WorkflowSteps {
		resourceSteps, err := steps.BuildWorkflowSteps(storedPromise(specSteps...), "v1.2.0", platformv1alpha1.WorkflowTypeResource)
		Expect(err).NotTo(HaveOccurred())
		return resourceSteps
	}

	generateDesiredStateForDelete := func(resourceSteps steps.WorkflowSteps, observed steps.Observed) steps.DesiredState {
		desiredState, err := steps.GenerateDesiredState(resourceSteps, rr, observed, platformv1alpha1.WorkflowActionDelete, time.Now())
		Expect(err).NotTo(HaveOccurred())
		return desiredState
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

	jobOfStep := func(desiredState steps.DesiredState, stepID string) *batchv1.Job {
		for _, job := range jobsIn(desiredState.Objects) {
			if job.Labels[steps.StepLabel] == stepID {
				return job
			}
		}
		Fail("no Job for step " + stepID)
		return nil
	}

	finished := func(job *batchv1.Job, condition batchv1.JobConditionType, message string) batchv1.Job {
		job.Status.Conditions = []batchv1.JobCondition{{Type: condition, Status: corev1.ConditionTrue, Message: message}}
		return *job
	}

	stepStatusOf := func(desiredState steps.DesiredState, stepID string) platformv1alpha1.StepStatus {
		for _, stepStatus := range desiredState.Steps {
			if stepStatus.ID == stepID {
				return stepStatus
			}
		}
		Fail("no status for step " + stepID)
		return platformv1alpha1.StepStatus{}
	}

	workOfStep := func(name, stepID string) platformv1alpha1.Work {
		return platformv1alpha1.Work{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "default", Labels: map[string]string{platformv1alpha1.PipelineNameLabel: stepID},
		}}
	}

	It("lists the steps backwards", func() {
		desiredState := generateDesiredStateForDelete(readResourceSteps(
			stepWithDeletePipeline("network"), stepWithDeletePipelineNeeding("db", "network"), stepWithDeletePipeline("cache"),
		), steps.Observed{})

		Expect(desiredState.Steps).To(HaveExactElements(
			HaveField("ID", "cache"), HaveField("ID", "db"), HaveField("ID", "network"),
		))
	})

	It("deletes the steps nothing needs at the same time", func() {
		desiredState := generateDesiredStateForDelete(readResourceSteps(
			stepWithDeletePipeline("network"), stepWithDeletePipelineNeeding("db", "network"), stepWithDeletePipeline("cache"),
		), steps.Observed{})

		Expect(jobsIn(desiredState.Objects)).To(ConsistOf(
			HaveField("Labels", HaveKeyWithValue(steps.StepLabel, "db")),
			HaveField("Labels", HaveKeyWithValue(steps.StepLabel, "cache")),
		))
		Expect(stepStatusOf(desiredState, "network")).To(SatisfyAll(
			HaveField("Phase", platformv1alpha1.StepPhasePending),
			HaveField("Message", "waiting for db"),
		))
	})

	It("names every step that still needs it", func() {
		desiredState := generateDesiredStateForDelete(readResourceSteps(
			stepWithDeletePipeline("network"), stepWithDeletePipelineNeeding("db", "network"), stepWithDeletePipelineNeeding("cache", "network"),
		), steps.Observed{})

		Expect(stepStatusOf(desiredState, "network")).To(HaveField("Message", "waiting for cache, db"))
	})

	It("deletes a step once every step that needs it has gone", func() {
		resourceSteps := readResourceSteps(stepWithDeletePipeline("network"), stepWithDeletePipelineNeeding("db", "network"))
		dbJob := jobOfStep(generateDesiredStateForDelete(resourceSteps, steps.Observed{}), "db")

		desiredState := generateDesiredStateForDelete(resourceSteps, steps.Observed{Jobs: []batchv1.Job{finished(dbJob, batchv1.JobComplete, "")}})

		Expect(stepStatusOf(desiredState, "db")).To(HaveField("Phase", platformv1alpha1.StepPhaseSucceeded))
		Expect(jobsIn(desiredState.Objects)).To(ConsistOf(HaveField("Labels", HaveKeyWithValue(steps.StepLabel, "network"))))
	})

	It("removes a step's Works once its delete pipeline has succeeded, and keeps the steps it needs waiting until they are gone", func() {
		resourceSteps := readResourceSteps(stepWithDeletePipeline("network"), stepWithDeletePipelineNeeding("db", "network"))
		dbJob := jobOfStep(generateDesiredStateForDelete(resourceSteps, steps.Observed{}), "db")

		desiredState := generateDesiredStateForDelete(resourceSteps, steps.Observed{
			Jobs:  []batchv1.Job{finished(dbJob, batchv1.JobComplete, "")},
			Works: []platformv1alpha1.Work{workOfStep("my-db-db-work", "db"), workOfStep("my-db-network-work", "network")},
		})

		Expect(desiredState.WorksToRemove).To(ConsistOf(HaveField("Name", "my-db-db-work")))
		Expect(stepStatusOf(desiredState, "db")).To(SatisfyAll(
			HaveField("Phase", platformv1alpha1.StepPhaseRunning),
			HaveField("Message", "removing its Works"),
		))
		Expect(stepStatusOf(desiredState, "network")).To(HaveField("Message", "waiting for db"))
		Expect(jobsIn(desiredState.Objects)).To(BeEmpty())
	})

	It("keeps a step's Works while its delete pipeline is running", func() {
		resourceSteps := readResourceSteps(stepWithDeletePipeline("db"))

		desiredState := generateDesiredStateForDelete(resourceSteps, steps.Observed{
			Works: []platformv1alpha1.Work{workOfStep("my-db-db-work", "db")},
		})

		Expect(desiredState.WorksToRemove).To(BeEmpty())
		Expect(stepStatusOf(desiredState, "db")).To(HaveField("Phase", platformv1alpha1.StepPhaseRunning))
	})

	It("removes the Works of a step with no delete pipeline straight away", func() {
		desiredState := generateDesiredStateForDelete(readResourceSteps(pipelineStepNamed("db")), steps.Observed{
			Works: []platformv1alpha1.Work{workOfStep("my-db-db-work", "db")},
		})

		Expect(desiredState.Objects).To(BeEmpty())
		Expect(desiredState.WorksToRemove).To(ConsistOf(HaveField("Name", "my-db-db-work")))
		Expect(stepStatusOf(desiredState, "db")).To(HaveField("Phase", platformv1alpha1.StepPhaseRunning))
	})

	It("keeps the steps it needs waiting when a delete pipeline fails", func() {
		resourceSteps := readResourceSteps(stepWithDeletePipeline("network"), stepWithDeletePipelineNeeding("db", "network"))
		dbJob := jobOfStep(generateDesiredStateForDelete(resourceSteps, steps.Observed{}), "db")

		desiredState := generateDesiredStateForDelete(resourceSteps, steps.Observed{
			Jobs:  []batchv1.Job{finished(dbJob, batchv1.JobFailed, "teardown failed")},
			Works: []platformv1alpha1.Work{workOfStep("my-db-db-work", "db")},
		})

		Expect(stepStatusOf(desiredState, "db")).To(SatisfyAll(
			HaveField("Phase", platformv1alpha1.StepPhaseFailed),
			HaveField("Message", "teardown failed"),
		))
		Expect(desiredState.WorksToRemove).To(BeEmpty())
		Expect(stepStatusOf(desiredState, "network")).To(HaveField("Phase", platformv1alpha1.StepPhasePending))
		Expect(jobsIn(desiredState.Objects)).To(BeEmpty())
	})

	It("carries on from the next step after a restart, without running a gone step again", func() {
		resourceSteps := readResourceSteps(stepWithDeletePipeline("network"), stepWithDeletePipelineNeeding("db", "network"))
		dbStatus := stepStatusOf(generateDesiredStateForDelete(resourceSteps, steps.Observed{}), "db")
		dbStatus.Phase = platformv1alpha1.StepPhaseSucceeded
		setStepStatus(rr, []platformv1alpha1.StepStatus{dbStatus})

		desiredState := generateDesiredStateForDelete(resourceSteps, steps.Observed{})

		Expect(stepStatusOf(desiredState, "db")).To(HaveField("Phase", platformv1alpha1.StepPhaseSucceeded))
		Expect(jobsIn(desiredState.Objects)).To(ConsistOf(HaveField("Labels", HaveKeyWithValue(steps.StepLabel, "network"))))
	})

	It("deletes a step that only has a delete pipeline, and needs nothing, straight away", func() {
		cleanup := stepWithDeletePipeline("cleanup")
		cleanup.Pipeline.Configure = nil

		desiredState := generateDesiredStateForDelete(readResourceSteps(stepWithDeletePipeline("network"), cleanup), steps.Observed{})

		Expect(jobsIn(desiredState.Objects)).To(ContainElement(HaveField("Labels", HaveKeyWithValue(steps.StepLabel, "cleanup"))))
	})
})
