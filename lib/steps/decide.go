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
// step, changes; older Jobs of the step are left in place. A step that finished for the current input is not
// run again, even if its Job is gone.
func Decide(graph Graph, request *unstructured.Unstructured, seen Seen, now time.Time) (Decision, error) {
	previous, err := ReadStatus(request)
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

		last, hasLast := entryFor(previous, step.ID, hash)
		if hasLast && (last.Phase == PhaseSucceeded || last.Phase == PhaseFailed) {
			decision.Steps = append(decision.Steps, last)
			continue
		}

		entry := StepStatus{ID: step.ID, Hash: hash, Job: name, Phase: PhaseRunning}
		if job, ok := jobSeen(seen, name); ok {
			entry.Phase, entry.Message = jobPhase(job)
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

		entry.LastTransitionTime = metav1.NewTime(now)
		if hasLast && last.Phase == entry.Phase {
			entry.LastTransitionTime = last.LastTransitionTime
		}
		decision.Steps = append(decision.Steps, entry)
	}
	return decision, nil
}

func entryFor(entries []StepStatus, id, hash string) (StepStatus, bool) {
	for _, entry := range entries {
		if entry.ID == id && entry.Hash == hash {
			return entry, true
		}
	}
	return StepStatus{}, false
}

func jobSeen(seen Seen, name string) (batchv1.Job, bool) {
	for _, job := range seen.Jobs {
		if job.Name == name {
			return job, true
		}
	}
	return batchv1.Job{}, false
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
