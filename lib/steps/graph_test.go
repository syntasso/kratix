package steps_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	platformv1 "github.com/syntasso/kratix/api/v1"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/steps"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("Build", func() {
	It("reads the steps from the Promise's v1 spec", func() {
		promise := storedPromise(dbStep("acme/provision:1.0"))

		graph, err := steps.Build(promise, "v1.2.0")

		Expect(err).NotTo(HaveOccurred())
		Expect(graph.Promise).To(BeIdenticalTo(promise))
		Expect(graph.PromiseVersion).To(Equal("v1.2.0"))
		Expect(graph.Steps).To(HaveLen(1))
		Expect(graph.Steps[0].ID).To(Equal("db"))
		Expect(graph.Steps[0].Pipeline.Configure.Containers[0].Image).To(Equal("acme/provision:1.0"))
	})

	DescribeTable("errors when the Promise can't run as steps",
		func(promise *v1alpha1.Promise, message string) {
			_, err := steps.Build(promise, "v1.2.0")
			Expect(err).To(MatchError(ContainSubstring(message)))
		},
		Entry("no v1 spec annotation",
			&v1alpha1.Promise{ObjectMeta: metav1.ObjectMeta{Name: "database"}}, "kratix.io/v1-spec"),
		Entry("annotation can't be decoded",
			&v1alpha1.Promise{ObjectMeta: metav1.ObjectMeta{
				Name: "database", Annotations: map[string]string{v1alpha1.V1SpecAnnotation: "not-gzip"},
			}}, "kratix.io/v1-spec"),
		Entry("step is not a pipeline step",
			storedPromise(platformv1.Step{ID: "db"}), `step "db"`),
		Entry("pipeline step has no configure",
			storedPromise(platformv1.Step{ID: "db", Pipeline: &platformv1.PipelineStep{}}), `step "db"`),
		Entry("more than one step",
			storedPromise(dbStep("a"), platformv1.Step{ID: "cache", Pipeline: dbStep("b").Pipeline}), "one step"),
	)
})
