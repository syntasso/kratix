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

		graph, err := steps.Build(promise, "v1.2.0", platformv1alpha1.WorkflowTypeResource)

		Expect(err).NotTo(HaveOccurred())
		Expect(graph.Promise).To(BeIdenticalTo(promise))
		Expect(graph.PromiseVersion).To(Equal("v1.2.0"))
		Expect(graph.WorkflowType).To(Equal(platformv1alpha1.WorkflowTypeResource))
		Expect(graph.Steps).To(HaveLen(1))
		Expect(graph.Steps[0].ID).To(Equal("db"))
		Expect(graph.Steps[0].Pipeline.Configure.Containers[0].Image).To(Equal("acme/provision:1.0"))
	})

	It("reads the Promise's own steps from the Promise's v1 spec", func() {
		promise := storedPromiseWithPromiseSteps(dbStep("acme/setup:1.0"))

		graph, err := steps.Build(promise, "", platformv1alpha1.WorkflowTypePromise)

		Expect(err).NotTo(HaveOccurred())
		Expect(graph.WorkflowType).To(Equal(platformv1alpha1.WorkflowTypePromise))
		Expect(graph.Steps).To(HaveLen(1))
		Expect(graph.Steps[0].Pipeline.Configure.Containers[0].Image).To(Equal("acme/setup:1.0"))
	})

	It("leaves out the Promise's manifests step, as it is scheduled as the Promise's dependencies", func() {
		promise := storedPromiseWithPromiseSteps(manifestsStep(), dbStep("acme/setup:1.0"))

		graph, err := steps.Build(promise, "", platformv1alpha1.WorkflowTypePromise)

		Expect(err).NotTo(HaveOccurred())
		Expect(graph.Steps).To(ConsistOf(HaveField("ID", "db")))
	})

	It("keeps a pipeline step that only has a delete pipeline", func() {
		promise := storedPromise(platformv1.Step{ID: "db", Pipeline: &platformv1.PipelineStep{
			Delete: dbStep("acme/teardown:1.0").Pipeline.Configure,
		}})

		graph, err := steps.Build(promise, "v1.2.0", platformv1alpha1.WorkflowTypeResource)

		Expect(err).NotTo(HaveOccurred())
		Expect(graph.Steps).To(ConsistOf(HaveField("ID", "db")))
	})

	DescribeTable("errors when the Promise can't run as steps",
		func(promise *platformv1alpha1.Promise, workflowType platformv1alpha1.Type, message string) {
			_, err := steps.Build(promise, "v1.2.0", workflowType)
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
		Entry("more than one request step",
			storedPromise(dbStep("a"), platformv1.Step{ID: "cache", Pipeline: dbStep("b").Pipeline}),
			platformv1alpha1.WorkflowTypeResource, "one step"),
		Entry("more than one Promise pipeline step",
			storedPromiseWithPromiseSteps(dbStep("a"), platformv1.Step{ID: "cache", Pipeline: dbStep("b").Pipeline}),
			platformv1alpha1.WorkflowTypePromise, "one step"),
	)
})
