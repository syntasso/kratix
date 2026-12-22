// Package steps works out what should exist for a Promise written as v1, and for its requests.
// It never calls the API server.
package steps

import (
	"github.com/syntasso/kratix/api/conversion"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
)

const StepLabel = "kratix.io/step"

// WorkflowSteps is the steps under the Promise's spec.resource or spec.promise.
type WorkflowSteps struct {
	Promise               *platformv1alpha1.Promise
	PromiseVersion        string
	WorkflowType          platformv1alpha1.Type
	StepsInTraversalOrder []platformv1.Step
}

func BuildWorkflowSteps(promise *platformv1alpha1.Promise, promiseVersion string, workflowType platformv1alpha1.Type,
) (WorkflowSteps, error) {
	spec, err := conversion.V1SpecFromAnnotation(promise)
	if err != nil {
		return WorkflowSteps{}, err
	}

	specSteps := spec.Resource.Steps
	if workflowType == platformv1alpha1.WorkflowTypePromise {
		specSteps = spec.Promise.Steps
	}

	if err := platformv1.ValidateSteps(specSteps); err != nil {
		return WorkflowSteps{}, err
	}
	return WorkflowSteps{
		Promise:               promise,
		PromiseVersion:        promiseVersion,
		WorkflowType:          workflowType,
		StepsInTraversalOrder: stepsInTraversalOrder(specSteps),
	}, nil
}

func stepsInTraversalOrder(steps []platformv1.Step) []platformv1.Step {
	var orderedSteps []platformv1.Step
	alreadyOrderedStepIDs := map[string]bool{}
	for range steps {
		nextStep, found := findFirstStepWithAllNeedsAlreadyOrdered(steps, alreadyOrderedStepIDs)
		if !found {
			return orderedSteps
		}
		orderedSteps = append(orderedSteps, nextStep)
		alreadyOrderedStepIDs[nextStep.ID] = true
	}
	return orderedSteps
}

func findFirstStepWithAllNeedsAlreadyOrdered(
	steps []platformv1.Step, alreadyOrderedStepIDs map[string]bool,
) (platformv1.Step, bool) {
	for _, step := range steps {
		if alreadyOrderedStepIDs[step.ID] {
			continue
		}
		if allNeedsAlreadyOrdered(step, alreadyOrderedStepIDs) {
			return step, true
		}
	}
	return platformv1.Step{}, false
}

// A step can go next in the list when either:
//  1. it has no needs, or
//  2. every step it needs is already in the list.
func allNeedsAlreadyOrdered(step platformv1.Step, alreadyOrderedStepIDs map[string]bool) bool {
	for _, neededID := range step.Needs {
		if !alreadyOrderedStepIDs[neededID] {
			return false
		}
	}
	return true
}
