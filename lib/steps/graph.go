// Package steps works out what should exist for a request of a Promise written as v1.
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

// Graph is one Promise's steps, in the order they run.
type Graph struct {
	Promise        *platformv1alpha1.Promise
	PromiseVersion string
	Steps          []Step
}

type Step struct {
	ID       string
	Pipeline *platformv1.PipelineStep
}

func Build(promise *platformv1alpha1.Promise, promiseVersion string) (Graph, error) {
	spec, err := conversion.V1SpecFromAnnotation(promise)
	if err != nil {
		return Graph{}, err
	}
	if len(spec.Resource.Steps) > 1 {
		return Graph{}, errors.New("only one step is supported")
	}

	graph := Graph{Promise: promise, PromiseVersion: promiseVersion}
	for _, step := range spec.Resource.Steps {
		if step.Pipeline == nil || step.Pipeline.Configure == nil {
			return Graph{}, fmt.Errorf("step %q is not a pipeline step with configure", step.ID)
		}
		graph.Steps = append(graph.Steps, Step{ID: step.ID, Pipeline: step.Pipeline})
	}
	return graph, nil
}
