package v1_test

import (
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	platformv1 "github.com/syntasso/kratix/api/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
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
		Expect(step.Pipeline.Configure.Containers).To(ConsistOf(platformv1.Container{
			Name:  "provision",
			Image: "ghcr.io/acme/pg-provision:1.4",
		}))
	})

	It("ships v1 in the Promise CRD without serving it, and keeps storing v1alpha1", func() {
		crdYAML, err := os.ReadFile("../../config/crd/bases/platform.kratix.io_promises.yaml")
		Expect(err).NotTo(HaveOccurred())

		var crd apiextensionsv1.CustomResourceDefinition
		Expect(yaml.Unmarshal(crdYAML, &crd)).To(Succeed())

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
})
