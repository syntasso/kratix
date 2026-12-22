package steps

import (
	"slices"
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
	decider := stepDecider{
		graph: graph, obj: obj, seen: seen, now: now, action: action,
		lastObservedStepStatuses: lastObservedStepStatuses,
	}

	var decision Decision
	for _, step := range graph.Steps {
		if stepHasNothingToRunFor(step, action) {
			continue
		}
		// graph.Steps is in run order, so decision.Steps already holds every step this step needs.
		objects, stepStatus, err := decider.decideStep(step, decision.Steps)
		if err != nil {
			return Decision{}, err
		}
		decision.Objects = append(decision.Objects, objects...)
		decision.Steps = append(decision.Steps, stepStatus)
	}
	return decision, nil
}

type stepDecider struct {
	graph                    Graph
	obj                      *unstructured.Unstructured
	seen                     Seen
	now                      time.Time
	action                   platformv1alpha1.Action
	lastObservedStepStatuses []platformv1alpha1.StepStatus
}

// On delete, a manifests step's Work is removed along with the rest of the request's or Promise's Works.
func stepHasNothingToRunFor(step GraphStep, action platformv1alpha1.Action) bool {
	if action == platformv1alpha1.WorkflowActionDelete {
		return step.IsManifests() || step.Pipeline.Delete == nil
	}
	return step.IsPipeline() && step.Pipeline.Configure == nil
}

func (d stepDecider) decideStep(step GraphStep, statusesOfEarlierSteps []platformv1alpha1.StepStatus,
) ([]client.Object, platformv1alpha1.StepStatus, error) {
	if step.IsManifests() {
		return d.decideManifestsStep(step, statusesOfEarlierSteps)
	}
	return d.decidePipelineStep(step, statusesOfEarlierSteps)
}

func (d stepDecider) decidePipelineStep(step GraphStep, statusesOfEarlierSteps []platformv1alpha1.StepStatus,
) ([]client.Object, platformv1alpha1.StepStatus, error) {
	hash, err := inputHash(d.obj, step, d.action, findHashesOfNeededSteps(step, statusesOfEarlierSteps))
	if err != nil {
		return nil, platformv1alpha1.StepStatus{}, err
	}
	name := jobName(d.obj.GetName(), step.ID, hash)

	outputs := &platformv1alpha1.StepOutputs{Job: name}
	if d.action == platformv1alpha1.WorkflowActionConfigure {
		outputs.Work = pipelineWorkName(d.seen, step.ID)
	}

	lastObservedStepStatus := findStepStatusWithHash(d.lastObservedStepStatuses, step.ID, hash)
	if lastObservedStepStatus != nil && hasFinished(*lastObservedStepStatus) {
		stepStatus := *lastObservedStepStatus
		stepStatus.Pipeline = outputs
		return nil, stepStatus, nil
	}

	stepStatus := platformv1alpha1.StepStatus{ID: step.ID, Hash: hash, Pipeline: outputs}
	var objects []client.Object
	neededStepsNotYetSucceeded := findNeededStepsNotYetSucceeded(step, statusesOfEarlierSteps)
	job := findJobNamed(d.seen, name)
	switch {
	case len(neededStepsNotYetSucceeded) > 0:
		stepStatus.Phase = platformv1alpha1.StepPhasePending
		stepStatus.Message = waitingForMessage(neededStepsNotYetSucceeded)
	case job != nil:
		stepStatus.Phase, stepStatus.Message = jobPhase(*job)
	case otherJobOfStepIsRunning(d.seen, step.ID, name):
		stepStatus.Phase = platformv1alpha1.StepPhasePending
	default:
		objects, err = d.newJobWithItsObjects(step, name)
		if err != nil {
			return nil, platformv1alpha1.StepStatus{}, err
		}
		stepStatus.Phase = platformv1alpha1.StepPhaseRunning
	}
	stepStatus.LastTransitionTime = d.lastTransitionTime(lastObservedStepStatus, stepStatus.Phase)
	return objects, stepStatus, nil
}

func (d stepDecider) newJobWithItsObjects(step GraphStep, name string) ([]client.Object, error) {
	resources, err := pipelineResources(d.graph, step, d.obj, d.action)
	if err != nil {
		return nil, err
	}
	job := resources.Job
	job.Name = name
	job.Labels[StepLabel] = step.ID
	return append(resources.GetObjects(), job), nil
}

// lastTransitionTime keeps the time the step last changed phase while its phase stays the same.
func (d stepDecider) lastTransitionTime(lastObservedStepStatus *platformv1alpha1.StepStatus,
	phase platformv1alpha1.StepPhase,
) metav1.Time {
	if lastObservedStepStatus != nil && lastObservedStepStatus.Phase == phase {
		return lastObservedStepStatus.LastTransitionTime
	}
	return metav1.NewTime(d.now)
}

// A step with only a delete pipeline is not in statusesOfEarlierSteps when configuring, so it adds no hash.
func findHashesOfNeededSteps(step GraphStep, statusesOfEarlierSteps []platformv1alpha1.StepStatus) map[string]string {
	hashesOfNeededSteps := map[string]string{}
	for _, earlierStepStatus := range statusesOfEarlierSteps {
		if slices.Contains(step.Needs, earlierStepStatus.ID) {
			hashesOfNeededSteps[earlierStepStatus.ID] = earlierStepStatus.Hash
		}
	}
	return hashesOfNeededSteps
}

// A step with only a delete pipeline is not in statusesOfEarlierSteps when configuring, so it never
// holds up a step that needs it.
func findNeededStepsNotYetSucceeded(step GraphStep, statusesOfEarlierSteps []platformv1alpha1.StepStatus) []string {
	var neededStepsNotYetSucceeded []string
	for _, earlierStepStatus := range statusesOfEarlierSteps {
		if slices.Contains(step.Needs, earlierStepStatus.ID) && earlierStepStatus.Phase != platformv1alpha1.StepPhaseSucceeded {
			neededStepsNotYetSucceeded = append(neededStepsNotYetSucceeded, earlierStepStatus.ID)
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
