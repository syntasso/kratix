package steps

import (
	"encoding/json"
	"fmt"

	"github.com/syntasso/kratix/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func pipelineResources(graph Graph, step Step, request *unstructured.Unstructured) (v1alpha1.PipelineJobResources, error) {
	pipeline := &v1alpha1.Pipeline{ObjectMeta: metav1.ObjectMeta{Name: step.ID}}
	if metadata := step.Pipeline.Metadata; metadata != nil {
		pipeline.Labels = metadata.Labels
		pipeline.Annotations = metadata.Annotations
	}

	// The v1 and v1alpha1 pipeline specs share their JSON shape.
	specJSON, err := json.Marshal(step.Pipeline.Configure)
	if err != nil {
		return v1alpha1.PipelineJobResources{}, fmt.Errorf("step %q: %w", step.ID, err)
	}
	if err := json.Unmarshal(specJSON, &pipeline.Spec); err != nil {
		return v1alpha1.PipelineJobResources{}, fmt.Errorf("step %q: %w", step.ID, err)
	}

	factory := pipeline.ForResource(graph.Promise, graph.PromiseVersion, v1alpha1.WorkflowActionConfigure, request, false)
	return factory.Resources([]corev1.EnvVar{{Name: "IS_LAST_PIPELINE", Value: "true"}})
}
