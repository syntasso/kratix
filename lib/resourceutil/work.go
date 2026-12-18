package resourceutil

import (
	"context"
	"fmt"

	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// GetWorkLabels returns the labels for a work object.
// Those labels are set by Kratix in the Work Creator stage of the workflow.
// It can be used to filter works belonging to a particular workflow.
func GetWorkLabels(promiseName, resourceName, resourceNamespace, pipelineName, workType string) map[string]string {
	l := map[string]string{}
	l[platformv1alpha1.PromiseNameLabel] = promiseName
	l[platformv1alpha1.WorkTypeLabel] = workType

	if pipelineName != "" {
		l[platformv1alpha1.PipelineNameLabel] = pipelineName
	}

	if resourceName != "" {
		l[platformv1alpha1.ResourceNameLabel] = resourceName
	}

	if resourceNamespace != "" {
		l[platformv1alpha1.ResourceNamespaceLabel] = resourceNamespace
	}
	return l
}

// GetAllWorksForResource returns the works in worksNamespace written for the
// resource request requestNamespace/resourceName.
func GetAllWorksForResource(k8sClient client.Reader, worksNamespace, promiseName, resourceName, requestNamespace string) ([]platformv1alpha1.Work, error) {
	workLabels := map[string]string{
		platformv1alpha1.PromiseNameLabel:  promiseName,
		platformv1alpha1.ResourceNameLabel: resourceName,
	}
	addResourceNamespaceLabel(workLabels, worksNamespace, requestNamespace)
	return getExistingWorks(k8sClient, worksNamespace, workLabels)
}

// GetWorksByType returns the works for the specified workflow type.
func GetWorksByType(k8sClient client.Client, workflowType platformv1alpha1.Type, obj *unstructured.Unstructured, pipelineNamespace string) ([]platformv1alpha1.Work, error) {
	l := map[string]string{
		platformv1alpha1.WorkTypeLabel: string(workflowType),
	}
	promiseName := obj.GetName()
	if workflowType == platformv1alpha1.WorkflowTypeResource {
		promiseName = obj.GetLabels()[platformv1alpha1.PromiseNameLabel]
		l[platformv1alpha1.ResourceNameLabel] = obj.GetName()
		addResourceNamespaceLabel(l, pipelineNamespace, obj.GetNamespace())
	}
	l[platformv1alpha1.PromiseNameLabel] = promiseName
	return getExistingWorks(k8sClient, pipelineNamespace, l)
}

// GetWork returns a Work object based on the provided inputs.
func GetWork(k8sClient client.Client, namespace string, labels map[string]string) (*platformv1alpha1.Work, error) {
	works, err := getExistingWorks(k8sClient, namespace, labels)
	if err != nil {
		return nil, err
	}

	//TODO test
	if len(works) > 1 {
		return nil, fmt.Errorf("more than 1 work exist with the matching labels: %q. Unable to update", labels)
	}

	if len(works) == 0 {
		return nil, nil
	}

	return &works[0], nil
}

// addResourceNamespaceLabel narrows workLabels to one request's works when
// they are in a pipeline namespace, where requests with the same name in other
// namespaces can write works too.
func addResourceNamespaceLabel(workLabels map[string]string, worksNamespace, requestNamespace string) {
	if worksNamespace != requestNamespace {
		workLabels[platformv1alpha1.ResourceNamespaceLabel] = requestNamespace
	}
}

func getExistingWorks(k8sClient client.Reader, namespace string, workLabels map[string]string) ([]platformv1alpha1.Work, error) {
	workSelectorLabel := labels.FormatLabels(workLabels)
	selector, err := labels.Parse(workSelectorLabel)
	if err != nil {
		return nil, err
	}
	works := platformv1alpha1.WorkList{}
	err = k8sClient.List(context.Background(), &works, &client.ListOptions{
		LabelSelector: selector,
		Namespace:     namespace,
	})
	if err != nil {
		return nil, err
	}

	return works.Items, nil
}
