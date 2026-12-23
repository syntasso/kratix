package controller_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/controller"
	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/lib/resourceutil"
	"github.com/syntasso/kratix/lib/steps"
	"github.com/syntasso/kratix/lib/workflow"
)

var _ = Describe("PromiseController with a Promise written as v1", Label("v1"), func() {
	const (
		stepID      = "setup"
		stepImage   = "ghcr.io/syntasso/setup:v1"
		deleteImage = "ghcr.io/syntasso/teardown:v1"
	)

	var workflowReconcileCalled bool

	setupStep := func() platformv1.Step {
		return platformv1.Step{ID: stepID, Pipeline: &platformv1.PipelineStep{
			Configure: &platformv1alpha1.PipelineSpec{
				Containers: []platformv1alpha1.Container{{Name: "main", Image: stepImage}},
			},
		}}
	}

	writePromiseAsV1 := func(promiseSteps ...platformv1.Step) {
		GinkgoHelper()
		Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
		v1Promise := &platformv1.Promise{
			ObjectMeta: promise.ObjectMeta,
			Spec: platformv1.PromiseSpec{
				API:     promise.Spec.API,
				Promise: platformv1.StepsSpec{Steps: promiseSteps},
			},
		}
		Expect(convertPromiseFromV1(v1Promise, promise)).To(Succeed())
		promise.SetGeneration(1)
		Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
	}

	stepJobs := func() []batchv1.Job {
		GinkgoHelper()
		jobs := &batchv1.JobList{}
		Expect(fakeK8sClient.List(ctx, jobs, client.HasLabels{steps.StepLabel})).To(Succeed())
		return jobs.Items
	}

	jobsFor := func(action platformv1alpha1.Action) []batchv1.Job {
		GinkgoHelper()
		var found []batchv1.Job
		for _, job := range stepJobs() {
			if job.Labels[platformv1alpha1.WorkflowActionLabel] == string(action) {
				found = append(found, job)
			}
		}
		return found
	}

	finishJobFor := func(action platformv1alpha1.Action, conditionType batchv1.JobConditionType) {
		GinkgoHelper()
		jobs := jobsFor(action)
		Expect(jobs).To(HaveLen(1))
		job := jobs[0]
		job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{Type: conditionType, Status: corev1.ConditionTrue})
		Expect(fakeK8sClient.Status().Update(ctx, &job)).To(Succeed())
	}

	finishJob := func(conditionType batchv1.JobConditionType) {
		GinkgoHelper()
		finishJobFor(platformv1alpha1.WorkflowActionConfigure, conditionType)
	}

	reconcile := func() {
		GinkgoHelper()
		_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
			funcs: []func(client.Object) error{autoMarkCRDAsEstablished, markAllWorksAsReady},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
	}

	reconcileDeleting := func() {
		GinkgoHelper()
		t.reconcileCount = 0
		_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{errorBudget: 5})
		Expect(err).NotTo(HaveOccurred())
	}

	reconcileWhileItsRequestsAreDeleted := func() {
		GinkgoHelper()
		t.reconcileCount = 0
		_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{requeueExpected: true})
		Expect(err).NotTo(HaveOccurred())
	}

	createRequestOf := func(name, promiseName string) *unstructured.Unstructured {
		GinkgoHelper()
		request := &unstructured.Unstructured{}
		request.SetGroupVersionKind(schema.GroupVersionKind{Group: promiseGroup, Version: "v1alpha1", Kind: "redis"})
		request.SetName(name)
		request.SetNamespace("default")
		request.SetLabels(map[string]string{platformv1alpha1.PromiseNameLabel: promiseName})
		Expect(fakeK8sClient.Create(ctx, request)).To(Succeed())
		return request
	}

	BeforeEach(func() {
		setUpPromiseReconciler()
		reconciler.APIReader = fakeK8sClient
		promise = createPromise(promisePath)

		workflowReconcileCalled = false
		controller.SetReconcileConfigureWorkflow(func(workflow.Opts) (bool, error) {
			workflowReconcileCalled = true
			return false, nil
		})
	})

	When("the Promise has a step of its own", func() {
		BeforeEach(func() {
			writePromiseAsV1(setupStep())
			reconcile()
		})

		It("runs the step as a Job named after the Promise, instead of the workflow", func() {
			jobs := stepJobs()
			Expect(jobs).To(HaveLen(1))
			Expect(jobs[0].Name).To(MatchRegexp("^" + promise.GetName() + "-" + stepID + "-[0-9a-f]{10}$"))
			Expect(jobs[0].Labels).To(HaveKeyWithValue(platformv1alpha1.WorkflowTypeLabel, string(platformv1alpha1.WorkflowTypePromise)))
			Expect(jobs[0].Spec.Template.Spec.InitContainers).To(ContainElement(HaveField("Image", stepImage)))
			Expect(workflowReconcileCalled).To(BeFalse())
		})

		It("records the step as Running and is not Ready while its Job runs", func() {
			Expect(promise.Status.Kratix.Steps).To(ConsistOf(SatisfyAll(
				HaveField("ID", stepID),
				HaveField("Pipeline.Job", stepJobs()[0].Name),
				HaveField("Phase", platformv1alpha1.StepPhaseRunning),
			)))
			Expect(apimeta.FindStatusCondition(promise.Status.Conditions, resourceutil.ConfigureWorkflowCompletedCondition)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", resourceutil.PipelinesInProgressReason),
			))
			Expect(apimeta.IsStatusConditionTrue(promise.Status.Conditions, "Ready")).To(BeFalse())
		})

		It("does not start a second Job when reconciled again", func() {
			reconcile()
			Expect(stepJobs()).To(HaveLen(1))
		})

		It("becomes Ready once the step's Job has finished", func() {
			finishJob(batchv1.JobComplete)
			reconcile()

			Expect(promise.Status.Kratix.Steps).To(ConsistOf(HaveField("Phase", platformv1alpha1.StepPhaseSucceeded)))
			Expect(apimeta.IsStatusConditionTrue(promise.Status.Conditions, resourceutil.ConfigureWorkflowCompletedCondition)).To(BeTrue())
			Expect(promise.Status.Status).To(Equal(platformv1alpha1.PromiseStatusAvailable))
			Expect(apimeta.FindStatusCondition(promise.Status.Conditions, "Ready")).To(SatisfyAll(
				HaveField("Status", metav1.ConditionTrue),
				HaveField("ObservedGeneration", promise.GetGeneration()),
			))
			Expect(stepJobs()).To(HaveLen(1))
		})

		It("keeps requeuing on the interval, without a rerun, once the last run is overdue", func() {
			finishJob(batchv1.JobComplete)
			reconcile()
			completed := apimeta.FindStatusCondition(promise.Status.Conditions, resourceutil.ConfigureWorkflowCompletedCondition)
			completed.LastTransitionTime = metav1.NewTime(time.Now().Add(-reconciler.ReconciliationInterval - time.Hour))
			Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())

			result, err := t.reconcileUntilCompletion(reconciler, promise)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
			Expect(stepJobs()).To(HaveLen(1))
		})

		It("is Stalled and does not run the step again when its Job fails", func() {
			finishJob(batchv1.JobFailed)
			reconcile()

			Expect(promise.Status.Kratix.Steps).To(ConsistOf(HaveField("Phase", platformv1alpha1.StepPhaseFailed)))
			Expect(apimeta.IsStatusConditionTrue(promise.Status.Conditions, "Stalled")).To(BeTrue())
			Expect(apimeta.IsStatusConditionTrue(promise.Status.Conditions, "Ready")).To(BeFalse())
			Expect(stepJobs()).To(HaveLen(1))
		})

		It("marks the configure workflow as completed once every step is removed", func() {
			finishJob(batchv1.JobFailed)
			reconcile()

			writePromiseAsV1()
			reconcile()

			Expect(promise.Status.Kratix.Steps).To(BeEmpty())
			Expect(apimeta.IsStatusConditionTrue(promise.Status.Conditions, resourceutil.ConfigureWorkflowCompletedCondition)).To(BeTrue())
		})

		When("a pipeline step that wrote a Work is no longer in the Promise", func() {
			createWorkOfStep := func(stepID string) {
				GinkgoHelper()
				workLabels := resourceutil.GetWorkLabels(promise.GetName(), "", "", "", platformv1alpha1.WorkTypePromise)
				workLabels[platformv1alpha1.PipelineNameLabel] = stepID
				Expect(fakeK8sClient.Create(ctx, &platformv1alpha1.Work{ObjectMeta: metav1.ObjectMeta{
					Name:      "work-of-" + stepID,
					Namespace: platformv1alpha1.SystemNamespace,
					Labels:    workLabels,
				}})).To(Succeed())
			}

			promiseWorks := func() []platformv1alpha1.Work {
				GinkgoHelper()
				works := &platformv1alpha1.WorkList{}
				Expect(fakeK8sClient.List(ctx, works, client.MatchingLabels{platformv1alpha1.PromiseNameLabel: promise.GetName()})).To(Succeed())
				return works.Items
			}

			BeforeEach(func() {
				createWorkOfStep(stepID)
				createWorkOfStep("removed-step")
				reconcile()
			})

			It("keeps the removed step's Work while a step still runs", func() {
				Expect(promiseWorks()).To(ConsistOf(HaveField("Name", "work-of-"+stepID), HaveField("Name", "work-of-removed-step")))
			})

			It("removes the removed step's Work once every step has succeeded", func() {
				finishJob(batchv1.JobComplete)
				reconcile()

				Expect(promiseWorks()).To(ConsistOf(HaveField("Name", "work-of-"+stepID)))
			})
		})
	})

	When("the Promise's destination selectors change after its step has run", func() {
		writePromiseWithSelectorsAsV1 := func(environment string, generation int64) {
			GinkgoHelper()
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			v1Promise := &platformv1.Promise{
				ObjectMeta: promise.ObjectMeta,
				Spec: platformv1.PromiseSpec{
					API:                  promise.Spec.API,
					DestinationSelectors: []platformv1.DestinationSelector{{MatchLabels: map[string]string{"env": environment}}},
					Promise:              platformv1.StepsSpec{Steps: []platformv1.Step{setupStep()}},
				},
			}
			Expect(convertPromiseFromV1(v1Promise, promise)).To(Succeed())
			promise.SetGeneration(generation)
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
		}

		destinationSelectorsSeenByTheStep := func() string {
			GinkgoHelper()
			configMap := &corev1.ConfigMap{}
			Expect(fakeK8sClient.Get(ctx, client.ObjectKey{
				Namespace: promise.PromiseWorkflowNamespace(),
				Name:      "destination-selectors-" + promise.GetName(),
			}, configMap)).To(Succeed())
			return configMap.Data["destinationSelectors"]
		}

		BeforeEach(func() {
			writePromiseWithSelectorsAsV1("dev", 1)
			reconcile()
			finishJob(batchv1.JobComplete)
			reconcile()
			Expect(destinationSelectorsSeenByTheStep()).To(ContainSubstring("env: dev"))

			writePromiseWithSelectorsAsV1("prod", 2)
			reconcile()
		})

		It("runs the step again with the new destination selectors", func() {
			Expect(stepJobs()).To(HaveLen(2))
			Expect(destinationSelectorsSeenByTheStep()).To(ContainSubstring("env: prod"))
			Expect(destinationSelectorsSeenByTheStep()).NotTo(ContainSubstring("env: dev"))
		})
	})

	When("the Promise has a manifests step that reads the Promise", func() {
		writeStepReading := func(expression string) {
			GinkgoHelper()
			writePromiseAsV1(platformv1.Step{ID: "config", Manifests: []runtime.RawExtension{{
				Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"config"},"data":{"a":"` + expression + `"}}`),
			}}})
		}

		It("waits for a status field, for the Promise's generation, then becomes Ready once it is set", func() {
			writeStepReading("${self.status.host}")
			reconcile()

			Expect(promise.Status.Kratix.Steps).To(ConsistOf(HaveField("Message", "waiting for self.status.host")))
			Expect(promise.Status.ObservedGeneration).To(Equal(promise.GetGeneration()))
			Expect(apimeta.IsStatusConditionTrue(promise.Status.Conditions, "Ready")).To(BeFalse())
			Expect(apimeta.IsStatusConditionTrue(promise.Status.Conditions, "Stalled")).To(BeFalse())

			promise.Status.Custom = map[string]apiextensionsv1.JSON{"host": {Raw: []byte(`"db.local"`)}}
			Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())
			reconcile()

			Expect(promise.Status.Kratix.Steps).To(ConsistOf(HaveField("Phase", platformv1alpha1.StepPhaseSucceeded)))
			Expect(apimeta.IsStatusConditionTrue(promise.Status.Conditions, "Ready")).To(BeTrue())
		})

		It("reads whether the Promise is Available as it was stored, and settles", func() {
			writeStepReading("${self.status.?status.orValue('none')} ${self.status.?conditions.orValue([]).filter(c, c.type == 'Available').map(c, c.status).join('')}")
			reconcile()
			reconcile()
			Expect(promise.Status.Status).To(Equal(platformv1alpha1.PromiseStatusAvailable))

			works := &platformv1alpha1.WorkList{}
			Expect(fakeK8sClient.List(ctx, works, client.MatchingLabels{steps.StepLabel: "config"})).To(Succeed())
			Expect(works.Items).To(HaveLen(1))
			content, err := compression.DecompressContent([]byte(works.Items[0].Spec.WorkloadGroups[0].Workloads[0].Content))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(content)).To(ContainSubstring("a: Available True"))
		})

		It("settles when a step reads when the Promise became Available", func() {
			writeStepReading("${self.status.?conditions.orValue([]).filter(c, c.type == 'Available').map(c, c.lastTransitionTime).join('')}")
			reconcile()
			settledAt := promise.GetResourceVersion()
			time.Sleep(1100 * time.Millisecond) // these times are to the second
			reconcile()

			Expect(promise.GetResourceVersion()).To(Equal(settledAt))
			Expect(promise.Status.Status).To(Equal(platformv1alpha1.PromiseStatusAvailable))
		})

		It("is Unavailable while a changed step waits", func() {
			writeStepReading("a")
			reconcile()
			Expect(promise.Status.Status).To(Equal(platformv1alpha1.PromiseStatusAvailable))

			writeStepReading("${self.status.host}")
			reconcile()
			Expect(promise.Status.Status).To(Equal(platformv1alpha1.PromiseStatusUnavailable))
		})

		It("is Stalled, naming the problem, when an expression can't be evaluated", func() {
			writeStepReading("${self.metadata.labels.nope}")
			reconcile()

			Expect(apimeta.FindStatusCondition(promise.Status.Conditions, resourceutil.ConfigureWorkflowCompletedCondition)).To(HaveField("Message",
				HavePrefix(`A manifests step has failed: config: manifests[0]: data.a: expression "self.metadata.labels.nope":`)))
			Expect(promise.Status.ObservedGeneration).To(Equal(promise.GetGeneration()))
			Expect(apimeta.IsStatusConditionTrue(promise.Status.Conditions, "Stalled")).To(BeTrue())
		})
	})

	When("the Promise has a manifests step", func() {
		const dependenciesWorkNamePattern = `^redis-dependencies-[0-9a-f]{10}$`

		writeManifestsStepAsV1 := func(namespaceName string, promiseSteps ...platformv1.Step) {
			GinkgoHelper()
			manifests := platformv1.Step{ID: "dependencies", Manifests: []runtime.RawExtension{{
				Raw: []byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"` + namespaceName + `"}}`),
			}}}
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			v1Promise := &platformv1.Promise{
				ObjectMeta: promise.ObjectMeta,
				Spec: platformv1.PromiseSpec{
					API:                  promise.Spec.API,
					DestinationSelectors: []platformv1.DestinationSelector{{MatchLabels: map[string]string{"env": "dev"}}},
					Promise:              platformv1.StepsSpec{Steps: append([]platformv1.Step{manifests}, promiseSteps...)},
				},
			}
			Expect(convertPromiseFromV1(v1Promise, promise)).To(Succeed())
			promise.SetGeneration(promise.GetGeneration() + 1)
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
		}

		promiseWorks := func() []platformv1alpha1.Work {
			GinkgoHelper()
			works := &platformv1alpha1.WorkList{}
			Expect(fakeK8sClient.List(ctx, works, client.MatchingLabels{platformv1alpha1.PromiseNameLabel: promise.GetName()})).To(Succeed())
			return works.Items
		}

		It("writes the manifests as one Work named after the Promise and the step", func() {
			writeManifestsStepAsV1("redis-operator", setupStep())
			reconcile()

			works := promiseWorks()
			Expect(works).To(HaveLen(1))
			work := works[0]
			Expect(work.Name).To(MatchRegexp(dependenciesWorkNamePattern))
			Expect(work.Namespace).To(Equal(platformv1alpha1.SystemNamespace))
			Expect(work.Labels).To(SatisfyAll(
				HaveKeyWithValue(platformv1alpha1.WorkTypeLabel, platformv1alpha1.WorkTypePromise),
				HaveKeyWithValue(platformv1alpha1.PipelineNameLabel, "dependencies"),
				HaveKeyWithValue(steps.StepLabel, "dependencies"),
			))
			Expect(work.Spec.PromiseName).To(Equal(promise.GetName()))
			Expect(work.Spec.WorkloadGroups).To(HaveLen(1))
			Expect(work.Spec.WorkloadGroups[0].DestinationSelectors).To(ConsistOf(SatisfyAll(
				HaveField("MatchLabels", Equal(map[string]string{"env": "dev"})),
				HaveField("Source", "promise"),
			)))
			Expect(inCompressedContents(work.Spec.WorkloadGroups[0].Workloads[0].Content, []byte("redis-operator"))).To(BeTrue())
		})

		It("records the manifests step as Succeeded with its Work, and runs only the pipeline step as a Job", func() {
			writeManifestsStepAsV1("redis-operator", setupStep())
			reconcile()

			Expect(promise.Status.Kratix.Steps).To(ContainElement(SatisfyAll(
				HaveField("ID", "dependencies"),
				HaveField("Hash", Not(BeEmpty())),
				HaveField("Pipeline", BeNil()),
				HaveField("Manifests.Work", promiseWorks()[0].Name),
				HaveField("Phase", platformv1alpha1.StepPhaseSucceeded),
			)))
			Expect(stepJobs()).To(ConsistOf(HaveField("Labels", HaveKeyWithValue(steps.StepLabel, stepID))))
		})

		It("becomes Ready once its Work is ready, when it is the only step", func() {
			writeManifestsStepAsV1("redis-operator")
			reconcile()

			Expect(apimeta.IsStatusConditionTrue(promise.Status.Conditions, resourceutil.ConfigureWorkflowCompletedCondition)).To(BeTrue())
			Expect(apimeta.IsStatusConditionTrue(promise.Status.Conditions, "Ready")).To(BeTrue())
		})

		It("updates the same Work when the manifests change", func() {
			writeManifestsStepAsV1("redis-operator")
			reconcile()
			firstHash := promise.Status.Kratix.Steps[0].Hash

			writeManifestsStepAsV1("redis-operator-v2")
			reconcile()

			works := promiseWorks()
			Expect(works).To(ConsistOf(HaveField("Name", MatchRegexp(dependenciesWorkNamePattern))))
			Expect(inCompressedContents(works[0].Spec.WorkloadGroups[0].Workloads[0].Content, []byte("redis-operator-v2"))).To(BeTrue())
			Expect(promise.Status.Kratix.Steps).To(ConsistOf(SatisfyAll(
				HaveField("Hash", Not(Equal(firstHash))),
				HaveField("Phase", platformv1alpha1.StepPhaseSucceeded),
			)))
		})

		It("deletes the step's Work once the step is removed", func() {
			writeManifestsStepAsV1("redis-operator", setupStep())
			reconcile()
			Expect(promiseWorks()).To(HaveLen(1))

			writePromiseAsV1(setupStep())
			reconcile()

			Expect(promiseWorks()).To(BeEmpty())
		})

		It("deletes the Work it wrote for spec.dependencies before it was written as v1", func() {
			staticDependencies := &platformv1alpha1.Work{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "redis-static-deps",
					Namespace: platformv1alpha1.SystemNamespace,
					Labels:    resourceutil.GetWorkLabels(promise.GetName(), "", "", "", platformv1alpha1.WorkTypeStaticDependency),
				},
			}
			Expect(fakeK8sClient.Create(ctx, staticDependencies)).To(Succeed())

			writeManifestsStepAsV1("redis-operator", setupStep())
			reconcile()

			Expect(promiseWorks()).To(ConsistOf(HaveField("Name", MatchRegexp(dependenciesWorkNamePattern))))
		})

		It("deletes its Work when the Promise is deleted", func() {
			writeManifestsStepAsV1("redis-operator")
			reconcile()
			Expect(promiseWorks()).To(HaveLen(1))

			Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
			reconcileDeleting()

			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(MatchError(ContainSubstring("not found")))
			Expect(promiseWorks()).To(BeEmpty())
		})

		It("keeps its Work until the delete step that needs it has finished, when the Promise is deleted", func() {
			step := setupStep()
			step.Needs = []string{"dependencies"}
			step.Pipeline.Delete = &platformv1alpha1.PipelineSpec{
				Containers: []platformv1alpha1.Container{{Name: "main", Image: deleteImage}},
			}
			writeManifestsStepAsV1("redis-operator", step)
			reconcile()
			finishJob(batchv1.JobComplete)
			reconcile()

			Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
			reconcileDeleting()

			Expect(jobsFor(platformv1alpha1.WorkflowActionDelete)).To(HaveLen(1))
			Expect(promiseWorks()).To(ConsistOf(HaveField("Name", MatchRegexp(dependenciesWorkNamePattern))))
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			Expect(promise.Status.Kratix.Steps).To(ContainElement(SatisfyAll(
				HaveField("ID", "dependencies"),
				HaveField("Phase", platformv1alpha1.StepPhasePending),
				HaveField("Message", "waiting for "+stepID),
			)))

			finishJobFor(platformv1alpha1.WorkflowActionDelete, batchv1.JobComplete)
			reconcileDeleting()

			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(MatchError(ContainSubstring("not found")))
			Expect(promiseWorks()).To(BeEmpty())
		})
	})

	When("a Promise with a delete step is deleted", func() {
		BeforeEach(func() {
			step := setupStep()
			step.Pipeline.Delete = &platformv1alpha1.PipelineSpec{
				Containers: []platformv1alpha1.Container{{Name: "main", Image: deleteImage}},
			}
			writePromiseAsV1(step)
			reconcile()
			finishJob(batchv1.JobComplete)
			reconcile()
			Expect(apimeta.IsStatusConditionTrue(promise.Status.Conditions, "Ready")).To(BeTrue())

			Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
			reconcileDeleting()
		})

		It("runs the delete step first, and keeps the Promise and its CRD while it runs", func() {
			Expect(jobsFor(platformv1alpha1.WorkflowActionDelete)).To(ConsistOf(SatisfyAll(
				HaveField("Labels", HaveKeyWithValue(steps.StepLabel, stepID)),
				HaveField("Labels", HaveKeyWithValue(platformv1alpha1.WorkflowTypeLabel, string(platformv1alpha1.WorkflowTypePromise))),
				HaveField("Spec.Template.Spec.InitContainers", ContainElement(HaveField("Image", deleteImage))),
			)))
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			Expect(apimeta.FindStatusCondition(promise.Status.Conditions, resourceutil.DeleteWorkflowCompletedCondition)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", resourceutil.PipelinesInProgressReason),
			))
			_, err := fakeApiExtensionsClient.CustomResourceDefinitions().Get(ctx, expectedCRDName, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
		})

		It("is gone, with its CRD and Jobs, once the delete step has finished", func() {
			finishJobFor(platformv1alpha1.WorkflowActionDelete, batchv1.JobComplete)
			reconcileDeleting()

			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(MatchError(ContainSubstring("not found")))
			_, err := fakeApiExtensionsClient.CustomResourceDefinitions().Get(ctx, expectedCRDName, metav1.GetOptions{})
			Expect(err).To(MatchError(ContainSubstring("not found")))
			Expect(stepJobs()).To(BeEmpty())
		})

		It("stays while the delete step has failed", func() {
			finishJobFor(platformv1alpha1.WorkflowActionDelete, batchv1.JobFailed)
			reconcileDeleting()

			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			Expect(apimeta.FindStatusCondition(promise.Status.Conditions, resourceutil.DeleteWorkflowCompletedCondition)).To(
				HaveField("Reason", resourceutil.DeleteWorkflowCompletedFailedReason))
		})
	})

	When("a Promise with a delete step and a request is deleted", func() {
		var request *unstructured.Unstructured

		BeforeEach(func() {
			step := setupStep()
			step.Pipeline.Delete = &platformv1alpha1.PipelineSpec{
				Containers: []platformv1alpha1.Container{{Name: "main", Image: deleteImage}},
			}
			writePromiseAsV1(step)
			reconcile()
			finishJob(batchv1.JobComplete)
			reconcile()

			request = createRequestOf("own", promise.GetName())
			request.SetFinalizers([]string{"kratix.io/steps-cleanup"})
			Expect(fakeK8sClient.Update(ctx, request)).To(Succeed())

			Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
			reconcileWhileItsRequestsAreDeleted()
		})

		It("waits for the request to go before running its delete step", func() {
			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(request), request)).To(Succeed())
			Expect(request.GetDeletionTimestamp()).NotTo(BeNil())
			Expect(jobsFor(platformv1alpha1.WorkflowActionDelete)).To(BeEmpty())

			request.SetFinalizers(nil)
			Expect(fakeK8sClient.Update(ctx, request)).To(Succeed())
			reconcileDeleting()

			Expect(jobsFor(platformv1alpha1.WorkflowActionDelete)).To(HaveLen(1))
		})
	})

	When("the Promise is deleted and another Promise has requests of the same kind", func() {
		It("deletes only its own requests", func() {
			writePromiseAsV1(setupStep())
			reconcile()
			finishJob(batchv1.JobComplete)
			reconcile()

			own := createRequestOf("own", promise.GetName())
			other := createRequestOf("other", "other-redis")

			Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
			reconcileDeleting()

			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(MatchError(ContainSubstring("not found")))
			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(own), own)).To(MatchError(ContainSubstring("not found")))
			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(other), other)).To(Succeed())
		})
	})
})
