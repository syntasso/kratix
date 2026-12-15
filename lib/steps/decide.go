package steps

import (
	"time"

	batchv1 "k8s.io/api/batch/v1"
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
}

// Decide depends only on its arguments. A step runs again only when the request's spec or the step changes;
// older Jobs of the step are left in place.
func Decide(graph Graph, request *unstructured.Unstructured, seen Seen, _ time.Time) (Decision, error) {
	var decision Decision
	for _, step := range graph.Steps {
		hash, err := inputHash(request, step)
		if err != nil {
			return Decision{}, err
		}
		name := jobName(request.GetName(), step.ID, hash)
		if jobSeen(seen, name) {
			continue
		}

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
	return decision, nil
}

func jobSeen(seen Seen, name string) bool {
	for _, job := range seen.Jobs {
		if job.Name == name {
			return true
		}
	}
	return false
}
