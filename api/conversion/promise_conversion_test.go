package conversion_test

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/conversion"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	webhookconversion "sigs.k8s.io/controller-runtime/pkg/webhook/conversion"
	"sigs.k8s.io/yaml"
)

var _ = Describe("Promise conversion", func() {
	var converter webhookconversion.Converter

	BeforeEach(func() {
		converter = newConverter()
	})

	toV1 := func(promise *platformv1alpha1.Promise) (*platformv1.Promise, error) {
		promise = promise.DeepCopy()
		promise.TypeMeta = metav1.TypeMeta{APIVersion: platformv1alpha1.GroupVersion.String(), Kind: "Promise"}
		v1Promise := &platformv1.Promise{TypeMeta: metav1.TypeMeta{APIVersion: platformv1.SchemeGroupVersion.String(), Kind: "Promise"}}
		return v1Promise, converter.ConvertObject(context.Background(), promise, v1Promise)
	}

	toV1alpha1 := func(promise *platformv1.Promise) (*platformv1alpha1.Promise, error) {
		promise = promise.DeepCopy()
		promise.TypeMeta = metav1.TypeMeta{APIVersion: platformv1.SchemeGroupVersion.String(), Kind: "Promise"}
		stored := &platformv1alpha1.Promise{TypeMeta: metav1.TypeMeta{APIVersion: platformv1alpha1.GroupVersion.String(), Kind: "Promise"}}
		return stored, converter.ConvertObject(context.Background(), promise, stored)
	}

	It("converts a v1alpha1 Promise using every field to v1", func() {
		v1Promise, err := toV1(readExample[platformv1alpha1.Promise]("promise-v1alpha1.yaml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(v1Promise).To(Equal(readExample[platformv1.Promise]("promise-v1.yaml")))
	})

	It("stores a v1 Promise as v1alpha1, with the whole v1 spec kept in an annotation", func() {
		stored, err := toV1alpha1(readExample[platformv1.Promise]("promise-v1.yaml"))
		Expect(err).NotTo(HaveOccurred())

		Expect(stored.Annotations).To(HaveKeyWithValue(platformv1alpha1.V1SpecAnnotation, Not(BeEmpty())))
		delete(stored.Annotations, platformv1alpha1.V1SpecAnnotation)
		Expect(stored).To(Equal(readExample[platformv1alpha1.Promise]("promise-v1alpha1.yaml")))
	})

	DescribeTable("converts what v1 can't hold exactly to the closest v1",
		func(example string) {
			v1Promise, err := toV1(readExample[platformv1alpha1.Promise](example + "-v1alpha1.yaml"))
			Expect(err).NotTo(HaveOccurred())
			Expect(v1Promise).To(Equal(readExample[platformv1.Promise](example + "-v1.yaml")))
		},
		Entry("delete pipelines in the same order as configure: v1 deletes in reverse of needs", "delete-same-order"),
		Entry("one step's configure and delete pipelines with different labels: v1 keeps configure's", "step-metadata"),
		Entry("a top-level pipelineNamespace with a per-side override: v1 keeps where each side runs", "pipeline-namespace"),
	)

	It("orders pipelines with needs: each configure pipeline needs the one before, and each delete pipeline the one after", func() {
		v1Promise, err := toV1(readExample[platformv1alpha1.Promise]("delete-order-v1alpha1.yaml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(v1Promise).To(Equal(readExample[platformv1.Promise]("delete-order-v1.yaml")))

		stored, err := toV1alpha1(v1Promise)
		Expect(err).NotTo(HaveOccurred())
		Expect(stored.Spec).To(Equal(readExample[platformv1alpha1.Promise]("delete-order-v1alpha1.yaml").Spec))
	})

	It("stores the pipelines of a Promise written as v1 in an order that follows needs", func() {
		written := &platformv1.Promise{
			ObjectMeta: metav1.ObjectMeta{Name: "database"},
			Spec: platformv1.PromiseSpec{Resource: platformv1.StepsSpec{Steps: []platformv1.Step{
				{ID: "db", Needs: []string{"network"}, Pipeline: &platformv1.PipelineStep{Configure: pipelineSpec("db"), Delete: pipelineSpec("db-delete")}},
				{ID: "network", Pipeline: &platformv1.PipelineStep{Configure: pipelineSpec("network"), Delete: pipelineSpec("network-delete")}},
			}}},
		}

		stored, err := toV1alpha1(written)
		Expect(err).NotTo(HaveOccurred())

		Expect(pipelineNames(stored.Spec.Workflows.Resource.Configure)).To(Equal([]string{"network", "db"}))
		Expect(pipelineNames(stored.Spec.Workflows.Resource.Delete)).To(Equal([]string{"db", "network"}))
	})

	It("stores a Promise whose steps need each other in a loop, so the webhook can refuse it", func() {
		written := &platformv1.Promise{
			ObjectMeta: metav1.ObjectMeta{Name: "database"},
			Spec: platformv1.PromiseSpec{Resource: platformv1.StepsSpec{Steps: []platformv1.Step{
				{ID: "a", Needs: []string{"b"}, Pipeline: &platformv1.PipelineStep{Configure: pipelineSpec("a")}},
				{ID: "b", Needs: []string{"a", "missing"}, Pipeline: &platformv1.PipelineStep{Configure: pipelineSpec("b")}},
			}}},
		}

		stored, err := toV1alpha1(written)
		Expect(err).NotTo(HaveOccurred())
		Expect(pipelineNames(stored.Spec.Workflows.Resource.Configure)).To(Equal([]string{"a", "b"}))
	})

	It("refuses a v1 version rule v1alpha1 can't hold", func() {
		_, err := toV1alpha1(readExample[platformv1.Promise]("version-range-v1.yaml"))
		Expect(err).To(MatchError(ContainSubstring("requiredPromises[0] (postgres)")))
	})

	Describe("a Promise written as v1", func() {
		// v1alpha1 lists every configure pipeline before any delete-only one, so read
		// back from the v1alpha1 fields these steps would come back in another order.
		var written *platformv1.Promise

		BeforeEach(func() {
			written = &platformv1.Promise{
				ObjectMeta: metav1.ObjectMeta{Name: "database"},
				Spec: platformv1.PromiseSpec{Resource: platformv1.StepsSpec{Steps: []platformv1.Step{
					{ID: "cleanup", Pipeline: &platformv1.PipelineStep{Delete: pipelineSpec("cleanup")}},
					{ID: "provision", Pipeline: &platformv1.PipelineStep{Configure: pipelineSpec("provision")}},
				}}},
			}
		})

		It("reads back as written", func() {
			stored, err := toV1alpha1(written)
			Expect(err).NotTo(HaveOccurred())
			readBack, err := toV1(stored)
			Expect(err).NotTo(HaveOccurred())

			Expect(readBack.Annotations).NotTo(HaveKey(platformv1alpha1.V1SpecAnnotation))
			Expect(readBack.Spec).To(Equal(written.Spec))
		})

		It("reads back from the v1alpha1 fields when the annotation can't be read", func() {
			stored, err := toV1alpha1(written)
			Expect(err).NotTo(HaveOccurred())
			stored.Annotations[platformv1alpha1.V1SpecAnnotation] = "edited by hand"
			readBack, err := toV1(stored)
			Expect(err).NotTo(HaveOccurred())

			Expect(readBack.Annotations).NotTo(HaveKey(platformv1alpha1.V1SpecAnnotation))
			Expect(readBack.Spec.Resource.Steps).To(Equal([]platformv1.Step{written.Spec.Resource.Steps[1], written.Spec.Resource.Steps[0]}))
		})

		It("gives back its v1 spec from V1SpecFromAnnotation", func() {
			stored, err := toV1alpha1(written)
			Expect(err).NotTo(HaveOccurred())

			spec, err := conversion.V1SpecFromAnnotation(stored)
			Expect(err).NotTo(HaveOccurred())
			Expect(spec).To(Equal(written.Spec))

			_, err = conversion.V1SpecFromAnnotation(&platformv1alpha1.Promise{})
			Expect(err).To(MatchError(ContainSubstring(platformv1alpha1.V1SpecAnnotation)))
		})
	})

	It("gives back the v1alpha1 Promise after a round trip through v1", func() {
		original := readExample[platformv1alpha1.Promise]("promise-v1alpha1.yaml")
		v1Promise, err := toV1(original)
		Expect(err).NotTo(HaveOccurred())
		roundTripped, err := toV1alpha1(v1Promise)
		Expect(err).NotTo(HaveOccurred())

		delete(roundTripped.Annotations, platformv1alpha1.V1SpecAnnotation)
		Expect(roundTripped).To(Equal(original))
	})

	It("gives back the v1 Promise after a round trip through v1alpha1, read from the v1alpha1 fields", func() {
		original := readExample[platformv1.Promise]("promise-v1.yaml")
		stored, err := toV1alpha1(original)
		Expect(err).NotTo(HaveOccurred())
		// Without the annotation, v1 is worked out from the v1alpha1 fields alone.
		delete(stored.Annotations, platformv1alpha1.V1SpecAnnotation)
		roundTripped, err := toV1(stored)
		Expect(err).NotTo(HaveOccurred())

		Expect(roundTripped).To(Equal(original))
	})
})

var _ = Describe("NewPromiseConverter", func() {
	It("converts Promises both ways through v1, as the conversion webhook does", func() {
		converter := newConverter()

		v1Promise := &platformv1.Promise{
			TypeMeta:   metav1.TypeMeta{APIVersion: platformv1.SchemeGroupVersion.String(), Kind: "Promise"},
			ObjectMeta: metav1.ObjectMeta{Name: "postgres"},
			Spec: platformv1.PromiseSpec{Resource: platformv1.StepsSpec{Steps: []platformv1.Step{{
				ID:       "db",
				Pipeline: &platformv1.PipelineStep{Configure: pipelineSpec("provision")},
			}}}},
		}
		stored := &platformv1alpha1.Promise{TypeMeta: metav1.TypeMeta{APIVersion: platformv1alpha1.GroupVersion.String(), Kind: "Promise"}}
		Expect(converter.ConvertObject(context.Background(), v1Promise, stored)).To(Succeed())
		Expect(stored.Spec.Workflows.Resource.Configure).To(HaveLen(1))

		readBack := &platformv1.Promise{TypeMeta: metav1.TypeMeta{APIVersion: platformv1.SchemeGroupVersion.String(), Kind: "Promise"}}
		Expect(converter.ConvertObject(context.Background(), stored, readBack)).To(Succeed())
		Expect(readBack.Spec).To(Equal(v1Promise.Spec))
	})
})

func newConverter() webhookconversion.Converter {
	GinkgoHelper()
	scheme := runtime.NewScheme()
	Expect(platformv1alpha1.AddToScheme(scheme)).To(Succeed())
	Expect(platformv1.AddToScheme(scheme)).To(Succeed())
	converter, err := conversion.NewPromiseConverter()(scheme)
	Expect(err).NotTo(HaveOccurred())
	return converter
}

func readExample[T any](name string) *T {
	GinkgoHelper()
	content, err := os.ReadFile(filepath.Join("testdata", name))
	Expect(err).NotTo(HaveOccurred())
	object := new(T)
	Expect(yaml.UnmarshalStrict(content, object)).To(Succeed())
	return object
}

func pipelineSpec(containerName string) *platformv1alpha1.PipelineSpec {
	return &platformv1alpha1.PipelineSpec{Containers: []platformv1alpha1.Container{{Name: containerName, Image: "ghcr.io/acme/" + containerName + ":1.0"}}}
}

func pipelineNames(pipelines []unstructured.Unstructured) []string {
	var names []string
	for _, pipeline := range pipelines {
		names = append(names, pipeline.GetName())
	}
	return names
}
