package steps

import (
	"strings"
	"time"

	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Seen is what exists now, read from the cache by the caller.
type Seen struct {
	Jobs  []batchv1.Job
	Works []platformv1alpha1.Work
}

// Decision is what should exist. Objects are created if missing, in order.
type Decision struct {
	Objects []client.Object
	Steps   []platformv1alpha1.StepStatus
}

// Decide runs the configure pipeline of each step for obj, which is the Promise itself or one of its requests.
// It depends only on its arguments. A step runs again only when obj's spec or generation, or the step,
// changes; it waits until older Jobs of the step have finished, and leaves them in place. A step that
// finished for the current input is not run again, even if its Job is gone. A manifests step is its Work,
// which the caller writes in place, and has succeeded once that is written. A step waits as Pending
// until every step it needs has succeeded, and its hash includes theirs, so it runs again after them.
func Decide(graph Graph, obj *unstructured.Unstructured, seen Seen, now time.Time) (Decision, error) {
	return decide(graph, obj, seen, now, platformv1alpha1.WorkflowActionConfigure)
}

// DecideDelete runs the delete pipeline of each step that has one, as Decide does for configure. It waits
// for any other Job of the step, such as a configure Job still running, to finish first.
func DecideDelete(graph Graph, obj *unstructured.Unstructured, seen Seen, now time.Time) (Decision, error) {
	return decide(graph, obj, seen, now, platformv1alpha1.WorkflowActionDelete)
}

func decide(graph Graph, obj *unstructured.Unstructured, seen Seen, now time.Time, action platformv1alpha1.Action) (Decision, error) {
	lastObservedStepStatuses, err := ReadStatus(obj)
	if err != nil {
		return Decision{}, err
	}

	var decision Decision
	decidedStepStatuses := map[string]platformv1alpha1.StepStatus{}
	for _, step := range graph.Steps {
		hashesOfNeededSteps := findHashesOfNeededSteps(step, decidedStepStatuses)
		neededStepsNotYetSucceeded := findNeededStepsNotYetSucceeded(step, decidedStepStatuses)

		if step.Pipeline == nil {
			if action == platformv1alpha1.WorkflowActionDelete {
				continue
			}
			work, stepStatus, err := manifestsStepWork(graph, step, obj, lastObservedStepStatuses,
				hashesOfNeededSteps, neededStepsNotYetSucceeded, now)
			if err != nil {
				return Decision{}, err
			}
			if stepStatus.Phase == platformv1alpha1.StepPhaseSucceeded {
				decision.Objects = append(decision.Objects, work)
			}
			decision.Steps = append(decision.Steps, stepStatus)
			decidedStepStatuses[step.ID] = stepStatus
			continue
		}
		if pipelineSpec(step, action) == nil {
			continue
		}

		hash, err := inputHash(obj, step, action, hashesOfNeededSteps)
		if err != nil {
			return Decision{}, err
		}
		name := jobName(obj.GetName(), step.ID, hash)

		pipelineStatus := &platformv1alpha1.StepOutputs{Job: name}
		if action == platformv1alpha1.WorkflowActionConfigure {
			pipelineStatus.Work = pipelineWorkName(seen, step.ID)
		}

		lastObservedStepStatus := findStepStatusWithHash(lastObservedStepStatuses, step.ID, hash)
		if lastObservedStepStatus != nil && hasFinished(*lastObservedStepStatus) {
			stepStatus := *lastObservedStepStatus
			stepStatus.Pipeline = pipelineStatus
			decision.Steps = append(decision.Steps, stepStatus)
			decidedStepStatuses[step.ID] = stepStatus
			continue
		}

		stepStatus := platformv1alpha1.StepStatus{ID: step.ID, Hash: hash, Phase: platformv1alpha1.StepPhaseRunning, Pipeline: pipelineStatus}
		if len(neededStepsNotYetSucceeded) > 0 {
			stepStatus.Phase = platformv1alpha1.StepPhasePending
			stepStatus.Message = waitingForMessage(neededStepsNotYetSucceeded)
		} else if job := findJobNamed(seen, name); job != nil {
			stepStatus.Phase, stepStatus.Message = jobPhase(*job)
		} else if otherJobOfStepIsRunning(seen, step.ID, name) {
			stepStatus.Phase = platformv1alpha1.StepPhasePending
		} else {
			resources, err := pipelineResources(graph, step, obj, action)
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
		decidedStepStatuses[step.ID] = stepStatus
	}
	return decision, nil
}

// A step with only a delete pipeline is never decided for configure, so it has no hash to add.
func findHashesOfNeededSteps(step Step, decidedStepStatuses map[string]platformv1alpha1.StepStatus) map[string]string {
	hashesOfNeededSteps := map[string]string{}
	for _, neededID := range step.Needs {
		neededStepStatus, decided := decidedStepStatuses[neededID]
		if decided {
			hashesOfNeededSteps[neededID] = neededStepStatus.Hash
		}
	}
	return hashesOfNeededSteps
}

// A step with only a delete pipeline is never decided for configure, so it never holds up the steps
// that need it.
func findNeededStepsNotYetSucceeded(step Step, decidedStepStatuses map[string]platformv1alpha1.StepStatus) []string {
	var neededStepsNotYetSucceeded []string
	for _, neededID := range step.Needs {
		neededStepStatus, decided := decidedStepStatuses[neededID]
		if decided && neededStepStatus.Phase != platformv1alpha1.StepPhaseSucceeded {
			neededStepsNotYetSucceeded = append(neededStepsNotYetSucceeded, neededID)
		}
	}
	return neededStepsNotYetSucceeded
}

func waitingForMessage(neededStepsNotYetSucceeded []string) string {
	return "waiting for " + strings.Join(neededStepsNotYetSucceeded, ", ")
}

func hasFinished(s platformv1alpha1.StepStatus) bool {
	return s.Phase == platformv1alpha1.StepPhaseSucceeded || s.Phase == platformv1alpha1.StepPhaseFailed
}

func findStepStatusWithHash(stepStatuses []platformv1alpha1.StepStatus, stepID, hash string) *platformv1alpha1.StepStatus {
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

// pipelineWorkName finds the Work a step's pipeline writes. The pipeline keeps one Work, updated on
// each run, labelled with the step's id as its pipeline name.
func pipelineWorkName(seen Seen, stepID string) string {
	for _, work := range seen.Works {
		if work.Labels[platformv1alpha1.PipelineNameLabel] == stepID && work.Labels[StepLabel] == "" {
			return work.Name
		}
	}
	return ""
}

func otherJobOfStepIsRunning(seen Seen, stepID, name string) bool {
	for _, job := range seen.Jobs {
		if job.Labels[StepLabel] != stepID || job.Name == name {
			continue
		}
		if phase, _ := jobPhase(job); phase == platformv1alpha1.StepPhaseRunning {
			return true
		}
	}
	return false
}

func jobPhase(job batchv1.Job) (platformv1alpha1.StepPhase, string) {
	for _, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		switch condition.Type {
		case batchv1.JobComplete:
			return platformv1alpha1.StepPhaseSucceeded, ""
		case batchv1.JobFailed:
			return platformv1alpha1.StepPhaseFailed, condition.Message
		case batchv1.JobSuspended, batchv1.JobFailureTarget, batchv1.JobSuccessCriteriaMet:
			// The Job is still running until Complete or Failed is set.
		}
	}
	return platformv1alpha1.StepPhaseRunning, ""
}
