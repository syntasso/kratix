// Package steps works out what should exist for a Promise written as v1, and for its requests.
// It never calls the API server.
package steps

import (
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"

	"github.com/syntasso/kratix/api/conversion"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
)

const StepLabel = "kratix.io/step"

// Graph is the steps of one side of a Promise, the Promise's own or its requests'.
type Graph struct {
	Promise        *platformv1alpha1.Promise
	PromiseVersion string
	WorkflowType   platformv1alpha1.Type
	Steps          []GraphStep
}

// GraphStep is either a pipeline step or a manifests step.
type GraphStep struct {
	ID        string
	Needs     []string `json:",omitempty"`
	Pipeline  *platformv1.PipelineStep
	Manifests []runtime.RawExtension
}

func (g *GraphStep) IsPipeline() bool {
	return g.Pipeline != nil
}

func (g *GraphStep) IsManifests() bool {
	return len(g.Manifests) > 0
}

func Build(promise *platformv1alpha1.Promise, promiseVersion string, workflowType platformv1alpha1.Type) (Graph, error) {
	spec, err := conversion.V1SpecFromAnnotation(promise)
	if err != nil {
		return Graph{}, err
	}

	specSteps := spec.Resource.Steps
	if workflowType == platformv1alpha1.WorkflowTypePromise {
		specSteps = spec.Promise.Steps
	}

	if err := platformv1.ValidateSteps(specSteps); err != nil {
		return Graph{}, err
	}

	graph := Graph{Promise: promise, PromiseVersion: promiseVersion, WorkflowType: workflowType}
	stepsWithDeletePipeline := 0
	for _, step := range stepsInRunOrder(specSteps) {
		switch {
		case step.Pipeline != nil && len(step.Manifests) > 0:
			return Graph{}, fmt.Errorf("step %q has both a pipeline and manifests", step.ID)
		case len(step.Manifests) > 0:
			graph.Steps = append(graph.Steps, GraphStep{ID: step.ID, Needs: step.Needs, Manifests: step.Manifests})
		case step.Pipeline != nil && (step.Pipeline.Configure != nil || step.Pipeline.Delete != nil):
			if step.Pipeline.Delete != nil {
				stepsWithDeletePipeline++
			}
			graph.Steps = append(graph.Steps, GraphStep{ID: step.ID, Needs: step.Needs, Pipeline: step.Pipeline})
		default:
			return Graph{}, fmt.Errorf("step %q has neither a pipeline nor manifests", step.ID)
		}
	}
	if stepsWithDeletePipeline > 1 {
		return Graph{}, fmt.Errorf("%s steps can have at most one step with a delete pipeline", workflowType)
	}
	return graph, nil
}

func stepsInRunOrder(steps []platformv1.Step) []platformv1.Step {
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
