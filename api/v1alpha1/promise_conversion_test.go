package v1alpha1_test

import (
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

var _ = Describe("Promise conversion", func() {
	var promiseAPI *runtime.RawExtension

	BeforeEach(func() {
		promiseAPI = &runtime.RawExtension{Raw: []byte(`{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"name":"postgreses.acme.org"}}`)}
	})

	v1PromiseWithOnePipelineStep := func() *platformv1.Promise {
		return &platformv1.Promise{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "postgres",
				Labels:      map[string]string{"team": "platform"},
				Annotations: map[string]string{"owner": "team-platform"},
			},
			Spec: platformv1.PromiseSpec{
				API: promiseAPI,
				Resource: platformv1.ResourceSpec{
					Steps: []platformv1.Step{{
						ID: "db",
						Pipeline: &platformv1.PipelineStep{
							Configure: &platformv1.PipelineSpec{
								Containers: []platformv1.Container{{Name: "provision", Image: "ghcr.io/acme/pg-provision:1.4"}},
							},
						},
					}},
				},
			},
		}
	}

	Describe("from v1 to v1alpha1", func() {
		It("turns each resource configure step into a configure pipeline named after the step", func() {
			v1alpha1Promise := &platformv1alpha1.Promise{}
			Expect(v1alpha1Promise.ConvertFrom(v1PromiseWithOnePipelineStep())).To(Succeed())

			Expect(v1alpha1Promise.Name).To(Equal("postgres"))
			Expect(v1alpha1Promise.Labels).To(Equal(map[string]string{"team": "platform"}))
			Expect(v1alpha1Promise.Annotations).To(HaveKeyWithValue("owner", "team-platform"))
			Expect(v1alpha1Promise.Spec.API).To(Equal(promiseAPI))

			pipelines, err := platformv1alpha1.PipelinesFromUnstructured(v1alpha1Promise.Spec.Workflows.Resource.Configure, logr.Discard())
			Expect(err).NotTo(HaveOccurred())
			Expect(pipelines).To(HaveLen(1))
			Expect(pipelines[0].Name).To(Equal("db"))
			Expect(pipelines[0].Spec.Containers).To(ConsistOf(platformv1alpha1.Container{
				Name:  "provision",
				Image: "ghcr.io/acme/pg-provision:1.4",
			}))
		})

		It("keeps the whole v1 spec in an annotation", func() {
			v1alpha1Promise := &platformv1alpha1.Promise{}
			Expect(v1alpha1Promise.ConvertFrom(v1PromiseWithOnePipelineStep())).To(Succeed())

			Expect(v1alpha1Promise.Annotations).To(HaveKeyWithValue(platformv1alpha1.V1SpecAnnotation, Not(BeEmpty())))
		})
	})

	Describe("V1SpecFromAnnotation", func() {
		It("gives back the v1 spec kept in the annotation", func() {
			original := v1PromiseWithOnePipelineStep()
			v1alpha1Promise := &platformv1alpha1.Promise{}
			Expect(v1alpha1Promise.ConvertFrom(original)).To(Succeed())

			spec, err := v1alpha1Promise.V1SpecFromAnnotation()
			Expect(err).NotTo(HaveOccurred())
			Expect(spec).To(Equal(original.Spec))
		})

		It("errors when the Promise has no annotation", func() {
			_, err := (&platformv1alpha1.Promise{}).V1SpecFromAnnotation()
			Expect(err).To(MatchError(ContainSubstring(platformv1alpha1.V1SpecAnnotation)))
		})
	})

	Describe("from v1alpha1 to v1", func() {
		It("gives back the v1 Promise it was converted from, without the annotation", func() {
			original := v1PromiseWithOnePipelineStep()
			v1alpha1Promise := &platformv1alpha1.Promise{}
			Expect(v1alpha1Promise.ConvertFrom(original)).To(Succeed())

			roundTripped := &platformv1.Promise{}
			Expect(v1alpha1Promise.ConvertTo(roundTripped)).To(Succeed())

			Expect(roundTripped.ObjectMeta).To(Equal(original.ObjectMeta))
			Expect(roundTripped.Spec).To(Equal(original.Spec))
		})

		It("shows the configure pipelines of a v1alpha1 Promise as steps", func() {
			pipeline := unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "platform.kratix.io/v1alpha1",
				"kind":       "Pipeline",
				"metadata":   map[string]any{"name": "instance-configure"},
				"spec": map[string]any{"containers": []any{
					map[string]any{"name": "create-deployment", "image": "ghcr.io/syntasso/kratix-pipeline-utility:v0.0.1"},
				}},
			}}
			v1alpha1Promise := &platformv1alpha1.Promise{
				ObjectMeta: metav1.ObjectMeta{Name: "app"},
				Spec: platformv1alpha1.PromiseSpec{
					API: promiseAPI,
					Workflows: platformv1alpha1.Workflows{
						Resource: platformv1alpha1.WorkflowTriggers{Configure: []unstructured.Unstructured{pipeline}},
					},
				},
			}

			v1Promise := &platformv1.Promise{}
			Expect(v1alpha1Promise.ConvertTo(v1Promise)).To(Succeed())

			Expect(v1Promise.Name).To(Equal("app"))
			Expect(v1Promise.Spec.API).To(Equal(promiseAPI))
			Expect(v1Promise.Spec.Resource.Steps).To(ConsistOf(platformv1.Step{
				ID: "instance-configure",
				Pipeline: &platformv1.PipelineStep{
					Configure: &platformv1.PipelineSpec{
						Containers: []platformv1.Container{{Name: "create-deployment", Image: "ghcr.io/syntasso/kratix-pipeline-utility:v0.0.1"}},
					},
				},
			}))
		})

		It("falls back to the v1alpha1 fields when the annotation can't be read", func() {
			v1alpha1Promise := &platformv1alpha1.Promise{}
			Expect(v1alpha1Promise.ConvertFrom(v1PromiseWithOnePipelineStep())).To(Succeed())
			v1alpha1Promise.Annotations[platformv1alpha1.V1SpecAnnotation] = "edited by hand"

			v1Promise := &platformv1.Promise{}
			Expect(v1alpha1Promise.ConvertTo(v1Promise)).To(Succeed())

			Expect(v1Promise.Annotations).NotTo(HaveKey(platformv1alpha1.V1SpecAnnotation))
			Expect(v1Promise.Spec).To(Equal(v1PromiseWithOnePipelineStep().Spec))
		})
	})
})
