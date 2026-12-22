package steps_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/steps"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("Build", func() {
	It("reads the request steps from the Promise's v1 spec", func() {
		promise := storedPromise(dbStep("acme/provision:1.0"))

		resourceOrPromiseSteps, err := steps.ReadResourceOrPromiseSteps(promise, "v1.2.0", platformv1alpha1.WorkflowTypeResource)

		Expect(err).NotTo(HaveOccurred())
		Expect(resourceOrPromiseSteps.Promise).To(BeIdenticalTo(promise))
		Expect(resourceOrPromiseSteps.PromiseVersion).To(Equal("v1.2.0"))
		Expect(resourceOrPromiseSteps.WorkflowType).To(Equal(platformv1alpha1.WorkflowTypeResource))
		Expect(resourceOrPromiseSteps.StepsInTraversalOrder).To(HaveLen(1))
		Expect(resourceOrPromiseSteps.StepsInTraversalOrder[0].ID).To(Equal("db"))
		Expect(resourceOrPromiseSteps.StepsInTraversalOrder[0].Pipeline.Configure.Containers[0].Image).To(Equal("acme/provision:1.0"))
	})

	It("reads the Promise's own steps from the Promise's v1 spec", func() {
		promise := storedPromiseWithPromiseSteps(dbStep("acme/setup:1.0"))

		resourceOrPromiseSteps, err := steps.ReadResourceOrPromiseSteps(promise, "", platformv1alpha1.WorkflowTypePromise)

		Expect(err).NotTo(HaveOccurred())
		Expect(resourceOrPromiseSteps.WorkflowType).To(Equal(platformv1alpha1.WorkflowTypePromise))
		Expect(resourceOrPromiseSteps.StepsInTraversalOrder).To(HaveLen(1))
		Expect(resourceOrPromiseSteps.StepsInTraversalOrder[0].Pipeline.Configure.Containers[0].Image).To(Equal("acme/setup:1.0"))
	})

	It("reads a manifests step alongside a pipeline step, on either side", func() {
		for _, workflowType := range []platformv1alpha1.Type{platformv1alpha1.WorkflowTypePromise, platformv1alpha1.WorkflowTypeResource} {
			promise := storedPromise(manifestsStep(), dbStep("acme/provision:1.0"))
			if workflowType == platformv1alpha1.WorkflowTypePromise {
				promise = storedPromiseWithPromiseSteps(manifestsStep(), dbStep("acme/setup:1.0"))
			}

			resourceOrPromiseSteps, err := steps.ReadResourceOrPromiseSteps(promise, "", workflowType)

			Expect(err).NotTo(HaveOccurred())
			Expect(resourceOrPromiseSteps.StepsInTraversalOrder).To(ConsistOf(
				SatisfyAll(HaveField("ID", "dependencies"), HaveField("Pipeline", BeNil()), HaveField("Manifests", HaveLen(1))),
				SatisfyAll(HaveField("ID", "db"), HaveField("Pipeline", Not(BeNil()))),
			))
		}
	})

	It("keeps a pipeline step that only has a delete pipeline", func() {
		promise := storedPromise(platformv1.Step{ID: "db", Pipeline: &platformv1.PipelineStep{
			Delete: dbStep("acme/teardown:1.0").Pipeline.Configure,
		}})

		resourceOrPromiseSteps, err := steps.ReadResourceOrPromiseSteps(promise, "v1.2.0", platformv1alpha1.WorkflowTypeResource)

		Expect(err).NotTo(HaveOccurred())
		Expect(resourceOrPromiseSteps.StepsInTraversalOrder).To(ConsistOf(HaveField("ID", "db")))
	})

	It("reads each step's needs, and lists the steps in the order they run", func() {
		promise := storedPromise(pipelineStepNamed("db", "network"), pipelineStepNamed("network"))

		resourceOrPromiseSteps, err := steps.ReadResourceOrPromiseSteps(promise, "v1.2.0", platformv1alpha1.WorkflowTypeResource)

		Expect(err).NotTo(HaveOccurred())
		Expect(resourceOrPromiseSteps.StepsInTraversalOrder).To(HaveExactElements(
			SatisfyAll(HaveField("ID", "network"), HaveField("Needs", BeEmpty())),
			SatisfyAll(HaveField("ID", "db"), HaveField("Needs", ConsistOf("network"))),
		))
	})

	It("reads more than one pipeline step and more than one manifests step", func() {
		promise := storedPromise(
			pipelineStepNamed("network"), pipelineStepNamed("db"),
			manifestsStep(), platformv1.Step{ID: "more", Manifests: manifestsStep().Manifests},
		)

		resourceOrPromiseSteps, err := steps.ReadResourceOrPromiseSteps(promise, "v1.2.0", platformv1alpha1.WorkflowTypeResource)

		Expect(err).NotTo(HaveOccurred())
		Expect(resourceOrPromiseSteps.StepsInTraversalOrder).To(HaveLen(4))
	})

	DescribeTable("errors when the Promise can't run as steps",
		func(promise *platformv1alpha1.Promise, workflowType platformv1alpha1.Type, message string) {
			_, err := steps.ReadResourceOrPromiseSteps(promise, "v1.2.0", workflowType)
			Expect(err).To(MatchError(ContainSubstring(message)))
		},
		Entry("no v1 spec annotation",
			&platformv1alpha1.Promise{ObjectMeta: metav1.ObjectMeta{Name: "database"}},
			platformv1alpha1.WorkflowTypeResource, "kratix.io/v1-spec"),
		Entry("annotation can't be decoded",
			&platformv1alpha1.Promise{ObjectMeta: metav1.ObjectMeta{
				Name: "database", Annotations: map[string]string{platformv1alpha1.V1SpecAnnotation: "not-gzip"},
			}}, platformv1alpha1.WorkflowTypeResource, "kratix.io/v1-spec"),
		Entry("request step is not a pipeline step",
			storedPromise(platformv1.Step{ID: "db"}), platformv1alpha1.WorkflowTypeResource, `step "db"`),
		Entry("pipeline step has neither configure nor delete",
			storedPromise(platformv1.Step{ID: "db", Pipeline: &platformv1.PipelineStep{}}),
			platformv1alpha1.WorkflowTypeResource, `step "db"`),
		Entry("more than one request step with a delete pipeline",
			storedPromise(stepWithDeletePipeline("db"), stepWithDeletePipeline("cache")),
			platformv1alpha1.WorkflowTypeResource, "at most one step with a delete pipeline"),
		Entry("more than one Promise step with a delete pipeline",
			storedPromiseWithPromiseSteps(stepWithDeletePipeline("db"), stepWithDeletePipeline("cache")),
			platformv1alpha1.WorkflowTypePromise, "at most one step with a delete pipeline"),
		Entry("steps that need each other in a loop",
			storedPromise(pipelineStepNamed("db", "network"), pipelineStepNamed("network", "db")),
			platformv1alpha1.WorkflowTypeResource, "steps need each other in a loop"),
		Entry("step with both a pipeline and manifests",
			storedPromise(platformv1.Step{ID: "db", Pipeline: dbStep("a").Pipeline, Manifests: manifestsStep().Manifests}),
			platformv1alpha1.WorkflowTypeResource, `step "db" has both`),
	)
})
