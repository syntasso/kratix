package steps_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/steps"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Decide", func() {
	var graph steps.Graph

	BeforeEach(func() {
		var err error
		graph, err = steps.Build(storedPromise(dbStep("acme/provision:1.0")), "v1.2.0")
		Expect(err).NotTo(HaveOccurred())
	})

	decide := func(g steps.Graph, rr *unstructured.Unstructured, jobs ...batchv1.Job) []client.Object {
		decision, err := steps.Decide(g, rr, steps.Seen{Jobs: jobs}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		return decision.Objects
	}

	jobOf := func(objects []client.Object) *batchv1.Job {
		Expect(objects).NotTo(BeEmpty())
		job, ok := objects[len(objects)-1].(*batchv1.Job)
		Expect(ok).To(BeTrue(), "the last object should be the Job")
		return job
	}

	jobNameFor := func(g steps.Graph, rr *unstructured.Unstructured) string {
		return jobOf(decide(g, rr)).Name
	}

	Describe("when no Job of the step has been seen", func() {
		It("creates the step's shared objects and then its Job", func() {
			rr := request("my-db", map[string]any{"size": "small"})
			objects := decide(graph, rr)

			job := jobOf(objects)
			Expect(job.Name).To(MatchRegexp(`^my-db-db-[0-9a-f]{10}$`))
			Expect(job.Namespace).To(Equal("default"))
			Expect(job.Labels).To(HaveKeyWithValue(steps.StepLabel, "db"))
			Expect(job.Labels).To(HaveKeyWithValue(v1alpha1.PromiseNameLabel, "database"))
			Expect(job.Labels).To(HaveKeyWithValue(v1alpha1.ResourceNameLabel, "my-db"))
			Expect(job.OwnerReferences).To(ContainElement(HaveField("UID", BeEquivalentTo("request-uid"))))

			var initImages []string
			for _, c := range job.Spec.Template.Spec.InitContainers {
				initImages = append(initImages, c.Image)
			}
			Expect(initImages).To(ContainElement("acme/provision:1.0"))
			Expect(job.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{Name: "IS_LAST_PIPELINE", Value: "true"}))

			shared := objects[:len(objects)-1]
			Expect(shared).To(ContainElement(BeAssignableToTypeOf(&corev1.ServiceAccount{})))
			Expect(shared).To(ContainElement(BeAssignableToTypeOf(&corev1.ConfigMap{})))
			for _, obj := range shared {
				Expect(obj).NotTo(BeAssignableToTypeOf(&batchv1.Job{}))
			}
		})
	})

	DescribeTable("what to create for the step, given the Jobs seen",
		func(seenSpec map[string]any, createsJob bool) {
			var seen []batchv1.Job
			if seenSpec != nil {
				seen = append(seen, *jobOf(decide(graph, request("my-db", seenSpec))))
			}

			objects := decide(graph, request("my-db", map[string]any{"size": "large"}), seen...)

			if !createsJob {
				Expect(objects).To(BeEmpty())
				return
			}
			Expect(len(objects)).To(BeNumerically(">", 1))
			Expect(jobOf(objects).Name).To(MatchRegexp(`^my-db-db-[0-9a-f]{10}$`))
			for _, older := range seen {
				Expect(jobOf(objects).Name).NotTo(Equal(older.Name))
			}
		},
		Entry("no Jobs: shared objects and the Job", nil, true),
		Entry("the Job for this input: nothing", map[string]any{"size": "large"}, false),
		Entry("only an older Job of the step: the new Job, older one kept", map[string]any{"size": "small"}, true),
	)

	Describe("Job name", func() {
		It("is the same for the same request spec and step", func() {
			Expect(jobNameFor(graph, request("my-db", map[string]any{"size": "small"}))).
				To(Equal(jobNameFor(graph, request("my-db", map[string]any{"size": "small"}))))
		})

		It("changes when the request spec changes", func() {
			Expect(jobNameFor(graph, request("my-db", map[string]any{"size": "small"}))).
				NotTo(Equal(jobNameFor(graph, request("my-db", map[string]any{"size": "large"}))))
		})

		It("changes when the step changes", func() {
			changed, err := steps.Build(storedPromise(dbStep("acme/provision:2.0")), "v1.2.0")
			Expect(err).NotTo(HaveOccurred())

			rr := request("my-db", map[string]any{"size": "small"})
			Expect(jobNameFor(graph, rr)).NotTo(Equal(jobNameFor(changed, rr)))
		})

		It("fits in 63 characters and keeps the whole hash for a long request name", func() {
			spec := map[string]any{"size": "small"}
			short := jobNameFor(graph, request("my-db", spec))
			hash := short[len(short)-10:]

			long := jobNameFor(graph, request("a-very-long-request-name-that-goes-on-and-on-and-on-and-on", spec))

			Expect(len(long)).To(BeNumerically("<=", 63))
			Expect(long).To(HaveSuffix("-" + hash))
			Expect(long).To(MatchRegexp(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`))
		})
	})

	It("does not depend on the time", func() {
		rr := request("my-db", map[string]any{"size": "small"})
		first, err := steps.Decide(graph, rr, steps.Seen{}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		second, err := steps.Decide(graph, rr, steps.Seen{}, time.Now().Add(time.Hour))
		Expect(err).NotTo(HaveOccurred())
		Expect(jobOf(second.Objects).Name).To(Equal(jobOf(first.Objects).Name))
	})

})
