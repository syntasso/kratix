package steps_test

import (
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/conversion"
	platformv1 "github.com/syntasso/kratix/api/v1"
	"github.com/syntasso/kratix/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

const promiseCRD = `{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition",` +
	`"metadata":{"name":"databases.acme.org"},` +
	`"spec":{"group":"acme.org","scope":"Namespaced","names":{"kind":"Database","plural":"databases","singular":"database"},` +
	`"versions":[{"name":"v1","served":true,"storage":true,"schema":{"openAPIV3Schema":{"type":"object"}}}]}}`

func dbStep(image string) platformv1.Step {
	return platformv1.Step{
		ID: "db",
		Pipeline: &platformv1.PipelineStep{
			Configure: &v1alpha1.PipelineSpec{
				Containers: []v1alpha1.Container{{Name: "provision", Image: image}},
			},
		},
	}
}

func v1Promise(steps ...platformv1.Step) *platformv1.Promise {
	return &platformv1.Promise{
		ObjectMeta: metav1.ObjectMeta{Name: "database"},
		Spec: platformv1.PromiseSpec{
			API:      &runtime.RawExtension{Raw: []byte(promiseCRD)},
			Resource: platformv1.ResourceSpec{Steps: steps},
		},
	}
}

func storedPromise(steps ...platformv1.Step) *v1alpha1.Promise {
	promise := &v1alpha1.Promise{}
	Expect(conversion.PromiseFromV1(v1Promise(steps...), promise)).To(Succeed())
	return promise
}

func request(name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "acme.org/v1",
		"kind":       "Database",
		"metadata":   map[string]any{"name": name, "namespace": "default", "uid": "request-uid"},
		"spec":       spec,
	}}
}

func jobNamed(name string) *batchv1.Job {
	return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
}
