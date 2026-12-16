package v1_test

import (
	"context"
	"encoding/json"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

const promiseWithOnePipelineStep = `
apiVersion: platform.kratix.io/v1
kind: Promise
metadata:
  name: postgres
spec:
  api:
    apiVersion: apiextensions.k8s.io/v1
    kind: CustomResourceDefinition
    metadata:
      name: postgreses.acme.org
  resource:
    steps:
      - id: db
        pipeline:
          configure:
            containers:
              - name: provision
                image: ghcr.io/acme/pg-provision:1.4
`

var _ = Describe("Promise", func() {
	It("decodes a Promise with one resource configure pipeline step", func() {
		var promise platformv1.Promise
		Expect(yaml.UnmarshalStrict([]byte(promiseWithOnePipelineStep), &promise)).To(Succeed())

		Expect(promise.Spec.API.Raw).To(ContainSubstring("postgreses.acme.org"))
		Expect(promise.Spec.Resource.Steps).To(HaveLen(1))

		step := promise.Spec.Resource.Steps[0]
		Expect(step.ID).To(Equal("db"))
		Expect(step.Pipeline.Configure.Containers).To(ConsistOf(platformv1alpha1.Container{
			Name:  "provision",
			Image: "ghcr.io/acme/pg-provision:1.4",
		}))
	})

	It("ships v1 in the Promise CRD without serving it, and keeps storing v1alpha1", func() {
		crd := promiseCRD()

		versions := map[string]apiextensionsv1.CustomResourceDefinitionVersion{}
		for _, version := range crd.Spec.Versions {
			versions[version.Name] = version
		}
		Expect(versions).To(HaveLen(2))
		Expect(versions["v1alpha1"].Served).To(BeTrue())
		Expect(versions["v1alpha1"].Storage).To(BeTrue())
		Expect(versions["v1"].Served).To(BeFalse())
		Expect(versions["v1"].Storage).To(BeFalse())
	})

	It("keeps the Promise CRD small enough for kubectl apply's last-applied annotation", func() {
		crd := promiseCRD()
		crdJSON, err := json.Marshal(crd)
		Expect(err).NotTo(HaveOccurred())

		// kubectl apply stores the whole object in an annotation, and all annotations together must fit in 256 KiB.
		Expect(len(crdJSON)).To(BeNumerically("<", 128*1024))
	})

	It("accepts the pipeline fields the CRD leaves unchecked", func() {
		var promise unstructured.Unstructured
		Expect(yaml.Unmarshal([]byte(promiseWithOnePipelineStep), &promise.Object)).To(Succeed())
		promise.SetGenerateName("postgres-")
		promise.SetName("")
		configure := map[string]any{
			"containers": []any{map[string]any{
				"name": "provision", "image": "ghcr.io/acme/pg-provision:1.4",
				"env":             []any{map[string]any{"name": "REGION", "value": "eu"}},
				"volumeMounts":    []any{map[string]any{"name": "cache", "mountPath": "/cache"}},
				"securityContext": map[string]any{"runAsNonRoot": true},
				"resources":       map[string]any{"limits": map[string]any{"cpu": "100m"}},
			}},
			"volumes":     []any{map[string]any{"name": "cache", "emptyDir": map[string]any{}}},
			"tolerations": []any{map[string]any{"key": "pipelines", "operator": "Exists"}},
		}
		steps, _, _ := unstructured.NestedSlice(promise.Object, "spec", "resource", "steps")
		steps[0].(map[string]any)["pipeline"] = map[string]any{"configure": configure}
		Expect(unstructured.SetNestedSlice(promise.Object, steps, "spec", "resource", "steps")).To(Succeed())

		Expect(k8sClient.Create(context.Background(), &promise, client.DryRunAll, client.FieldValidation("Strict"))).To(Succeed())
	})

	Describe("step id", func() {
		DescribeTable("is accepted when it can name Kubernetes objects",
			func(id string) {
				Expect(createPromiseWithStepID(id)).To(Succeed())
			},
			Entry("lowercase letters", "db"),
			Entry("letters, digits and dashes", "create-db-2"),
			Entry("63 characters", strings.Repeat("a", 63)),
		)

		DescribeTable("is refused when it cannot name Kubernetes objects",
			func(id string) {
				err := createPromiseWithStepID(id)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("spec.resource.steps[0].id"))
			},
			Entry("empty", ""),
			Entry("capital letters", "CreateDB"),
			Entry("underscore", "create_db"),
			Entry("dot", "create.db"),
			Entry("starts with a dash", "-db"),
			Entry("ends with a dash", "db-"),
			Entry("64 characters", strings.Repeat("a", 64)),
		)
	})
})

func createPromiseWithStepID(id string) error {
	var promise unstructured.Unstructured
	Expect(yaml.Unmarshal([]byte(promiseWithOnePipelineStep), &promise.Object)).To(Succeed())
	promise.SetGenerateName("postgres-")
	promise.SetName("")
	steps, _, _ := unstructured.NestedSlice(promise.Object, "spec", "resource", "steps")
	steps[0].(map[string]any)["id"] = id
	Expect(unstructured.SetNestedSlice(promise.Object, steps, "spec", "resource", "steps")).To(Succeed())

	return k8sClient.Create(context.Background(), &promise, client.DryRunAll)
}
