package steps

import (
	"github.com/syntasso/kratix/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func pipelineResources(graph Graph, step Step, request *unstructured.Unstructured) (v1alpha1.PipelineJobResources, error) {
	pipeline := &v1alpha1.Pipeline{ObjectMeta: metav1.ObjectMeta{Name: step.ID}}
	for _, container := range step.Pipeline.Configure.Containers {
		pipeline.Spec.Containers = append(pipeline.Spec.Containers, v1alpha1.Container{Name: container.Name, Image: container.Image})
	}

	factory := pipeline.ForResource(graph.Promise, graph.PromiseVersion, v1alpha1.WorkflowActionConfigure, request, false)
	return factory.Resources([]corev1.EnvVar{{Name: "IS_LAST_PIPELINE", Value: "true"}})
}
