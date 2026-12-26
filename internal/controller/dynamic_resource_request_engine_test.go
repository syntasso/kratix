package controller_test

import (
	"time"

	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/syntasso/kratix/api/conversion"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/controller"
	"github.com/syntasso/kratix/lib/resourceutil"
	"github.com/syntasso/kratix/lib/steps"
	"github.com/syntasso/kratix/lib/workflow"
)

var _ = Describe("DynamicResourceRequestController with a Promise written as v1", Label("v1"), func() {
	const (
		stepID      = "make-redis"
		stepImage   = "ghcr.io/syntasso/make-redis:v1"
		deleteImage = "ghcr.io/syntasso/remove-redis:v1"
	)

	var (
		reconciler              *controller.DynamicResourceRequestController
		resReq                  *unstructured.Unstructured
		workflowReconcileCalled bool
	)

	writePromiseAsV1 := func(deletePipeline *platformv1alpha1.PipelineSpec) {
		GinkgoHelper()
		Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(promise), promise)).To(Succeed())
		v1Promise := &platformv1.Promise{
			ObjectMeta: promise.ObjectMeta,
			Spec: platformv1.PromiseSpec{
				API: promise.Spec.API,
				Resource: platformv1.StepsSpec{Steps: []platformv1.Step{{
					ID: stepID,
					Pipeline: &platformv1.PipelineStep{
						Configure: &platformv1alpha1.PipelineSpec{
							Containers: []platformv1alpha1.Container{{Name: "main", Image: stepImage}},
						},
						Delete: deletePipeline,
					},
				}}},
			},
		}
		Expect(convertPromiseFromV1(v1Promise, promise)).To(Succeed())
		Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
		Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(promise), promise)).To(Succeed())
	}

	writeRequestStepsAsV1 := func(resourceSteps ...platformv1.Step) {
		GinkgoHelper()
		Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(promise), promise)).To(Succeed())
		v1Promise := &platformv1.Promise{
			ObjectMeta: promise.ObjectMeta,
			Spec: platformv1.PromiseSpec{
				API:                  promise.Spec.API,
				DestinationSelectors: []platformv1.DestinationSelector{{MatchLabels: map[string]string{"env": "dev"}}},
				Resource:             platformv1.StepsSpec{Steps: resourceSteps},
			},
		}
		Expect(convertPromiseFromV1(v1Promise, promise)).To(Succeed())
		Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
		Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(promise), promise)).To(Succeed())
	}

	stepJobs := func() []batchv1.Job {
		GinkgoHelper()
		jobs := &batchv1.JobList{}
		Expect(fakeK8sClient.List(ctx, jobs, client.HasLabels{steps.StepLabel})).To(Succeed())
		return jobs.Items
	}

	reconcile := func() {
		GinkgoHelper()
		_, err := t.reconcileUntilCompletion(reconciler, resReq)
		Expect(err).NotTo(HaveOccurred())
	}

	finishJob := func(conditionType batchv1.JobConditionType, message string) {
		GinkgoHelper()
		jobs := stepJobs()
		Expect(jobs).To(HaveLen(1))
		job := jobs[0]
		job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{
			Type:    conditionType,
			Status:  corev1.ConditionTrue,
			Message: message,
		})
		Expect(fakeK8sClient.Status().Update(ctx, &job)).To(Succeed())
	}

	latestRequest := func() *unstructured.Unstructured {
		GinkgoHelper()
		Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(resReq), resReq)).To(Succeed())
		return resReq
	}

	stepStatuses := func() []any {
		GinkgoHelper()
		entries, _, err := unstructured.NestedSlice(latestRequest().Object, "status", "kratix", "steps")
		Expect(err).NotTo(HaveOccurred())
		return entries
	}

	condition := func(conditionType string) *metav1.Condition {
		GinkgoHelper()
		return resourceutil.GetCondition(latestRequest(), conditionType)
	}

	createRequestWork := func() {
		GinkgoHelper()
		Expect(fakeK8sClient.Create(ctx, &platformv1alpha1.Work{ObjectMeta: metav1.ObjectMeta{
			Name:      "example-work",
			Namespace: resReq.GetNamespace(),
			Labels: map[string]string{
				platformv1alpha1.PromiseNameLabel:  promise.GetName(),
				platformv1alpha1.ResourceNameLabel: resReq.GetName(),
				platformv1alpha1.WorkTypeLabel:     platformv1alpha1.WorkTypeResource,
				platformv1alpha1.PipelineNameLabel: stepID,
			},
		}})).To(Succeed())
	}

	requestWorks := func() []platformv1alpha1.Work {
		GinkgoHelper()
		works := &platformv1alpha1.WorkList{}
		Expect(fakeK8sClient.List(ctx, works, client.MatchingLabels{platformv1alpha1.ResourceNameLabel: resReq.GetName()})).To(Succeed())
		return works.Items
	}

	bindingsOfRequest := func() []platformv1alpha1.ResourceBinding {
		GinkgoHelper()
		bindings := &platformv1alpha1.ResourceBindingList{}
		Expect(fakeK8sClient.List(ctx, bindings, client.MatchingLabels{platformv1alpha1.ResourceNameLabel: resReq.GetName()})).To(Succeed())
		return bindings.Items
	}

	createRunningStepJobOfSameNamedRequest := func(jobNamespace string, extraLabels map[string]string) {
		GinkgoHelper()
		jobLabels := map[string]string{
			platformv1alpha1.PromiseNameLabel:  promise.GetName(),
			platformv1alpha1.ResourceNameLabel: resReq.GetName(),
			platformv1alpha1.WorkflowTypeLabel: string(platformv1alpha1.WorkflowTypeResource),
			steps.StepLabel:                    stepID,
		}
		for key, value := range extraLabels {
			jobLabels[key] = value
		}
		Expect(fakeK8sClient.Create(ctx, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Name:      resReq.GetName() + "-" + stepID + "-other",
			Namespace: jobNamespace,
			Labels:    jobLabels,
		}})).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		promise = createPromise(promisePath)
		l = ctrl.Log.WithName("controllers").WithName("dynamic")

		workflowReconcileCalled = false
		controller.SetReconcileConfigureWorkflow(func(workflow.Opts) (bool, error) {
			workflowReconcileCalled = true
			return false, nil
		})
	})

	When("the Promise is written as v1", func() {
		BeforeEach(func() {
			writePromiseAsV1(nil)
			reconciler = newResourceRequestReconciler(events.NewFakeRecorder(1024))
			resReq = createResourceRequest()
			createPromiseRevision(fakeK8sClient, promise, "v1.0.0")
		})

		It("runs the step as a Job instead of the workflow", func() {
			reconcile()

			jobs := stepJobs()
			Expect(jobs).To(HaveLen(1))
			job := jobs[0]
			Expect(job.Labels).To(HaveKeyWithValue(steps.StepLabel, stepID))
			Expect(job.Name).To(HavePrefix(resReq.GetName() + "-" + stepID + "-"))
			Expect(job.Spec.Template.Spec.InitContainers).To(ContainElement(HaveField("Image", stepImage)))
			Expect(workflowReconcileCalled).To(BeFalse())
		})

		It("clears the run-from-start label the Promise sets, so the next Promise change reaches the request", func() {
			reconcile()
			labels := latestRequest().GetLabels()
			labels[resourceutil.WorkflowRunFromStartLabel] = "true"
			resReq.SetLabels(labels)
			Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())

			reconcile()

			Expect(latestRequest().GetLabels()).NotTo(HaveKey(resourceutil.WorkflowRunFromStartLabel))
			Expect(stepJobs()).To(HaveLen(1))
		})

		It("does not create a second Job when reconciled again", func() {
			reconcile()
			reconcile()

			Expect(stepJobs()).To(HaveLen(1))
		})

		It("records the step as Running while its Job runs", func() {
			reconcile()

			job := stepJobs()[0]
			Expect(stepStatuses()).To(ConsistOf(SatisfyAll(
				HaveKeyWithValue("id", stepID),
				HaveKeyWithValue("pipeline", HaveKeyWithValue("job", job.Name)),
				HaveKeyWithValue("phase", string(platformv1alpha1.StepPhaseRunning)),
				HaveKeyWithValue("hash", Not(BeEmpty())),
			)))
			Expect(condition(resourceutil.ConfigureWorkflowCompletedCondition)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", resourceutil.PipelinesInProgressReason),
			))
			Expect(latestRequest().Object["status"]).To(HaveKeyWithValue("observedGeneration", BeNumerically("==", resReq.GetGeneration())))
		})

		It("becomes Ready once the step's Job completes", func() {
			reconcile()
			finishJob(batchv1.JobComplete, "")
			reconcile()

			Expect(stepStatuses()).To(ConsistOf(HaveKeyWithValue("phase", string(platformv1alpha1.StepPhaseSucceeded))))
			Expect(condition(resourceutil.ConfigureWorkflowCompletedCondition)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Reason", resourceutil.PipelinesExecutedSuccessfully),
			))
			Expect(condition(resourceutil.ReadyCondition)).To(HaveField("Status", metav1.ConditionTrue))
			Expect(stepJobs()).To(HaveLen(1))
		})

		It("changes a Pending message to Resource requested once its steps succeed", func() {
			reconcile()
			request := latestRequest()
			Expect(unstructured.SetNestedField(request.Object, "Pending", "status", "message")).To(Succeed())
			Expect(fakeK8sClient.Status().Update(ctx, request)).To(Succeed())
			reconcile()
			Expect(latestRequest().Object["status"]).To(HaveKeyWithValue("message", "Pending"))

			finishJob(batchv1.JobComplete, "")
			reconcile()

			Expect(latestRequest().Object["status"]).To(HaveKeyWithValue("message", "Resource requested"))
		})

		It("is Stalled and not retried when the step's Job fails", func() {
			reconcile()
			finishJob(batchv1.JobFailed, "BackoffLimitExceeded")
			reconcile()

			Expect(stepStatuses()).To(ConsistOf(SatisfyAll(
				HaveKeyWithValue("phase", string(platformv1alpha1.StepPhaseFailed)),
				HaveKeyWithValue("message", ContainSubstring("BackoffLimitExceeded")),
			)))
			Expect(condition(resourceutil.ConfigureWorkflowCompletedCondition)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", resourceutil.ConfigureWorkflowCompletedFailedReason),
				HaveField("Message", "A Configure Pipeline has failed: "+stepID+": BackoffLimitExceeded"),
			))
			Expect(condition(resourceutil.ReadyCondition)).To(HaveField("Status", metav1.ConditionFalse))
			Expect(condition(resourceutil.StalledCondition)).To(HaveField("Status", metav1.ConditionTrue))
			Expect(stepJobs()).To(HaveLen(1))
		})

		It("does not mark the request for a rerun when the reconciliation interval passes", func() {
			reconcile()
			finishJob(batchv1.JobComplete, "")
			reconcile()

			request := latestRequest()
			setConfigureWorkflowStatus(request, metav1.ConditionTrue, time.Now().Add(-reconciler.ReconciliationInterval-time.Hour))
			Expect(fakeK8sClient.Status().Update(ctx, request)).To(Succeed())
			result, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

			Expect(latestRequest().GetLabels()).NotTo(HaveKey(resourceutil.ManualReconciliationLabel))
			Expect(stepJobs()).To(HaveLen(1))
		})

		It("gives each request its own Job", func() {
			other := resReq.DeepCopy()
			other.SetName(resReq.GetName() + "-other")
			other.SetResourceVersion("")
			other.SetUID("")
			other.Object["status"] = nil
			Expect(fakeK8sClient.Create(ctx, other)).To(Succeed())

			reconcile()
			_, err := t.reconcileUntilCompletion(reconciler, other)
			Expect(err).NotTo(HaveOccurred())

			jobs := stepJobs()
			Expect(jobs).To(HaveLen(2))
			Expect(jobs).To(ContainElements(
				HaveField("Labels", HaveKeyWithValue(platformv1alpha1.ResourceNameLabel, resReq.GetName())),
				HaveField("Labels", HaveKeyWithValue(platformv1alpha1.ResourceNameLabel, other.GetName())),
			))
		})

		It("returns the error when a Job cannot be created", func() {
			reconciler.Client = interceptor.NewClient(fakeK8sClient.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, isJob := obj.(*batchv1.Job); isJob {
						return errors.New("cannot create job")
					}
					return c.Create(ctx, obj, opts...)
				},
			})

			_, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(err).To(MatchError(ContainSubstring("cannot create job")))
		})

		It("gives the request one finalizer", func() {
			reconcile()

			Expect(latestRequest().GetFinalizers()).To(ConsistOf("kratix.io/steps-cleanup"))
		})

		It("waits for the step's running configure Job before deleting the request", func() {
			reconcile()
			createRequestWork()
			Expect(fakeK8sClient.Delete(ctx, latestRequest())).To(Succeed())
			reconcile()

			Expect(latestRequest().GetFinalizers()).To(ConsistOf("kratix.io/steps-cleanup"))
			Expect(requestWorks()).To(HaveLen(1))
			Expect(stepStatuses()).To(ConsistOf(SatisfyAll(
				HaveKeyWithValue("id", stepID),
				HaveKeyWithValue("phase", string(platformv1alpha1.StepPhasePending)),
			)))

			finishJob(batchv1.JobComplete, "")
			reconcile()

			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(resReq), resReq)).To(MatchError(ContainSubstring("not found")))
		})

		When("the request is deleted", func() {
			BeforeEach(func() {
				reconcile()
				Expect(stepJobs()).To(HaveLen(1))
				finishJob(batchv1.JobComplete, "")
				reconcile()
				createRequestWork()
				Expect(bindingsOfRequest()).To(HaveLen(1))
				Expect(fakeK8sClient.Delete(ctx, latestRequest())).To(Succeed())
			})

			It("removes the request's Jobs, Works and ResourceBinding, then the request", func() {
				reconcile()

				Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(resReq), resReq)).To(MatchError(ContainSubstring("not found")))
				Expect(stepJobs()).To(BeEmpty())
				Expect(requestWorks()).To(BeEmpty())
				Expect(bindingsOfRequest()).To(BeEmpty())
			})

			It("leaves the Jobs of a request with the same name in another namespace", func() {
				createRunningStepJobOfSameNamedRequest("other-namespace", nil)
				reconcile()

				Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(resReq), resReq)).To(MatchError(ContainSubstring("not found")))
				Expect(stepJobs()).To(ConsistOf(HaveField("Namespace", "other-namespace")))
			})
		})
	})

	When("the Promise runs request pipelines in a shared namespace", func() {
		const sharedNamespace = "request-pipelines"

		BeforeEach(func() {
			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(promise), promise)).To(Succeed())
			v1Promise := &platformv1.Promise{
				ObjectMeta: promise.ObjectMeta,
				Spec: platformv1.PromiseSpec{
					API: promise.Spec.API,
					Resource: platformv1.StepsSpec{
						StepDefaults: &platformv1.StepDefaults{
							Pipeline: &platformv1.PipelineDefaults{Namespace: sharedNamespace},
						},
						Steps: []platformv1.Step{{
							ID: stepID,
							Pipeline: &platformv1.PipelineStep{
								Configure: &platformv1alpha1.PipelineSpec{
									Containers: []platformv1alpha1.Container{{Name: "main", Image: stepImage}},
								},
							},
						}},
					},
				},
			}
			Expect(convertPromiseFromV1(v1Promise, promise)).To(Succeed())
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

			reconciler = newResourceRequestReconciler(events.NewFakeRecorder(1024))
			resReq = createResourceRequest()
			createPromiseRevision(fakeK8sClient, promise, "v1.0.0")
			createRunningStepJobOfSameNamedRequest(sharedNamespace, map[string]string{
				platformv1alpha1.ResourceNamespaceLabel: "team-b",
			})
		})

		It("runs its own step while a request with the same name from another namespace has a Job running", func() {
			reconcile()

			Expect(stepJobs()).To(HaveLen(2))
			Expect(stepJobs()).To(ContainElement(SatisfyAll(
				HaveField("Namespace", sharedNamespace),
				HaveField("Labels", HaveKeyWithValue(platformv1alpha1.ResourceNamespaceLabel, resReq.GetNamespace())),
			)))
		})

		It("leaves the other request's Job when the request is deleted", func() {
			reconcile()
			for _, job := range stepJobs() {
				if job.Labels[platformv1alpha1.ResourceNamespaceLabel] != resReq.GetNamespace() {
					continue
				}
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
				Expect(fakeK8sClient.Status().Update(ctx, &job)).To(Succeed())
			}
			reconcile()
			Expect(fakeK8sClient.Delete(ctx, latestRequest())).To(Succeed())
			reconcile()

			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(resReq), resReq)).To(MatchError(ContainSubstring("not found")))
			Expect(stepJobs()).To(ConsistOf(HaveField("Labels", HaveKeyWithValue(platformv1alpha1.ResourceNamespaceLabel, "team-b"))))
		})
	})

	When("the Promise is written as v1 with a delete pipeline", func() {
		BeforeEach(func() {
			writePromiseAsV1(&platformv1alpha1.PipelineSpec{
				Containers: []platformv1alpha1.Container{{Name: "main", Image: deleteImage}},
			})
			reconciler = newResourceRequestReconciler(events.NewFakeRecorder(1024))
			resReq = createResourceRequest()
			createPromiseRevision(fakeK8sClient, promise, "v1.0.0")

			reconcile()
			finishJob(batchv1.JobComplete, "")
			reconcile()
			createRequestWork()
			Expect(fakeK8sClient.Delete(ctx, latestRequest())).To(Succeed())
			reconcile()
		})

		deleteJobs := func() []batchv1.Job {
			GinkgoHelper()
			var found []batchv1.Job
			for _, job := range stepJobs() {
				if job.Labels[platformv1alpha1.WorkflowActionLabel] == string(platformv1alpha1.WorkflowActionDelete) {
					found = append(found, job)
				}
			}
			return found
		}

		finishDeleteJob := func(conditionType batchv1.JobConditionType) {
			GinkgoHelper()
			jobs := deleteJobs()
			Expect(jobs).To(HaveLen(1))
			job := jobs[0]
			job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{Type: conditionType, Status: corev1.ConditionTrue})
			Expect(fakeK8sClient.Status().Update(ctx, &job)).To(Succeed())
		}

		It("runs the delete pipeline first, and keeps the request and its Works while it runs", func() {
			Expect(deleteJobs()).To(ConsistOf(SatisfyAll(
				HaveField("Labels", HaveKeyWithValue(steps.StepLabel, stepID)),
				HaveField("Spec.Template.Spec.InitContainers", ContainElement(HaveField("Image", deleteImage))),
			)))
			Expect(latestRequest().GetFinalizers()).To(ConsistOf("kratix.io/steps-cleanup"))
			Expect(requestWorks()).To(HaveLen(1))
			Expect(condition(resourceutil.DeleteWorkflowCompletedCondition)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", resourceutil.PipelinesInProgressReason),
			))
		})

		It("keeps the Work of a step no longer in the Promise until every step has gone, then removes it", func() {
			Expect(fakeK8sClient.Create(ctx, &platformv1alpha1.Work{ObjectMeta: metav1.ObjectMeta{
				Name:      "work-of-a-removed-step",
				Namespace: resReq.GetNamespace(),
				Labels: map[string]string{
					platformv1alpha1.PromiseNameLabel:  promise.GetName(),
					platformv1alpha1.ResourceNameLabel: resReq.GetName(),
					platformv1alpha1.WorkTypeLabel:     platformv1alpha1.WorkTypeResource,
					platformv1alpha1.PipelineNameLabel: "removed-step",
				},
			}})).To(Succeed())
			reconcile()

			Expect(requestWorks()).To(ConsistOf(HaveField("Name", "example-work"), HaveField("Name", "work-of-a-removed-step")))

			finishDeleteJob(batchv1.JobComplete)
			reconcile()

			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(resReq), resReq)).To(MatchError(ContainSubstring("not found")))
			Expect(requestWorks()).To(BeEmpty())
		})

		It("removes everything and then the request once the delete pipeline has finished", func() {
			finishDeleteJob(batchv1.JobComplete)
			reconcile()

			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(resReq), resReq)).To(MatchError(ContainSubstring("not found")))
			Expect(stepJobs()).To(BeEmpty())
			Expect(requestWorks()).To(BeEmpty())
			Expect(bindingsOfRequest()).To(BeEmpty())
		})

		It("keeps the request when the delete pipeline fails", func() {
			finishDeleteJob(batchv1.JobFailed)
			reconcile()

			Expect(latestRequest().GetFinalizers()).To(ConsistOf("kratix.io/steps-cleanup"))
			Expect(requestWorks()).To(HaveLen(1))
			Expect(condition(resourceutil.DeleteWorkflowCompletedCondition)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", resourceutil.DeleteWorkflowCompletedFailedReason),
			))
			Expect(deleteJobs()).To(HaveLen(1))
		})
	})

	When("a request manifests step reads the request", func() {
		changeRequestSize := func(size string) {
			GinkgoHelper()
			request := latestRequest()
			if size == "" {
				unstructured.RemoveNestedField(request.Object, "spec", "size")
			} else {
				Expect(unstructured.SetNestedField(request.Object, size, "spec", "size")).To(Succeed())
			}
			request.SetGeneration(request.GetGeneration() + 1)
			Expect(fakeK8sClient.Update(ctx, request)).To(Succeed())
		}

		workContains := func(text string) bool {
			GinkgoHelper()
			works := requestWorks()
			Expect(works).To(HaveLen(1))
			return inCompressedContents(works[0].Spec.WorkloadGroups[0].Workloads[0].Content, []byte(text))
		}

		BeforeEach(func() {
			writeRequestStepsAsV1(platformv1.Step{ID: "config", Manifests: []runtime.RawExtension{{
				Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"redis-config"},"data":{"size":"${self.spec.size}"}}`),
			}}})
			reconciler = newResourceRequestReconciler(events.NewFakeRecorder(1024))
			resReq = createResourceRequest()
			createPromiseRevision(fakeK8sClient, promise, "v1.0.0")
			changeRequestSize("large")
			reconcile()
			Expect(workContains("size: large")).To(BeTrue())
		})

		It("is Stalled for the new generation, and keeps the previous Work, when a changed request makes the step fail", func() {
			changeRequestSize("")
			reconcile()

			Expect(condition(resourceutil.StalledCondition)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionTrue),
				HaveField("ObservedGeneration", resReq.GetGeneration()),
				HaveField("Message", HavePrefix("A manifests step has failed: config: ")),
			))
			Expect(latestRequest().Object["status"]).To(HaveKeyWithValue("observedGeneration", BeNumerically("==", resReq.GetGeneration())))
			Expect(workContains("size: large")).To(BeTrue())
		})

		It("says it is waiting, for the new generation, when a changed Promise reads a status field that isn't set", func() {
			writeRequestStepsAsV1(platformv1.Step{ID: "config", Manifests: []runtime.RawExtension{{
				Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"redis-config"},"data":{"host":"${self.status.host}"}}`),
			}}})
			changeRequestSize("small")
			reconcile()

			Expect(stepStatuses()).To(ConsistOf(HaveKeyWithValue("message", "waiting for self.status.host")))
			Expect(latestRequest().Object["status"]).To(HaveKeyWithValue("observedGeneration", BeNumerically("==", resReq.GetGeneration())))
			Expect(condition(resourceutil.ReconcilingCondition)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionTrue), HaveField("Reason", "WorkflowRunning"),
			))
		})

		It("recovers once the expression can be evaluated", func() {
			changeRequestSize("")
			reconcile()
			changeRequestSize("small")
			reconcile()

			Expect(condition(resourceutil.StalledCondition)).To(HaveField("Status", metav1.ConditionFalse))
			Expect(condition(resourceutil.ConfigureWorkflowCompletedCondition)).To(HaveField("Status", metav1.ConditionTrue))
			Expect(workContains("size: small")).To(BeTrue())
		})
	})

	When("the Promise has a request manifests step", func() {
		const manifestsStepID = "config"

		configMapName := "redis-config"

		writeManifestsStepAsV1 := func(withManifestsStep bool) {
			GinkgoHelper()
			resourceSteps := []platformv1.Step{{ID: stepID, Pipeline: &platformv1.PipelineStep{
				Configure: &platformv1alpha1.PipelineSpec{Containers: []platformv1alpha1.Container{{Name: "main", Image: stepImage}}},
			}}}
			if withManifestsStep {
				resourceSteps = append(resourceSteps, platformv1.Step{ID: manifestsStepID, Manifests: []runtime.RawExtension{{
					Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"` + configMapName + `"}}`),
				}}})
			}
			writeRequestStepsAsV1(resourceSteps...)
		}

		BeforeEach(func() {
			configMapName = "redis-config"
			writeManifestsStepAsV1(true)
			reconciler = newResourceRequestReconciler(events.NewFakeRecorder(1024))
			resReq = createResourceRequest()
			createPromiseRevision(fakeK8sClient, promise, "v1.0.0")
			reconcile()
		})

		It("writes the manifests as one Work named after the Promise, the request and the step", func() {
			works := requestWorks()
			Expect(works).To(HaveLen(1))
			work := works[0]
			Expect(work.Name).To(MatchRegexp(`^%s-%s-%s-[0-9a-f]{10}$`, promise.GetName(), resReq.GetName(), manifestsStepID))
			Expect(work.Namespace).To(Equal(resReq.GetNamespace()))
			Expect(work.Labels).To(SatisfyAll(
				HaveKeyWithValue(platformv1alpha1.PromiseNameLabel, promise.GetName()),
				HaveKeyWithValue(platformv1alpha1.ResourceNameLabel, resReq.GetName()),
				HaveKeyWithValue(platformv1alpha1.WorkTypeLabel, platformv1alpha1.WorkTypeResource),
				HaveKeyWithValue(platformv1alpha1.PipelineNameLabel, manifestsStepID),
				HaveKeyWithValue(steps.StepLabel, manifestsStepID),
			))
			Expect(work.Spec.PromiseName).To(Equal(promise.GetName()))
			Expect(work.Spec.ResourceName).To(Equal(resReq.GetName()))
			Expect(work.Spec.WorkloadGroups).To(HaveLen(1))
			Expect(work.Spec.WorkloadGroups[0].DestinationSelectors).To(ConsistOf(SatisfyAll(
				HaveField("MatchLabels", Equal(map[string]string{"env": "dev"})),
				HaveField("Source", "promise"),
			)))
			Expect(inCompressedContents(work.Spec.WorkloadGroups[0].Workloads[0].Content, []byte("redis-config"))).To(BeTrue())
		})

		It("records the manifests step as Succeeded with its Work, and runs the pipeline step alongside it", func() {
			Expect(stepStatuses()).To(ContainElement(SatisfyAll(
				HaveKeyWithValue("id", manifestsStepID),
				HaveKeyWithValue("phase", string(platformv1alpha1.StepPhaseSucceeded)),
				HaveKeyWithValue("hash", Not(BeEmpty())),
				Not(HaveKey("pipeline")),
				HaveKeyWithValue("manifests", HaveKeyWithValue("work", requestWorks()[0].Name)),
			)))
			Expect(stepJobs()).To(ConsistOf(HaveField("Labels", HaveKeyWithValue(steps.StepLabel, stepID))))
		})

		It("updates the same Work when the manifests change", func() {
			workNameBefore := requestWorks()[0].Name
			configMapName = "redis-config-v2"
			writeManifestsStepAsV1(true)
			reconcile()

			works := requestWorks()
			Expect(works).To(ConsistOf(HaveField("Name", workNameBefore)))
			Expect(inCompressedContents(works[0].Spec.WorkloadGroups[0].Workloads[0].Content, []byte("redis-config-v2"))).To(BeTrue())
		})

		It("deletes the step's Work once the step is removed", func() {
			writeManifestsStepAsV1(false)
			reconcile()

			Expect(requestWorks()).To(BeEmpty())
		})

		It("removes the step's Work when the request is deleted", func() {
			finishJob(batchv1.JobComplete, "")
			reconcile()
			Expect(fakeK8sClient.Delete(ctx, latestRequest())).To(Succeed())
			reconcile()

			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(resReq), resReq)).To(MatchError(ContainSubstring("not found")))
			Expect(requestWorks()).To(BeEmpty())
		})
	})

	When("the Promise has no pipeline steps for its requests", func() {
		requestSteps := func(resourceSteps ...platformv1.Step) {
			GinkgoHelper()
			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(promise), promise)).To(Succeed())
			Expect(convertPromiseFromV1(&platformv1.Promise{
				ObjectMeta: promise.ObjectMeta,
				Spec:       platformv1.PromiseSpec{API: promise.Spec.API, Resource: platformv1.StepsSpec{Steps: resourceSteps}},
			}, promise)).To(Succeed())
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
			reconciler = newResourceRequestReconciler(events.NewFakeRecorder(1024))
			resReq = createResourceRequest()
			createPromiseRevision(fakeK8sClient, promise, "v1.0.0")
			reconcile()
		}

		manifestsStep := platformv1.Step{ID: "config", Manifests: []runtime.RawExtension{{
			Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"redis-config"}}`),
		}}}

		setWorkReadyCondition := func(status metav1.ConditionStatus, message string) {
			GinkgoHelper()
			works := requestWorks()
			Expect(works).To(HaveLen(1))
			works[0].Status.Conditions = []metav1.Condition{{
				Type: "Ready", Status: status, Reason: message, Message: message, LastTransitionTime: metav1.Now(),
			}}
			Expect(fakeK8sClient.Status().Update(ctx, &works[0])).To(Succeed())
		}

		It("becomes Ready once the manifests step's Work is ready", func() {
			requestSteps(manifestsStep)
			Expect(condition(resourceutil.ReadyCondition)).To(HaveField("Status", metav1.ConditionFalse))

			setWorkReadyCondition(metav1.ConditionTrue, "Ready")
			reconcile()

			Expect(condition(resourceutil.ReadyCondition)).To(HaveField("Status", metav1.ConditionTrue))
		})

		It("is Stalled when the manifests step's Work fails", func() {
			requestSteps(manifestsStep)

			setWorkReadyCondition(metav1.ConditionFalse, "Failing")
			reconcile()

			Expect(condition(resourceutil.StalledCondition)).To(HaveField("Status", metav1.ConditionTrue))
		})

		It("becomes Ready when the Promise has no steps at all", func() {
			requestSteps()

			Expect(requestWorks()).To(BeEmpty())
			Expect(condition(resourceutil.ReadyCondition)).To(HaveField("Status", metav1.ConditionTrue))
		})
	})

	When("the Promise's steps need each other", func() {
		pipelineStep := func(id string, needs ...string) platformv1.Step {
			return platformv1.Step{ID: id, Needs: needs, Pipeline: &platformv1.PipelineStep{
				Configure: &platformv1alpha1.PipelineSpec{Containers: []platformv1alpha1.Container{{Name: "main", Image: stepImage}}},
			}}
		}

		writeStepsAsV1 := func(resourceSteps ...platformv1.Step) {
			GinkgoHelper()
			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(promise), promise)).To(Succeed())
			v1Promise := &platformv1.Promise{
				ObjectMeta: promise.ObjectMeta,
				Spec: platformv1.PromiseSpec{
					API:      promise.Spec.API,
					Resource: platformv1.StepsSpec{Steps: resourceSteps},
				},
			}
			Expect(convertPromiseFromV1(v1Promise, promise)).To(Succeed())
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(promise), promise)).To(Succeed())
		}

		BeforeEach(func() {
			writeStepsAsV1(pipelineStep("network"), pipelineStep("db", "network"))
			reconciler = newResourceRequestReconciler(events.NewFakeRecorder(1024))
			resReq = createResourceRequest()
			createPromiseRevision(fakeK8sClient, promise, "v1.0.0")
			reconcile()
		})

		It("runs only the step that needs nothing, and lists the waiting step as Pending", func() {
			Expect(stepJobs()).To(ConsistOf(HaveField("Labels", HaveKeyWithValue(steps.StepLabel, "network"))))
			Expect(stepStatuses()).To(ContainElement(SatisfyAll(
				HaveKeyWithValue("id", "db"),
				HaveKeyWithValue("phase", string(platformv1alpha1.StepPhasePending)),
				HaveKeyWithValue("message", "waiting for network"),
			)))
		})

		It("runs the waiting step once the step it needs has succeeded", func() {
			finishJob(batchv1.JobComplete, "")
			reconcile()

			Expect(stepJobs()).To(ConsistOf(
				HaveField("Labels", HaveKeyWithValue(steps.StepLabel, "network")),
				HaveField("Labels", HaveKeyWithValue(steps.StepLabel, "db")),
			))
		})

		It("keeps the waiting step Pending, and names the failed step, when the step it needs fails", func() {
			finishJob(batchv1.JobFailed, "network is down")
			reconcile()

			Expect(stepJobs()).To(HaveLen(1))
			Expect(stepStatuses()).To(ContainElement(SatisfyAll(
				HaveKeyWithValue("id", "db"),
				HaveKeyWithValue("phase", string(platformv1alpha1.StepPhasePending)),
			)))
			Expect(condition(resourceutil.ConfigureWorkflowCompletedCondition)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Message", ContainSubstring("network: network is down")),
			))
		})

		It("marks the configure workflow as completed once every step is removed", func() {
			finishJob(batchv1.JobFailed, "network is down")
			reconcile()

			writeStepsAsV1()
			reconcile()

			Expect(latestRequest().Object).NotTo(HaveKeyWithValue("status", HaveKeyWithValue("kratix", HaveKey("steps"))))
			Expect(condition(resourceutil.ConfigureWorkflowCompletedCondition)).To(HaveField("Status", metav1.ConditionTrue))
		})

		When("a pipeline step that wrote a Work is removed from the Promise", func() {
			createWork := func(name string, extraLabels map[string]string) {
				GinkgoHelper()
				workLabels := map[string]string{
					platformv1alpha1.PromiseNameLabel:  promise.GetName(),
					platformv1alpha1.ResourceNameLabel: resReq.GetName(),
					platformv1alpha1.WorkTypeLabel:     platformv1alpha1.WorkTypeResource,
				}
				for key, value := range extraLabels {
					workLabels[key] = value
				}
				Expect(fakeK8sClient.Create(ctx, &platformv1alpha1.Work{ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: resReq.GetNamespace(),
					Labels:    workLabels,
				}})).To(Succeed())
			}

			BeforeEach(func() {
				createWork("work-of-network", map[string]string{platformv1alpha1.PipelineNameLabel: "network"})
				createWork("work-of-db", map[string]string{platformv1alpha1.PipelineNameLabel: "db"})
				writeStepsAsV1(pipelineStep("network"))
				reconcile()
			})

			It("keeps the removed step's Work while a step still runs", func() {
				Expect(requestWorks()).To(ConsistOf(HaveField("Name", "work-of-network"), HaveField("Name", "work-of-db")))
			})

			It("removes the removed step's Work once every step has succeeded", func() {
				finishJob(batchv1.JobComplete, "")
				reconcile()

				Expect(requestWorks()).To(ConsistOf(HaveField("Name", "work-of-network")))
			})

			It("keeps the dry-run summary Work once every step has succeeded", func() {
				createWork("dry-run-summary", map[string]string{
					platformv1alpha1.DryRunLabel:        "true",
					platformv1alpha1.DryRunSummaryLabel: "true",
				})
				finishJob(batchv1.JobComplete, "")
				reconcile()

				Expect(requestWorks()).To(ConsistOf(HaveField("Name", "work-of-network"), HaveField("Name", "dry-run-summary")))
			})
		})
	})

	When("the Promise's steps with delete pipelines need each other, and the request is deleted", func() {
		stepWithDeletePipeline := func(id string, needs ...string) platformv1.Step {
			return platformv1.Step{ID: id, Needs: needs, Pipeline: &platformv1.PipelineStep{
				Configure: &platformv1alpha1.PipelineSpec{Containers: []platformv1alpha1.Container{{Name: "main", Image: stepImage}}},
				Delete:    &platformv1alpha1.PipelineSpec{Containers: []platformv1alpha1.Container{{Name: "main", Image: deleteImage}}},
			}}
		}

		finishJobOfStep := func(stepID string, action platformv1alpha1.Action) {
			GinkgoHelper()
			for _, job := range stepJobs() {
				if job.Labels[steps.StepLabel] != stepID || job.Labels[platformv1alpha1.WorkflowActionLabel] != string(action) {
					continue
				}
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
				Expect(fakeK8sClient.Status().Update(ctx, &job)).To(Succeed())
				return
			}
			Fail("no " + string(action) + " Job for step " + stepID)
		}

		deleteJobsOfSteps := func() []string {
			GinkgoHelper()
			var stepIDs []string
			for _, job := range stepJobs() {
				if job.Labels[platformv1alpha1.WorkflowActionLabel] == string(platformv1alpha1.WorkflowActionDelete) {
					stepIDs = append(stepIDs, job.Labels[steps.StepLabel])
				}
			}
			return stepIDs
		}

		BeforeEach(func() {
			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(promise), promise)).To(Succeed())
			v1Promise := &platformv1.Promise{
				ObjectMeta: promise.ObjectMeta,
				Spec: platformv1.PromiseSpec{
					API:      promise.Spec.API,
					Resource: platformv1.StepsSpec{Steps: []platformv1.Step{stepWithDeletePipeline("network"), stepWithDeletePipeline("db", "network")}},
				},
			}
			Expect(convertPromiseFromV1(v1Promise, promise)).To(Succeed())
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

			reconciler = newResourceRequestReconciler(events.NewFakeRecorder(1024))
			resReq = createResourceRequest()
			createPromiseRevision(fakeK8sClient, promise, "v1.0.0")
			reconcile()
			finishJobOfStep("network", platformv1alpha1.WorkflowActionConfigure)
			reconcile()
			finishJobOfStep("db", platformv1alpha1.WorkflowActionConfigure)
			reconcile()

			Expect(fakeK8sClient.Delete(ctx, latestRequest())).To(Succeed())
			reconcile()
		})

		It("runs db step's delete pipeline first, and keeps network waiting for it", func() {
			Expect(deleteJobsOfSteps()).To(ConsistOf("db"))
			Expect(stepStatuses()).To(HaveExactElements(
				SatisfyAll(HaveKeyWithValue("id", "db"), HaveKeyWithValue("phase", string(platformv1alpha1.StepPhaseRunning))),
				SatisfyAll(
					HaveKeyWithValue("id", "network"),
					HaveKeyWithValue("phase", string(platformv1alpha1.StepPhasePending)),
					HaveKeyWithValue("message", "waiting for db"),
				),
			))
		})

		It("runs network step's delete pipeline once db's has finished, then removes the request", func() {
			finishJobOfStep("db", platformv1alpha1.WorkflowActionDelete)
			reconcile()

			Expect(deleteJobsOfSteps()).To(ConsistOf("db", "network"))
			Expect(latestRequest().GetFinalizers()).To(ConsistOf("kratix.io/steps-cleanup"))

			finishJobOfStep("network", platformv1alpha1.WorkflowActionDelete)
			reconcile()

			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(resReq), resReq)).To(MatchError(ContainSubstring("not found")))
		})
	})

	When("a request has the workflow finalizers and its Promise is re-applied as v1", func() {
		BeforeEach(func() {
			reconciler = newResourceRequestReconciler(events.NewFakeRecorder(1024))
			resReq = createResourceRequest()
			createPromiseRevision(fakeK8sClient, promise, "v1.0.0")
			reconcile()
			Expect(latestRequest().GetFinalizers()).To(ContainElements(
				"kratix.io/work-cleanup", "kratix.io/workflows-cleanup", "kratix.io/resource-binding-cleanup",
			))

			writePromiseAsV1(nil)
			createRequestWork()
			Expect(fakeK8sClient.Delete(ctx, latestRequest())).To(Succeed())
		})

		It("cleans up through the engine and clears every finalizer", func() {
			reconcile()

			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(resReq), resReq)).To(MatchError(ContainSubstring("not found")))
			Expect(requestWorks()).To(BeEmpty())
			Expect(bindingsOfRequest()).To(BeEmpty())
		})
	})

	When("the Promise is not written as v1", func() {
		BeforeEach(func() {
			reconciler = newResourceRequestReconciler(events.NewFakeRecorder(1024))
			resReq = createResourceRequest()
			createPromiseRevision(fakeK8sClient, promise, "v1.0.0")
		})

		It("runs the workflow", func() {
			reconcile()

			Expect(workflowReconcileCalled).To(BeTrue())
			Expect(stepJobs()).To(BeEmpty())
		})
	})
})

func convertPromiseFromV1(src *platformv1.Promise, dst *platformv1alpha1.Promise) error {
	promiseScheme := runtime.NewScheme()
	if err := platformv1alpha1.AddToScheme(promiseScheme); err != nil {
		return err
	}
	if err := platformv1.AddToScheme(promiseScheme); err != nil {
		return err
	}
	converter, err := conversion.NewPromiseConverter()(promiseScheme)
	if err != nil {
		return err
	}
	src = src.DeepCopy()
	src.TypeMeta = metav1.TypeMeta{APIVersion: platformv1.SchemeGroupVersion.String(), Kind: "Promise"}
	dst.TypeMeta = metav1.TypeMeta{APIVersion: platformv1alpha1.GroupVersion.String(), Kind: "Promise"}
	return converter.ConvertObject(context.Background(), src, dst)
}
