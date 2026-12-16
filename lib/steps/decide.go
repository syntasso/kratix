package steps

import (
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Seen is what exists now, read from the cache by the caller.
type Seen struct {
	Jobs []batchv1.Job
}

// Decision is what should exist. Objects are created if missing, in order.
type Decision struct {
	Objects []client.Object
	Steps   []StepStatus
}

// Decide depends only on its arguments. A step runs again only when the request's spec or generation, or the
// step, changes; it waits until older Jobs of the step have finished, and leaves them in place. A step that
// finished for the current input is not run again, even if its Job is gone.
func Decide(graph Graph, request *unstructured.Unstructured, seen Seen, now time.Time) (Decision, error) {
	lastObservedStepStatuses, err := ReadStatus(request)
	if err != nil {
		return Decision{}, err
	}

	var decision Decision
	for _, step := range graph.Steps {
		hash, err := inputHash(request, step)
		if err != nil {
			return Decision{}, err
		}
		name := jobName(request.GetName(), step.ID, hash)

		lastObservedStepStatus := findStepStatusWithHash(lastObservedStepStatuses, step.ID, hash)
		if lastObservedStepStatus != nil && lastObservedStepStatus.hasFinished() {
			decision.Steps = append(decision.Steps, *lastObservedStepStatus)
			continue
		}

		stepStatus := StepStatus{ID: step.ID, Hash: hash, Job: name, Phase: PhaseRunning}
		if job := findJobNamed(seen, name); job != nil {
			stepStatus.Phase, stepStatus.Message = jobPhase(*job)
		} else if olderJobOfStepIsRunning(seen, step.ID) {
			stepStatus.Phase = PhasePending
		} else {
			resources, err := pipelineResources(graph, step, request)
			if err != nil {
				return Decision{}, err
			}
			job := resources.Job
			job.Name = name
			job.Labels[StepLabel] = step.ID
			decision.Objects = append(decision.Objects, resources.GetObjects()...)
			decision.Objects = append(decision.Objects, job)
		}

		stepStatus.LastTransitionTime = metav1.NewTime(now)
		if lastObservedStepStatus != nil && lastObservedStepStatus.Phase == stepStatus.Phase {
			stepStatus.LastTransitionTime = lastObservedStepStatus.LastTransitionTime
		}
		decision.Steps = append(decision.Steps, stepStatus)
	}
	return decision, nil
}

func findStepStatusWithHash(stepStatuses []StepStatus, stepID, hash string) *StepStatus {
	for i := range stepStatuses {
		if stepStatuses[i].ID == stepID && stepStatuses[i].Hash == hash {
			return &stepStatuses[i]
		}
	}
	return nil
}

func findJobNamed(seen Seen, name string) *batchv1.Job {
	for i := range seen.Jobs {
		if seen.Jobs[i].Name == name {
			return &seen.Jobs[i]
		}
	}
	return nil
}

func olderJobOfStepIsRunning(seen Seen, stepID string) bool {
	for _, job := range seen.Jobs {
		if job.Labels[StepLabel] != stepID {
			continue
		}
		if phase, _ := jobPhase(job); phase == PhaseRunning {
			return true
		}
	}
	return false
}

func jobPhase(job batchv1.Job) (Phase, string) {
	for _, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		switch condition.Type {
		case batchv1.JobComplete:
			return PhaseSucceeded, ""
		case batchv1.JobFailed:
			return PhaseFailed, condition.Message
		case batchv1.JobSuspended, batchv1.JobFailureTarget, batchv1.JobSuccessCriteriaMet:
			// The Job is still running until Complete or Failed is set.
		}
	}
	return PhaseRunning, ""
}
