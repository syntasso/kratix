package steps

import (
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func pipelineSpec(step GraphStep, action platformv1alpha1.Action) *platformv1alpha1.PipelineSpec {
	if action == platformv1alpha1.WorkflowActionDelete {
		return step.Pipeline.Delete
	}
	return step.Pipeline.Configure
}

func pipelineResources(graph Graph, step GraphStep, obj *unstructured.Unstructured, action platformv1alpha1.Action,
) (platformv1alpha1.PipelineJobResources, error) {
	pipeline := &platformv1alpha1.Pipeline{ObjectMeta: metav1.ObjectMeta{Name: step.ID}}
	if metadata := step.Pipeline.Metadata; metadata != nil {
		pipeline.Labels = metadata.Labels
		pipeline.Annotations = metadata.Annotations
	}
	pipeline.Spec = *pipelineSpec(step, action).DeepCopy()

	factory := pipeline.ForResource(graph.Promise, graph.PromiseVersion, action, obj, false)
	if graph.WorkflowType == platformv1alpha1.WorkflowTypePromise {
		factory = pipeline.ForPromise(graph.Promise, action)
	}
	return factory.Resources([]corev1.EnvVar{{Name: "IS_LAST_PIPELINE", Value: "false"}})
}
