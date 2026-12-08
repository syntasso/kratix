package controller

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/resourceutil"
)

func resourceWorksNamespaceAndLabels(promise *v1alpha1.Promise, rr *unstructured.Unstructured, dryRun bool) (string, map[string]string) {
	return requestWorksNamespaceAndLabels(promise, rr.GetName(), rr.GetNamespace(), dryRun)
}

func requestWorksNamespaceAndLabels(
	promise *v1alpha1.Promise, requestName, requestNamespace string, dryRun bool,
) (string, map[string]string) {
	namespace, resourceNamespace := promise.ResourceWorkflowNamespaceFor(requestNamespace, dryRun), ""
	if promise.ResourceWorkflowNamespaceSetFor(dryRun) {
		resourceNamespace = requestNamespace
	}
	return namespace, resourceutil.GetWorkLabels(promise.GetName(), requestName, resourceNamespace, "", v1alpha1.WorkTypeResource)
}

// requestWorksListOptions selects one request's Works where its live or dry-run workflows write them.
func requestWorksListOptions(promise *v1alpha1.Promise, requestName, requestNamespace string, dryRun bool) *client.ListOptions {
	namespace, workLabels := requestWorksNamespaceAndLabels(promise, requestName, requestNamespace, dryRun)
	if dryRun {
		workLabels[v1alpha1.DryRunLabel] = "true"
	}
	return &client.ListOptions{Namespace: namespaceOrSystem(namespace), LabelSelector: labels.SelectorFromSet(workLabels)}
}
