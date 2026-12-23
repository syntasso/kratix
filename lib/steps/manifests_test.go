package steps_test

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/lib/steps"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

var _ = Describe("GenerateDesiredState to configure, for a manifests step", func() {
	Describe("on a request", func() {
		var promise *platformv1alpha1.Promise

		BeforeEach(func() {
			promise = withSelectors(v1Promise(manifestsStep()))
		})

		It("writes the manifests as one Work named after the request and the step", func() {
			work := workOf(generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, request("my-db", nil)))

			Expect(work.Name).To(Equal("my-db-dependencies"))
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

			Expect(work.Namespace).To(Equal("shared"))
			Expect(work.Labels).To(HaveKeyWithValue(platformv1alpha1.ResourceNamespaceLabel, "default"))
		})

		It("records the step as Succeeded with a hash and its Work", func() {
			desiredState := generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, request("my-db", nil))

			Expect(desiredState.Steps).To(ConsistOf(SatisfyAll(
				HaveField("ID", "dependencies"),
				HaveField("Hash", MatchRegexp(`^[0-9a-f]{10}$`)),
				HaveField("Pipeline", BeNil()),
				HaveField("Manifests.Work", "my-db-dependencies"),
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
			Expect(work.Name).To(HavePrefix(name[:40]))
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

	Describe("on the Promise", func() {
		It("writes the manifests as one Work named after the Promise and the step", func() {
			v1 := v1Promise()
			v1.Spec.Promise.Steps = []platformv1.Step{manifestsStep()}
			promise := withSelectors(v1)

			work := workOf(generateDesiredState(promise, platformv1alpha1.WorkflowTypePromise, promiseObject(promise)))

			Expect(work.Name).To(Equal("database-dependencies"))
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
