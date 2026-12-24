package steps_test

import (
	"context"
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/conversion"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

const promiseCRD = `{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition",` +
	`"metadata":{"name":"databases.acme.org"},` +
	`"spec":{"group":"acme.org","scope":"Namespaced","names":{"kind":"Database","plural":"databases","singular":"database"},` +
	`"versions":[{"name":"v1","served":true,"storage":true,"schema":{"openAPIV3Schema":{"type":"object",` +
	`"properties":{"spec":{"type":"object","properties":{"colour":{"type":"string"},"size":{"type":"integer"}}}}}}}]}}`

func dbStep(image string) platformv1.Step {
	return platformv1.Step{
		ID: "db",
		Pipeline: &platformv1.PipelineStep{
			Configure: &platformv1alpha1.PipelineSpec{
				Containers: []platformv1alpha1.Container{{Name: "provision", Image: image}},
			},
		},
	}
}

func pipelineStepNamed(id string, needs ...string) platformv1.Step {
	step := dbStep("acme/" + id + ":1.0")
	step.ID = id
	step.Needs = needs
	return step
}

func stepWithDeletePipeline(id string) platformv1.Step {
	step := pipelineStepNamed(id)
	step.Pipeline.Delete = step.Pipeline.Configure
	return step
}

func stepWithDeletePipelineNeeding(id string, needs ...string) platformv1.Step {
	step := stepWithDeletePipeline(id)
	step.Needs = needs
	return step
}

func v1Promise(steps ...platformv1.Step) *platformv1.Promise {
	return &platformv1.Promise{
		ObjectMeta: metav1.ObjectMeta{Name: "database"},
		Spec: platformv1.PromiseSpec{
			API:      &runtime.RawExtension{Raw: []byte(promiseCRD)},
			Resource: platformv1.StepsSpec{Steps: steps},
		},
	}
}

func storedPromise(steps ...platformv1.Step) *platformv1alpha1.Promise {
	promise := &platformv1alpha1.Promise{}
	Expect(convertPromiseFromV1(v1Promise(steps...), promise)).To(Succeed())
	return promise
}

func storedPromiseWithPromiseSteps(steps ...platformv1.Step) *platformv1alpha1.Promise {
	v1 := v1Promise()
	v1.Spec.Promise.Steps = steps
	promise := &platformv1alpha1.Promise{}
	Expect(convertPromiseFromV1(v1, promise)).To(Succeed())
	promise.SetUID("promise-uid")
	return promise
}

func manifestsStep() platformv1.Step {
	return platformv1.Step{ID: "dependencies", Manifests: []runtime.RawExtension{{
		Raw: []byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"databases"}}`),
	}}}
}

func promiseObject(promise *platformv1alpha1.Promise) *unstructured.Unstructured {
	obj, err := promise.ToUnstructured()
	Expect(err).NotTo(HaveOccurred())
	return obj
}

func convertPromiseFromV1(src *platformv1.Promise, dst *platformv1alpha1.Promise) error {
	promiseScheme := runtime.NewScheme()
	if err := platformv1alpha1.AddToScheme(promiseScheme); err != nil {
		return err
	}
	if err := platformv1.AddToScheme(promiseScheme); err != nil {
		return err
	}
	converter, err := conversion.NewPromiseConverter()(promiseScheme)
	if err != nil {
		return err
	}
	src = src.DeepCopy()
	src.TypeMeta = metav1.TypeMeta{APIVersion: platformv1.SchemeGroupVersion.String(), Kind: "Promise"}
	dst.TypeMeta = metav1.TypeMeta{APIVersion: platformv1alpha1.GroupVersion.String(), Kind: "Promise"}
	return converter.ConvertObject(context.Background(), src, dst)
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

func setStepStatus(obj *unstructured.Unstructured, stepStatuses []platformv1alpha1.StepStatus) {
	GinkgoHelper()
	raw, err := json.Marshal(stepStatuses)
	Expect(err).NotTo(HaveOccurred())
	var entries []any
	Expect(json.Unmarshal(raw, &entries)).To(Succeed())
	Expect(unstructured.SetNestedSlice(obj.Object, entries, "status", "kratix", "steps")).To(Succeed())
}
