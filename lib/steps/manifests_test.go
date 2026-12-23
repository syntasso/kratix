package steps_test

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/apply"
	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/lib/steps"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("GenerateDesiredState to configure, for a manifests step", func() {
	Describe("on a request", func() {
		var promise *platformv1alpha1.Promise

		BeforeEach(func() {
			promise = withSelectors(v1Promise(manifestsStep()))
		})

		It("writes the manifests as one Work named after the Promise, the request and the step", func() {
			work := workOf(generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, request("my-db", nil)))

			Expect(work.Name).To(MatchRegexp(`^database-my-db-dependencies-[0-9a-f]{10}$`))
			Expect(work.Namespace).To(Equal("default"))
			Expect(work.Labels).To(Equal(map[string]string{
				platformv1alpha1.PromiseNameLabel:  "database",
				platformv1alpha1.ResourceNameLabel: "my-db",
				platformv1alpha1.WorkTypeLabel:     platformv1alpha1.WorkTypeResource,
				platformv1alpha1.PipelineNameLabel: "dependencies",
				steps.StepLabel:                    "dependencies",
			}))
			Expect(work.Spec.PromiseName).To(Equal("database"))
			Expect(work.Spec.ResourceName).To(Equal("my-db"))
			Expect(work.Spec.WorkloadGroups[0].DestinationSelectors).To(ConsistOf(platformv1alpha1.WorkloadGroupScheduling{
				MatchLabels: map[string]string{"env": "dev"}, Source: "promise",
			}))
			Expect(contentOf(work)).To(ContainSubstring("name: databases"))
		})

		It("labels the Work with the request's namespace when request pipelines run in a shared namespace", func() {
			v1 := v1Promise(manifestsStep())
			v1.Spec.Resource.StepDefaults = &platformv1.StepDefaults{Pipeline: &platformv1.PipelineDefaults{Namespace: "shared"}}
			promise = withSelectors(v1)

			work := workOf(generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, request("my-db", nil)))

			Expect(work.Name).To(MatchRegexp(`^database-my-db-default-dependencies-[0-9a-f]{10}$`))
			Expect(work.Namespace).To(Equal("shared"))
			Expect(work.Labels).To(HaveKeyWithValue(platformv1alpha1.ResourceNamespaceLabel, "default"))
		})

		It("records the step as Succeeded with a hash and its Work", func() {
			desiredState := generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, request("my-db", nil))

			Expect(desiredState.Steps).To(ConsistOf(SatisfyAll(
				HaveField("ID", "dependencies"),
				HaveField("Hash", MatchRegexp(`^[0-9a-f]{10}$`)),
				HaveField("Pipeline", BeNil()),
				HaveField("Manifests.Work", workOf(desiredState).Name),
				HaveField("Phase", platformv1alpha1.StepPhaseSucceeded),
			)))
		})

		It("keeps the Work's name, and changes the hash, when the manifests change", func() {
			first := generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, request("my-db", nil))

			changed := manifestsStep()
			changed.Manifests = []runtime.RawExtension{{Raw: []byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"caches"}}`)}}
			second := generateDesiredState(withSelectors(v1Promise(changed)), platformv1alpha1.WorkflowTypeResource, request("my-db", nil))

			Expect(workOf(second).Name).To(Equal(workOf(first).Name))
			Expect(contentOf(workOf(second))).To(ContainSubstring("name: caches"))
			Expect(second.Steps[0].Hash).NotTo(Equal(first.Steps[0].Hash))
		})

		It("changes the hash when the Promise's destination selectors change", func() {
			first := generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, request("my-db", nil))

			v1 := v1Promise(manifestsStep())
			v1.Spec.DestinationSelectors = []platformv1.DestinationSelector{{MatchLabels: map[string]string{"env": "prod"}}}
			changedPromise := &platformv1alpha1.Promise{}
			Expect(convertPromiseFromV1(v1, changedPromise)).To(Succeed())
			second := generateDesiredState(changedPromise, platformv1alpha1.WorkflowTypeResource, request("my-db", nil))

			Expect(second.Steps[0].Hash).NotTo(Equal(first.Steps[0].Hash))
		})

		It("keeps the step's last transition time while its Work is unchanged", func() {
			rr := request("my-db", nil)
			first := generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, rr)
			first.Steps[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
			setStepStatus(rr, first.Steps)

			second := generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, rr)

			Expect(second.Steps[0].LastTransitionTime.Time).To(BeTemporally("==", first.Steps[0].LastTransitionTime.Time))
		})

		It("fits the Work's name in 63 characters for a long request name", func() {
			name := strings.Repeat("a", 60)
			work := workOf(generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, request(name, nil)))

			Expect(len(work.Name)).To(BeNumerically("<=", 63))
			Expect(work.Name).To(HavePrefix("database-" + name[:40]))
		})

		It("removes its Work when the request is deleted", func() {
			resourceSteps, err := steps.BuildWorkflowSteps(promise, "", platformv1alpha1.WorkflowTypeResource)
			Expect(err).NotTo(HaveOccurred())
			work := workOf(generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, request("my-db", nil)))

			desiredState, err := steps.GenerateDesiredState(resourceSteps, request("my-db", nil), steps.Observed{Works: []platformv1alpha1.Work{*work}}, platformv1alpha1.WorkflowActionDelete, time.Now())

			Expect(err).NotTo(HaveOccurred())
			Expect(desiredState.Objects).To(BeEmpty())
			Expect(desiredState.WorksToRemove).To(ConsistOf(HaveField("Name", work.Name)))
			Expect(desiredState.Steps).To(ConsistOf(SatisfyAll(
				HaveField("ID", "dependencies"), HaveField("Phase", platformv1alpha1.StepPhaseRunning),
			)))
		})
	})

	Describe("when names could clash", func() {
		It("keeps a Work each for requests with the same name to two Promises", func() {
			works := worksAfterApplying(
				workOf(generateDesiredState(promiseNamed("database", ""), platformv1alpha1.WorkflowTypeResource, request("example", nil))),
				workOf(generateDesiredState(promiseNamed("cache", ""), platformv1alpha1.WorkflowTypeResource, request("example", nil))),
			)

			Expect(works).To(ConsistOf(HaveField("Spec.PromiseName", "database"), HaveField("Spec.PromiseName", "cache")))
		})

		It("keeps a Work each for requests with the same name in two namespaces when request pipelines share a namespace", func() {
			promise := promiseNamed("database", "shared")
			requestInOtherNamespace := request("example", nil)
			requestInOtherNamespace.SetNamespace("other")

			works := worksAfterApplying(
				workOf(generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, request("example", nil))),
				workOf(generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, requestInOtherNamespace)),
			)

			Expect(works).To(ConsistOf(
				HaveField("Labels", HaveKeyWithValue(platformv1alpha1.ResourceNamespaceLabel, "default")),
				HaveField("Labels", HaveKeyWithValue(platformv1alpha1.ResourceNamespaceLabel, "other")),
			))
		})

		It("keeps a Work each when the Promise and request names join to the same text", func() {
			works := worksAfterApplying(
				workOf(generateDesiredState(promiseNamed("a-b", ""), platformv1alpha1.WorkflowTypeResource, request("c", nil))),
				workOf(generateDesiredState(promiseNamed("a", ""), platformv1alpha1.WorkflowTypeResource, request("b-c", nil))),
			)

			Expect(works).To(ConsistOf(HaveField("Spec.PromiseName", "a-b"), HaveField("Spec.PromiseName", "a")))
		})

		It("keeps a Work each when the request name and step id join to the same text", func() {
			longIDStep, shortIDStep := manifestsStep(), manifestsStep()
			longIDStep.ID, shortIDStep.ID = "b-c", "c"
			promiseWithLongID, promiseWithShortID := storedPromise(longIDStep), storedPromise(shortIDStep)

			works := worksAfterApplying(
				workOf(generateDesiredState(promiseWithLongID, platformv1alpha1.WorkflowTypeResource, request("a", nil))),
				workOf(generateDesiredState(promiseWithShortID, platformv1alpha1.WorkflowTypeResource, request("a-b", nil))),
			)

			Expect(works).To(ConsistOf(HaveField("Spec.ResourceName", "a"), HaveField("Spec.ResourceName", "a-b")))
		})

		It("keeps a Work each for a Promise and a request with the same name", func() {
			promise := promiseNamed("database", platformv1alpha1.SystemNamespace)

			works := worksAfterApplying(
				workOf(generateDesiredState(promise, platformv1alpha1.WorkflowTypePromise, promiseObject(promise))),
				workOf(generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, request("database", nil))),
			)

			Expect(works).To(ConsistOf(
				HaveField("Labels", HaveKeyWithValue(platformv1alpha1.WorkTypeLabel, platformv1alpha1.WorkTypePromise)),
				HaveField("Labels", HaveKeyWithValue(platformv1alpha1.WorkTypeLabel, platformv1alpha1.WorkTypeResource)),
			))
		})

		It("keeps a Work each for long names that differ only at the end", func() {
			promise := promiseNamed("database", "")
			longName := strings.Repeat("a", 60)

			works := worksAfterApplying(
				workOf(generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, request(longName+"-1", nil))),
				workOf(generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, request(longName+"-2", nil))),
			)

			Expect(works).To(ConsistOf(HaveField("Spec.ResourceName", longName+"-1"), HaveField("Spec.ResourceName", longName+"-2")))
		})
	})

	Describe("on the Promise", func() {
		It("writes the manifests as one Work named after the Promise and the step", func() {
			v1 := v1Promise()
			v1.Spec.Promise.Steps = []platformv1.Step{manifestsStep()}
			promise := withSelectors(v1)

			work := workOf(generateDesiredState(promise, platformv1alpha1.WorkflowTypePromise, promiseObject(promise)))

			Expect(work.Name).To(MatchRegexp(`^database-dependencies-[0-9a-f]{10}$`))
			Expect(work.Namespace).To(Equal(platformv1alpha1.SystemNamespace))
			Expect(work.Labels).To(Equal(map[string]string{
				platformv1alpha1.PromiseNameLabel:  "database",
				platformv1alpha1.WorkTypeLabel:     platformv1alpha1.WorkTypePromise,
				platformv1alpha1.PipelineNameLabel: "dependencies",
				steps.StepLabel:                    "dependencies",
			}))
			Expect(work.Spec.ResourceName).To(BeEmpty())
			Expect(work.Spec.WorkloadGroups[0].DestinationSelectors).To(ConsistOf(platformv1alpha1.WorkloadGroupScheduling{
				MatchLabels: map[string]string{"env": "dev"}, Source: "promise",
			}))
			Expect(contentOf(work)).To(ContainSubstring("name: databases"))
		})
	})
})

func withSelectors(v1 *platformv1.Promise) *platformv1alpha1.Promise {
	GinkgoHelper()
	v1.Spec.DestinationSelectors = []platformv1.DestinationSelector{{MatchLabels: map[string]string{"env": "dev"}}}
	promise := &platformv1alpha1.Promise{}
	Expect(convertPromiseFromV1(v1, promise)).To(Succeed())
	return promise
}

func generateDesiredState(promise *platformv1alpha1.Promise, workflowType platformv1alpha1.Type, obj *unstructured.Unstructured) steps.DesiredState {
	GinkgoHelper()
	workflowSteps, err := steps.BuildWorkflowSteps(promise, "", workflowType)
	Expect(err).NotTo(HaveOccurred())
	desiredState, err := steps.GenerateDesiredState(workflowSteps, obj, steps.Observed{}, platformv1alpha1.WorkflowActionConfigure, time.Now())
	Expect(err).NotTo(HaveOccurred())
	return desiredState
}

func workOf(desiredState steps.DesiredState) *platformv1alpha1.Work {
	GinkgoHelper()
	Expect(desiredState.Objects).To(HaveLen(1))
	work, ok := desiredState.Objects[0].(*platformv1alpha1.Work)
	Expect(ok).To(BeTrue(), "the object should be a Work")
	return work
}

func contentOf(work *platformv1alpha1.Work) string {
	GinkgoHelper()
	Expect(work.Spec.WorkloadGroups).To(HaveLen(1))
	Expect(work.Spec.WorkloadGroups[0].Workloads).To(HaveLen(1))
	content, err := compression.DecompressContent([]byte(work.Spec.WorkloadGroups[0].Workloads[0].Content))
	Expect(err).NotTo(HaveOccurred())
	return string(content)
}

// promiseNamed has a manifests step on both sides. Request pipelines run in the request's own namespace
// when requestPipelineNamespace is empty.
func promiseNamed(name, requestPipelineNamespace string) *platformv1alpha1.Promise {
	GinkgoHelper()
	v1 := v1Promise(manifestsStep())
	v1.Name = name
	v1.Spec.Promise.Steps = []platformv1.Step{manifestsStep()}
	if requestPipelineNamespace != "" {
		v1.Spec.Resource.StepDefaults = &platformv1.StepDefaults{Pipeline: &platformv1.PipelineDefaults{Namespace: requestPipelineNamespace}}
	}
	return withSelectors(v1)
}

func worksAfterApplying(works ...*platformv1alpha1.Work) []platformv1alpha1.Work {
	GinkgoHelper()
	scheme := runtime.NewScheme()
	Expect(platformv1alpha1.AddToScheme(scheme)).To(Succeed())
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	for _, work := range works {
		Expect(apply.Objects(context.Background(), c, []client.Object{work})).To(Succeed())
	}
	stored := &platformv1alpha1.WorkList{}
	Expect(c.List(context.Background(), stored)).To(Succeed())
	return stored.Items
}
