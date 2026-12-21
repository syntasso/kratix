package resourceutil_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/syntasso/kratix/lib/resourceutil"
)

var _ = Describe("Work lookups", func() {
	var k8sClient client.Client

	newWork := func(name, namespace string, labels map[string]string) *v1alpha1.Work {
		return &v1alpha1.Work{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels}}
	}

	newRequest := func(namespace string) *unstructured.Unstructured {
		request := &unstructured.Unstructured{}
		request.SetName("my-request")
		request.SetNamespace(namespace)
		request.SetLabels(map[string]string{v1alpha1.PromiseNameLabel: "redis"})
		return request
	}

	workNames := func(works []v1alpha1.Work) []string {
		names := []string{}
		for _, work := range works {
			names = append(names, work.GetName())
		}
		return names
	}

	BeforeEach(func() {
		scheme := runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		k8sClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			newWork("promise-work", "pipelines",
				resourceutil.GetWorkLabels("redis", "", "", "configure", v1alpha1.WorkTypePromise)),
			newWork("system-promise-work", v1alpha1.SystemNamespace,
				resourceutil.GetWorkLabels("redis", "", "", "configure", v1alpha1.WorkTypePromise)),
			newWork("team-a-work", "pipelines",
				resourceutil.GetWorkLabels("redis", "my-request", "team-a", "configure", v1alpha1.WorkTypeResource)),
			newWork("team-b-work", "pipelines",
				resourceutil.GetWorkLabels("redis", "my-request", "team-b", "configure", v1alpha1.WorkTypeResource)),
			newWork("request-namespace-work", "team-a",
				resourceutil.GetWorkLabels("redis", "my-request", "", "configure", v1alpha1.WorkTypeResource)),
		).Build()
	})

	Describe("GetWorksByType", func() {
		When("listing a Promise's works", func() {
			It("looks in the pipeline namespace", func() {
				promise := &unstructured.Unstructured{}
				promise.SetName("redis")

				works, err := resourceutil.GetWorksByType(k8sClient, v1alpha1.WorkflowTypePromise, promise, "pipelines")
				Expect(err).NotTo(HaveOccurred())
				Expect(workNames(works)).To(ConsistOf("promise-work"))
			})
		})

		When("listing a resource request's works", func() {
			When("its pipelines run in another namespace", func() {
				It("only returns the works for the request's namespace", func() {
					works, err := resourceutil.GetWorksByType(k8sClient, v1alpha1.WorkflowTypeResource, newRequest("team-a"), "pipelines")
					Expect(err).NotTo(HaveOccurred())
					Expect(workNames(works)).To(ConsistOf("team-a-work"))
				})
			})

			When("its pipelines run in the request's namespace", func() {
				It("looks in the request's namespace", func() {
					works, err := resourceutil.GetWorksByType(k8sClient, v1alpha1.WorkflowTypeResource, newRequest("team-a"), "team-a")
					Expect(err).NotTo(HaveOccurred())
					Expect(workNames(works)).To(ConsistOf("request-namespace-work"))
				})
			})
		})
	})

	Describe("GetAllWorksForResource", func() {
		When("the works are in a pipeline namespace", func() {
			It("only returns the works for the request's namespace", func() {
				works, err := resourceutil.GetAllWorksForResource(k8sClient, "pipelines", "redis", "my-request", "team-a")
				Expect(err).NotTo(HaveOccurred())
				Expect(workNames(works)).To(ConsistOf("team-a-work"))
			})
		})

		When("the works are in the request's namespace", func() {
			It("returns the request's works", func() {
				works, err := resourceutil.GetAllWorksForResource(k8sClient, "team-a", "redis", "my-request", "team-a")
				Expect(err).NotTo(HaveOccurred())
				Expect(workNames(works)).To(ConsistOf("request-namespace-work"))
			})
		})
	})
})
