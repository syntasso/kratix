package steps

import (
	"slices"

	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// desiredStateForDelete goes through the steps backwards, so each step comes after every step that needs it.
// A step is deleted only once every step that needs it has gone. A step has gone once its delete pipeline,
// if it has one, has succeeded and none of its Works are left.
func (b desiredStateBuilder) desiredStateForDelete() (DesiredState, error) {
	stepsInReverseTraversalOrder := slices.Clone(b.workflowSteps.StepsInTraversalOrder)
	slices.Reverse(stepsInReverseTraversalOrder)

	var desiredState DesiredState
	for _, step := range stepsInReverseTraversalOrder {
		objects, worksToRemove, stepStatus, err := b.desiredForDeletingStep(step, desiredState.Steps)
		if err != nil {
			return DesiredState{}, err
		}
		desiredState.Objects = append(desiredState.Objects, objects...)
		desiredState.WorksToRemove = append(desiredState.WorksToRemove, worksToRemove...)
		desiredState.Steps = append(desiredState.Steps, stepStatus)
	}
	return desiredState, nil
}

func (b desiredStateBuilder) desiredForDeletingStep(step platformv1.Step, statusesOfStepsVisitedBefore []platformv1alpha1.StepStatus,
) ([]client.Object, []platformv1alpha1.Work, platformv1alpha1.StepStatus, error) {
	hash, err := inputHash(b.obj, step, b.action, nil)
	if err != nil {
		return nil, nil, platformv1alpha1.StepStatus{}, err
	}

	var outputs *platformv1alpha1.StepOutputs
	deleteJobName := ""
	if hasDeletePipeline(step) {
		deleteJobName = jobName(b.obj.GetName(), step.ID, hash)
		outputs = &platformv1alpha1.StepOutputs{Job: deleteJobName}
	}

	lastObservedStepStatus := findStepStatusWithHash(b.lastObservedStepStatuses, step.ID, hash)
	if lastObservedStepStatus != nil && hasFinished(*lastObservedStepStatus) {
		return nil, nil, *lastObservedStepStatus, nil
	}

	state := b.checkWhetherStepCanBeDeleted(step, deleteJobName, statusesOfStepsVisitedBefore)
	var objects []client.Object
	if state.readyToStart {
		objects, err = b.buildJobWithItsObjects(step, deleteJobName)
		if err != nil {
			return nil, nil, platformv1alpha1.StepStatus{}, err
		}
	}
	var worksToRemove []platformv1alpha1.Work
	if state.readyToRemoveWorks {
		worksToRemove = findWorksOfStep(b.observed, step.ID)
	}
	return objects, worksToRemove, platformv1alpha1.StepStatus{
		ID:                 step.ID,
		Hash:               hash,
		Phase:              state.phase,
		Message:            state.message,
		LastTransitionTime: b.lastTransitionTime(lastObservedStepStatus, state.phase),
		Pipeline:           outputs,
	}, nil
}

func (b desiredStateBuilder) checkWhetherStepCanBeDeleted(step platformv1.Step, deleteJobName string,
	statusesOfStepsVisitedBefore []platformv1alpha1.StepStatus,
) stepState {
	stepsThatNeedItNotYetGone := b.findStepsThatNeedItNotYetGone(step, statusesOfStepsVisitedBefore)
	if len(stepsThatNeedItNotYetGone) > 0 {
		return stepState{phase: platformv1alpha1.StepPhasePending, message: waitingForMessage(stepsThatNeedItNotYetGone)}
	}
	if otherJobOfStepIsRunning(b.observed, step.ID, deleteJobName) {
		return stepState{phase: platformv1alpha1.StepPhasePending}
	}
	if hasDeletePipeline(step) {
		job := findJobNamed(b.observed, deleteJobName)
		if job == nil {
			return stepState{phase: platformv1alpha1.StepPhaseRunning, readyToStart: true}
		}
		phase, message := jobPhase(*job)
		if phase != platformv1alpha1.StepPhaseSucceeded {
			return stepState{phase: phase, message: message}
		}
	}
	if len(findWorksOfStep(b.observed, step.ID)) > 0 {
		return stepState{phase: platformv1alpha1.StepPhaseRunning, message: "removing its Works", readyToRemoveWorks: true}
	}
	return stepState{phase: platformv1alpha1.StepPhaseSucceeded}
}

func (b desiredStateBuilder) findStepsThatNeedItNotYetGone(step platformv1.Step,
	statusesOfStepsVisitedBefore []platformv1alpha1.StepStatus,
) []string {
	var stepsThatNeedItNotYetGone []string
	for _, visitedStepStatus := range statusesOfStepsVisitedBefore {
		if visitedStepStatus.Phase == platformv1alpha1.StepPhaseSucceeded {
			continue
		}
		if b.stepNeeds(visitedStepStatus.ID, step.ID) {
			stepsThatNeedItNotYetGone = append(stepsThatNeedItNotYetGone, visitedStepStatus.ID)
		}
	}
	return stepsThatNeedItNotYetGone
}

func (b desiredStateBuilder) stepNeeds(stepID, neededStepID string) bool {
	for _, step := range b.workflowSteps.StepsInTraversalOrder {
		if step.ID == stepID {
			return slices.Contains(step.Needs, neededStepID)
		}
	}
	return false
}

func hasDeletePipeline(step platformv1.Step) bool {
	return step.IsPipeline() && step.Pipeline.Delete != nil
}

// A pipeline step's Works and a manifests step's Work all carry the step's id as their pipeline name.
func findWorksOfStep(observed Observed, stepID string) []platformv1alpha1.Work {
	var worksOfStep []platformv1alpha1.Work
	for _, work := range observed.Works {
		if work.Labels[platformv1alpha1.PipelineNameLabel] == stepID {
			worksOfStep = append(worksOfStep, work)
		}
	}
	return worksOfStep
}
