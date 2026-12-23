package steps

import (
	"fmt"
	"slices"
	"strings"
	"time"

	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Observed is what exists now, read from the cache by the caller.
type Observed struct {
	Jobs  []batchv1.Job
	Works []platformv1alpha1.Work
}

// DesiredState is what should exist. Objects are created if missing, in order. WorksToRemove are the
// Works that should no longer exist, and is only set on delete.
type DesiredState struct {
	Objects       []client.Object
	WorksToRemove []platformv1alpha1.Work
	Steps         []platformv1alpha1.StepStatus
}

// GenerateDesiredState works out the objects that should exist to run action's pipeline of each step for
// obj, which is the Promise itself or one of its requests, and the status of each step. It depends only on
// its arguments. A step runs again only when obj's spec or generation, or the step, changes; it waits until
// older Jobs of the step have finished, and leaves them in place. A step that finished for the current input
// is not run again, even if its Job is gone, unless it has run for another input since.
// A manifests step is its Work, which the caller writes in place, and has succeeded once that is written.
// A step waits as Pending until every step it needs has succeeded, and its hash includes theirs, so it runs
// again after them. On delete, see desiredStateForDelete.
func GenerateDesiredState(workflowSteps WorkflowSteps, obj *unstructured.Unstructured, observed Observed,
	action platformv1alpha1.Action, now time.Time,
) (DesiredState, error) {
	lastObservedStepStatuses, err := ReadStatus(obj)
	if err != nil {
		return DesiredState{}, err
	}
	builder := desiredStateBuilder{
		workflowSteps: workflowSteps, obj: obj, observed: observed, now: now, action: action,
		lastObservedStepStatuses: lastObservedStepStatuses,
	}

	if action == platformv1alpha1.WorkflowActionDelete {
		return builder.desiredStateForDelete()
	}

	var desiredState DesiredState
	for _, step := range workflowSteps.StepsInTraversalOrder {
		if step.IsPipeline() && step.Pipeline.Configure == nil {
			continue
		}
		// Each step comes after the steps it needs, so desiredState.Steps already holds them.
		objects, stepStatus, err := builder.desiredForStep(step, desiredState.Steps)
		if err != nil {
			return DesiredState{}, err
		}
		desiredState.Objects = append(desiredState.Objects, objects...)
		desiredState.Steps = append(desiredState.Steps, stepStatus)
	}
	return desiredState, nil
}

type desiredStateBuilder struct {
	workflowSteps            WorkflowSteps
	obj                      *unstructured.Unstructured
	observed                 Observed
	now                      time.Time
	action                   platformv1alpha1.Action
	lastObservedStepStatuses []platformv1alpha1.StepStatus
}

func (b desiredStateBuilder) desiredForStep(step platformv1.Step, statusesOfEarlierSteps []platformv1alpha1.StepStatus,
) ([]client.Object, platformv1alpha1.StepStatus, error) {
	if step.IsManifests() {
		return b.desiredForManifestsStep(step, statusesOfEarlierSteps)
	}
	return b.desiredForPipelineStep(step, statusesOfEarlierSteps)
}

func (b desiredStateBuilder) desiredForPipelineStep(step platformv1.Step, statusesOfEarlierSteps []platformv1alpha1.StepStatus,
) ([]client.Object, platformv1alpha1.StepStatus, error) {
	hash, err := inputHash(b.obj, step, b.action, findHashesOfNeededSteps(step, statusesOfEarlierSteps))
	if err != nil {
		return nil, platformv1alpha1.StepStatus{}, err
	}
	name, job := findJobForInput(b.observed, b.obj.GetName(), step.ID, hash)

	outputs := &platformv1alpha1.StepOutputs{Job: name}
	if b.action == platformv1alpha1.WorkflowActionConfigure {
		outputs.Work = pipelineWorkName(b.observed, step.ID)
	}

	lastObservedStepStatus := findStepStatusWithHash(b.lastObservedStepStatuses, step.ID, hash)
	if lastObservedStepStatus != nil && hasFinished(*lastObservedStepStatus) {
		stepStatus := *lastObservedStepStatus
		if stepStatus.Pipeline != nil {
			outputs.Job = stepStatus.Pipeline.Job
		}
		stepStatus.Pipeline = outputs
		return nil, stepStatus, nil
	}

	state := b.checkWhetherPipelineStepCanStart(step, job, statusesOfEarlierSteps)
	var objects []client.Object
	if state.readyToStart {
		objects, err = b.buildJobWithItsObjects(step, name)
		if err != nil {
			return nil, platformv1alpha1.StepStatus{}, err
		}
	}
	return objects, platformv1alpha1.StepStatus{
		ID:                 step.ID,
		Hash:               hash,
		Phase:              state.phase,
		Message:            state.message,
		LastTransitionTime: b.lastTransitionTime(lastObservedStepStatus, state.phase),
		Pipeline:           outputs,
	}, nil
}

type stepState struct {
	phase              platformv1alpha1.StepPhase
	message            string
	readyToStart       bool
	readyToRemoveWorks bool
}

func (b desiredStateBuilder) checkWhetherPipelineStepCanStart(step platformv1.Step, job *batchv1.Job,
	statusesOfEarlierSteps []platformv1alpha1.StepStatus,
) stepState {
	neededStepsNotYetSucceeded := findNeededStepsNotYetSucceeded(step, statusesOfEarlierSteps)
	if len(neededStepsNotYetSucceeded) > 0 {
		return stepState{phase: platformv1alpha1.StepPhasePending, message: waitingForMessage(neededStepsNotYetSucceeded)}
	}
	if job != nil {
		phase, message := jobPhase(*job)
		return stepState{phase: phase, message: message}
	}
	if otherJobOfStepIsRunning(b.observed, step.ID, "") {
		return stepState{phase: platformv1alpha1.StepPhasePending}
	}
	return stepState{phase: platformv1alpha1.StepPhaseRunning, readyToStart: true}
}

func (b desiredStateBuilder) buildJobWithItsObjects(step platformv1.Step, name string) ([]client.Object, error) {
	resources, err := pipelineResources(b.workflowSteps, step, b.obj, b.action)
	if err != nil {
		return nil, err
	}
	job := resources.Job
	job.Name = name
	job.Labels[StepLabel] = step.ID
	return append(resources.GetObjects(), job), nil
}

// lastTransitionTime keeps the time the step last changed phase while its phase stays the same.
func (b desiredStateBuilder) lastTransitionTime(lastObservedStepStatus *platformv1alpha1.StepStatus,
	phase platformv1alpha1.StepPhase,
) metav1.Time {
	if lastObservedStepStatus != nil && lastObservedStepStatus.Phase == phase {
		return lastObservedStepStatus.LastTransitionTime
	}
	return metav1.NewTime(b.now)
}

// A step with only a delete pipeline is not in statusesOfEarlierSteps when configuring, so it adds no hash.
func findHashesOfNeededSteps(step platformv1.Step, statusesOfEarlierSteps []platformv1alpha1.StepStatus) map[string]string {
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
func findNeededStepsNotYetSucceeded(step platformv1.Step, statusesOfEarlierSteps []platformv1alpha1.StepStatus) []string {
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

// findJobForInput returns the name of the Job that runs the step for hash, and the Job if it exists. A Job
// only counts while it is the step's newest: once the step has run for another input, going back to this one
// needs a new Job, as what the pipeline wrote is no longer from this input. The new Job's name ends in a number.
func findJobForInput(observed Observed, objName, stepID, hash string) (string, *batchv1.Job) {
	var newestForInput, newestForOtherInput *batchv1.Job
	for i := range observed.Jobs {
		job := &observed.Jobs[i]
		if strings.Contains(job.Name, "-"+hash) {
			newestForInput = newerJob(newestForInput, job)
		} else if job.Labels[StepLabel] == stepID {
			newestForOtherInput = newerJob(newestForOtherInput, job)
		}
	}
	if newestForInput != nil && newerJob(newestForInput, newestForOtherInput) == newestForInput {
		return newestForInput.Name, newestForInput
	}

	name := jobName(objName, stepID, hash)
	for run := 2; findJobNamed(observed, name) != nil; run++ {
		name = jobName(objName, stepID, fmt.Sprintf("%s-%d", hash, run))
	}
	return name, nil
}

// newerJob returns a when both were created in the same second.
func newerJob(a, b *batchv1.Job) *batchv1.Job {
	if a == nil || (b != nil && b.CreationTimestamp.After(a.CreationTimestamp.Time)) {
		return b
	}
	return a
}

func findJobNamed(observed Observed, name string) *batchv1.Job {
	for i := range observed.Jobs {
		if observed.Jobs[i].Name == name {
			return &observed.Jobs[i]
		}
	}
	return nil
}

// pipelineWorkName finds the Work a step's pipeline writes. The pipeline keeps one Work, updated on
// each run, labelled with the step's id as its pipeline name.
func pipelineWorkName(observed Observed, stepID string) string {
	for _, work := range observed.Works {
		if work.Labels[platformv1alpha1.PipelineNameLabel] == stepID && work.Labels[StepLabel] == "" {
			return work.Name
		}
	}
	return ""
}

func otherJobOfStepIsRunning(observed Observed, stepID, name string) bool {
	for _, job := range observed.Jobs {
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
