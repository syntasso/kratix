package steps

import (
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func pipelineResources(graph Graph, step Step, request *unstructured.Unstructured) (platformv1alpha1.PipelineJobResources, error) {
	pipeline := &platformv1alpha1.Pipeline{ObjectMeta: metav1.ObjectMeta{Name: step.ID}}
	if metadata := step.Pipeline.Metadata; metadata != nil {
		pipeline.Labels = metadata.Labels
		pipeline.Annotations = metadata.Annotations
	}

	if step.Pipeline.Configure != nil {
		pipeline.Spec = *step.Pipeline.Configure.DeepCopy()
	}

	factory := pipeline.ForResource(graph.Promise, graph.PromiseVersion, platformv1alpha1.WorkflowActionConfigure, request, false)
	return factory.Resources([]corev1.EnvVar{{Name: "IS_LAST_PIPELINE", Value: "true"}})
}
