// Package steps works out what should exist for a Promise written as v1, and for its requests.
// It never calls the API server.
package steps

import (
	"errors"
	"fmt"

	"github.com/syntasso/kratix/api/conversion"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
)

const StepLabel = "kratix.io/step"

// Graph is the steps of one side of a Promise, the Promise's own or its requests', in the order they run.
type Graph struct {
	Promise        *platformv1alpha1.Promise
	PromiseVersion string
	WorkflowType   platformv1alpha1.Type
	Steps          []Step
}

type Step struct {
	ID       string
	Pipeline *platformv1.PipelineStep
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

	graph := Graph{Promise: promise, PromiseVersion: promiseVersion, WorkflowType: workflowType}
	for _, step := range specSteps {
		// The Promise's manifests are its dependencies, which are scheduled as spec.dependencies.
		if workflowType == platformv1alpha1.WorkflowTypePromise && step.Pipeline == nil && len(step.Manifests) > 0 {
			continue
		}
		if step.Pipeline == nil || (step.Pipeline.Configure == nil && step.Pipeline.Delete == nil) {
			return Graph{}, fmt.Errorf("step %q is not a pipeline step", step.ID)
		}
		graph.Steps = append(graph.Steps, Step{ID: step.ID, Pipeline: step.Pipeline})
	}
	if len(graph.Steps) > 1 {
		return Graph{}, errors.New("only one step is supported")
	}
	return graph, nil
}
