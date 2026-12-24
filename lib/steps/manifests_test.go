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

	Describe("on a request, with expressions", func() {
		configMapStep := func(data string) platformv1.Step {
			return platformv1.Step{ID: "config", Manifests: []runtime.RawExtension{{
				Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"${self.metadata.name}-config"},"data":` + data + `}`),
			}}}
		}
		generateFor := func(rr *unstructured.Unstructured, workflowSteps ...platformv1.Step) steps.DesiredState {
			GinkgoHelper()
			return generateDesiredState(storedPromise(workflowSteps...), platformv1alpha1.WorkflowTypeResource, rr)
		}

		It("fills the manifests from the request", func() {
			rr := request("my-db", map[string]any{"colour": "blue"})

			content := contentOf(workOf(generateFor(rr, configMapStep(`{"colour":"${self.spec.colour}","home":"$${HOME}"}`))))

			Expect(content).To(SatisfyAll(
				ContainSubstring("name: my-db-config"), ContainSubstring("colour: blue"), ContainSubstring("home: ${HOME}"),
			))
		})

		It("waits for a status field that isn't set, then fills it", func() {
			rr := request("my-db", nil)
			step := configMapStep(`{"host":"${self.status.host}"}`)

			waiting := generateFor(rr, step)

			Expect(waiting.Objects).To(BeEmpty())
			Expect(waiting.Steps).To(ConsistOf(SatisfyAll(
				HaveField("Phase", platformv1alpha1.StepPhasePending), HaveField("Message", "waiting for self.status.host"),
			)))

			rr.Object["status"] = map[string]any{"host": "db.local"}
			Expect(contentOf(workOf(generateFor(rr, step)))).To(ContainSubstring("host: db.local"))
		})

		It("checks expressions against the API the steps were written with, for a request pinned to an older revision", func() {
			promise := storedPromise(configMapStep(`{"colour":"${has(self.spec.colour) ? self.spec.colour : 'red'}"}`))
			// The controller replaces the spec with the pinned revision's, whose API has no colour yet.
			promise.Spec.API = &runtime.RawExtension{Raw: []byte(strings.Replace(promiseCRD, `"colour":{"type":"string"},`, "", 1))}
			Expect(string(promise.Spec.API.Raw)).NotTo(ContainSubstring("colour"))

			desiredState := generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, request("my-db", map[string]any{"size": int64(1)}))

			Expect(contentOf(workOf(desiredState))).To(ContainSubstring("colour: red"))
		})

		It("waits for the steps it needs before it reads anything", func() {
			step := configMapStep(`{"colour":"${self.spec.colour}"}`)
			step.Needs = []string{"db"}

			desiredState := generateFor(request("my-db", nil), pipelineStepNamed("db"), step)

			Expect(desiredState.Steps).To(ContainElement(SatisfyAll(
				HaveField("ID", "config"), HaveField("Phase", platformv1alpha1.StepPhasePending), HaveField("Message", "waiting for db"),
			)))
		})

		It("fails when an expression can't be evaluated, and carries on with steps that don't need it", func() {
			desiredState := generateFor(request("my-db", nil), configMapStep(`{"colour":"${self.spec.colour}"}`), pipelineStepNamed("db"))

			Expect(desiredState.Steps).To(ConsistOf(
				SatisfyAll(
					HaveField("ID", "config"),
					HaveField("Phase", platformv1alpha1.StepPhaseFailed),
					HaveField("Message", `manifests[0]: data.colour: expression "self.spec.colour": no such key: colour`),
				),
				SatisfyAll(HaveField("ID", "db"), HaveField("Phase", platformv1alpha1.StepPhaseRunning)),
			))
			Expect(desiredState.Objects).To(ContainElement(HaveField("Labels", HaveKeyWithValue(steps.StepLabel, "db"))))
			Expect(desiredState.Objects).NotTo(ContainElement(BeAssignableToTypeOf(&platformv1alpha1.Work{})))
		})

		It("fails rather than waits when a later manifest has failed", func() {
			step := configMapStep(`{"host":"${self.status.host}"}`)
			step.Manifests = append(step.Manifests, configMapStep(`{"colour":"${self.spec.colour}"}`).Manifests...)

			Expect(generateFor(request("my-db", nil), step).Steps).To(ConsistOf(SatisfyAll(
				HaveField("Phase", platformv1alpha1.StepPhaseFailed), HaveField("Message", HavePrefix("manifests[1]: ")),
			)))
		})

		DescribeTable("fails when a value makes an object no one can apply", func(manifest, message string) {
			step := platformv1.Step{ID: "config", Manifests: []runtime.RawExtension{{Raw: []byte(manifest)}}}

			desiredState := generateFor(request("my-db", map[string]any{"colour": "", "size": int64(3)}), step)

			Expect(desiredState.Objects).To(BeEmpty())
			Expect(desiredState.Steps).To(ConsistOf(SatisfyAll(
				HaveField("Phase", platformv1alpha1.StepPhaseFailed), HaveField("Message", "manifests[0]: "+message),
			)))
		},
			Entry("an empty name", `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"${self.spec.colour}"}}`,
				"metadata.name must be text and not empty"),
			Entry("a name that is a number", `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"${self.spec.size}"}}`,
				"metadata.name must be text and not empty"),
			Entry("no kind", `{"apiVersion":"v1","kind":"${null}","metadata":{"name":"a"}}`, "kind must be text and not empty"),
			Entry("an empty API version", `{"apiVersion":"${self.spec.colour}","kind":"ConfigMap","metadata":{"name":"a"}}`,
				"apiVersion must be text and not empty"),
		)

		It("accepts a List, which has no name", func() {
			step := platformv1.Step{ID: "config", Manifests: []runtime.RawExtension{{Raw: []byte(`{"apiVersion":"v1","kind":"List","items":[]}`)}}}

			Expect(contentOf(workOf(generateFor(request("my-db", nil), step)))).To(ContainSubstring("kind: List"))
		})

		It("gives the same hash every time for an expression that loops over a map", func() {
			rr := request("my-db", nil)
			rr.SetLabels(map[string]string{"a": "1", "b": "2", "c": "3", "d": "4", "e": "5"})
			step := configMapStep(`{"labels":"${self.metadata.labels.map(k, k).join(',')}"}`)

			first := generateFor(rr, step).Steps[0].Hash
			for range 50 {
				Expect(generateFor(rr, step).Steps[0].Hash).To(Equal(first))
			}
		})

		It("shortens a long failure message", func() {
			step := configMapStep(`{"colour":"${self.spec.colour + '` + strings.Repeat("é", 2000) + `'}"}`)

			message := generateFor(request("my-db", nil), step).Steps[0].Message

			Expect(len(message)).To(BeNumerically("<=", 1024))
			Expect(message).To(SatisfyAll(HavePrefix("manifests[0]: data.colour: "), HaveSuffix("é...")))
		})

		It("changes the hash of the step, and of those that need it, when a value it reads changes", func() {
			db := pipelineStepNamed("db", "config")
			step := configMapStep(`{"host":"${self.status.host}"}`)
			hashesFor := func(host string) []string {
				rr := request("my-db", nil)
				rr.Object["status"] = map[string]any{"host": host}
				desiredState := generateFor(rr, step, db)
				return []string{desiredState.Steps[0].Hash, desiredState.Steps[1].Hash}
			}

			first, second := hashesFor("a"), hashesFor("b")

			Expect(second[0]).NotTo(Equal(first[0]))
			Expect(second[1]).NotTo(Equal(first[1]))
		})

		It("keeps the hash when a field it doesn't read changes", func() {
			step := configMapStep(`{"colour":"${self.spec.colour}"}`)
			hashFor := func(size int64) string {
				return generateFor(request("my-db", map[string]any{"colour": "blue", "size": size}), step).Steps[0].Hash
			}

			Expect(hashFor(2)).To(Equal(hashFor(1)))
		})

		It("can still be deleted when an expression can't be evaluated", func() {
			promise := storedPromise(configMapStep(`{"colour":"${self.spec.colour}"}`))
			work := workOf(generateDesiredState(promise, platformv1alpha1.WorkflowTypeResource, request("my-db", map[string]any{"colour": "blue"})))
			resourceSteps, err := steps.BuildWorkflowSteps(promise, "", platformv1alpha1.WorkflowTypeResource)
			Expect(err).NotTo(HaveOccurred())

			desiredState, err := steps.GenerateDesiredState(resourceSteps, request("my-db", nil),
				steps.Observed{Works: []platformv1alpha1.Work{*work}}, platformv1alpha1.WorkflowActionDelete, time.Now())

			Expect(err).NotTo(HaveOccurred())
			Expect(desiredState.WorksToRemove).To(ConsistOf(HaveField("Name", work.Name)))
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

		Describe("with expressions", func() {
			generateForPromise := func(data string, change func(*platformv1alpha1.Promise)) steps.DesiredState {
				GinkgoHelper()
				v1 := v1Promise()
				v1.Labels = map[string]string{"team": "data"}
				v1.Spec.Promise.Steps = []platformv1.Step{{ID: "config", Manifests: []runtime.RawExtension{{
					Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"config"},"data":` + data + `}`),
				}}}}
				promise := withSelectors(v1)
				if change != nil {
					change(promise)
				}
				return generateDesiredState(promise, platformv1alpha1.WorkflowTypePromise, promiseObject(promise))
			}

			It("fills the manifests from the Promise, as it was written", func() {
				content := contentOf(workOf(generateForPromise(`{"name":"${self.metadata.name}","team":"${self.metadata.labels.team}",`+
					`"env":"${self.spec.destinationSelectors[0].matchLabels.env}","group":"${self.spec.api.spec.group}",`+
					`"step":"${self.spec.promise.steps[0].id}","home":"$${HOME}"}`, nil)))

				Expect(content).To(SatisfyAll(
					ContainSubstring("name: database"), ContainSubstring("team: data"), ContainSubstring("env: dev"),
					ContainSubstring("group: acme.org"), ContainSubstring("step: config"), ContainSubstring("home: ${HOME}"),
				))
			})

			It("waits for a status field that isn't set, then fills it", func() {
				const data = `{"version":"${self.status.version}"}`

				Expect(generateForPromise(data, nil).Steps).To(ConsistOf(SatisfyAll(
					HaveField("Phase", platformv1alpha1.StepPhasePending), HaveField("Message", "waiting for self.status.version"),
				)))

				filled := generateForPromise(data, func(promise *platformv1alpha1.Promise) { promise.Status.Version = "v1.2.0" })
				Expect(contentOf(workOf(filled))).To(ContainSubstring("version: v1.2.0"))
			})

			It("fails when it can't be evaluated", func() {
				Expect(generateForPromise(`{"a":"${self.metadata.labels.nope}"}`, nil).Steps).To(ConsistOf(SatisfyAll(
					HaveField("Phase", platformv1alpha1.StepPhaseFailed),
					HaveField("Message", `manifests[0]: data.a: expression "self.metadata.labels.nope": no such key: nope`),
				)))
			})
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
