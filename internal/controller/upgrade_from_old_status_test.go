package controller_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/controller"
	"github.com/syntasso/kratix/internal/controller/controllerfakes"
	"github.com/syntasso/kratix/internal/ptr"
	"github.com/syntasso/kratix/lib/resourceutil"
	"github.com/syntasso/kratix/lib/workflow"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllerConfig "sigs.k8s.io/controller-runtime/pkg/config"
)

var _ = Describe("Upgrading from a status written by an older Kratix", func() {
	aMinuteAgo := func() string {
		return time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	}

	oldKratixCondition := func(conditionType, status, reason, message string) map[string]any {
		return map[string]any{
			"type":               conditionType,
			"status":             status,
			"reason":             reason,
			"message":            message,
			"lastTransitionTime": aMinuteAgo(),
		}
	}

	listAllJobs := func() []batchv1.Job {
		GinkgoHelper()
		jobs := &batchv1.JobList{}
		Expect(fakeK8sClient.List(ctx, jobs)).To(Succeed())
		return jobs.Items
	}

	Describe("resource requests", func() {
		var (
			requestReconciler *controller.DynamicResourceRequestController
			request           *unstructured.Unstructured
			requestName       client.ObjectKey
			configurePipeline v1alpha1.PipelineJobResources
		)

		BeforeEach(func() {
			ctx = context.Background()
			promise = createPromise(promisePath)
			rrGVK, rrCRD, err := promise.GetAPI()
			Expect(err).NotTo(HaveOccurred())

			l = ctrl.Log.WithName("controllers").WithName("dynamic")
			requestReconciler = &controller.DynamicResourceRequestController{
				CanCreateResources:     ptr.True(),
				Client:                 fakeK8sClient,
				Scheme:                 scheme.Scheme,
				GVK:                    rrGVK,
				CRD:                    rrCRD,
				PromiseIdentifier:      promise.GetName(),
				Log:                    l,
				UID:                    "1234abcd",
				ReconciliationInterval: controller.DefaultReconciliationInterval,
				ReconcileAfterFailure:  true,
				NumberOfJobsToKeep:     5,
				EventRecorder:          events.NewFakeRecorder(1024),
			}
			createPromiseRevision(fakeK8sClient, promise, "v1.0.0")

			request = createResourceRequest()
			requestName = client.ObjectKeyFromObject(request)
			request.SetLabels(map[string]string{v1alpha1.PromiseNameLabel: promise.GetName()})
			Expect(fakeK8sClient.Update(ctx, request)).To(Succeed())

			pipelines, err := promise.GenerateResourcePipelines(v1alpha1.WorkflowActionConfigure, request, "v1.0.0", false, l)
			Expect(err).NotTo(HaveOccurred())
			Expect(pipelines).To(HaveLen(1))
			configurePipeline = pipelines[0]

			controller.SetReconcileConfigureWorkflow(workflow.ReconcileConfigure)
		})

		oldPipelineStatus := func(phase string) []any {
			return []any{map[string]any{
				"name":               configurePipeline.Name,
				"phase":              phase,
				"job":                configurePipeline.Job.Name,
				"hash":               configurePipeline.Job.Labels[v1alpha1.KratixResourceHashLabel],
				"lastTransitionTime": aMinuteAgo(),
			}}
		}

		writeOldKratixStatus := func(status map[string]any) {
			GinkgoHelper()
			Expect(fakeK8sClient.Get(ctx, requestName, request)).To(Succeed())
			request.Object["status"] = status
			Expect(fakeK8sClient.Status().Update(ctx, request)).To(Succeed())
		}

		healthyOldKratixStatus := func(extraConditions ...map[string]any) map[string]any {
			conditions := []any{
				oldKratixCondition("ConfigureWorkflowCompleted", "True", "PipelinesExecutedSuccessfully", "Pipelines completed"),
				oldKratixCondition("Reconciled", "True", "Reconciled", "Reconciled"),
				oldKratixCondition("WorksSucceeded", "True", "WorksSucceeded", "All works associated with this resource are ready"),
			}
			for _, condition := range extraConditions {
				conditions = append(conditions, condition)
			}
			return map[string]any{
				"message":            "Resource requested",
				"observedGeneration": int64(1),
				"conditions":         conditions,
				"kratix": map[string]any{
					"workflows": map[string]any{
						"configure": map[string]any{"pipelines": oldPipelineStatus(v1alpha1.WorkflowPhaseSucceeded)},
					},
				},
			}
		}

		createWorkForRequest := func(readyStatus metav1.ConditionStatus, readyMessage string) {
			GinkgoHelper()
			work := &v1alpha1.Work{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "upgrade-test-work",
					Namespace: request.GetNamespace(),
					Labels: map[string]string{
						v1alpha1.PromiseNameLabel:  promise.GetName(),
						v1alpha1.ResourceNameLabel: request.GetName(),
						v1alpha1.WorkTypeLabel:     v1alpha1.WorkTypeResource,
						v1alpha1.PipelineNameLabel: configurePipeline.Name,
					},
				},
			}
			Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
			work.Status.Conditions = []metav1.Condition{{
				Type:               "Ready",
				Status:             readyStatus,
				Reason:             "Test",
				Message:            readyMessage,
				LastTransitionTime: metav1.Now(),
			}}
			Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())
		}

		reconcileRequest := func() *unstructured.Unstructured {
			GinkgoHelper()
			_, err := t.reconcileUntilCompletion(requestReconciler, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeK8sClient.Get(ctx, requestName, request)).To(Succeed())
			return request
		}

		When("the request was healthy", func() {
			BeforeEach(func() {
				writeOldKratixStatus(healthyOldKratixStatus())
				createWorkForRequest(metav1.ConditionTrue, "Ready")
			})

			It("is Ready at its generation without running the pipeline again", func() {
				updated := reconcileRequest()

				Expect(resourceutil.GetCondition(updated, "Ready")).To(SatisfyAll(
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", "ReconciliationSucceeded"),
					HaveField("ObservedGeneration", int64(1)),
				))
				Expect(resourceutil.GetCondition(updated, "Reconciling").Status).To(Equal(metav1.ConditionFalse))
				Expect(resourceutil.GetCondition(updated, "Stalled").Status).To(Equal(metav1.ConditionFalse))
				Expect(listAllJobs()).To(BeEmpty())
			})
		})

		When("the last configure pipeline failed", func() {
			BeforeEach(func() {
				writeOldKratixStatus(map[string]any{
					"message": "Pending",
					"conditions": []any{
						oldKratixCondition("ConfigureWorkflowCompleted", "False", "ConfigureWorkflowFailed", "A Configure Pipeline has failed: first-pipeline"),
						oldKratixCondition("Reconciled", "False", "ConfigureWorkflowFailed", "Failing"),
					},
					"kratix": map[string]any{
						"workflows": map[string]any{
							"configure": map[string]any{"pipelines": oldPipelineStatus(v1alpha1.WorkflowPhaseFailed)},
						},
					},
				})
			})

			It("is Stalled, naming the pipeline, at its generation without running the pipeline again", func() {
				updated := reconcileRequest()

				Expect(resourceutil.GetCondition(updated, "Stalled")).To(SatisfyAll(
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", "ConfigureWorkflowFailed"),
					HaveField("Message", ContainSubstring("first-pipeline")),
				))
				Expect(resourceutil.GetCondition(updated, "Ready").Status).To(Equal(metav1.ConditionFalse))
				Expect(resourceutil.GetCondition(updated, "Reconciling").Status).To(Equal(metav1.ConditionFalse))
				Expect(resourceutil.GetObservedGeneration(updated)).To(Equal(int64(1)))
				Expect(listAllJobs()).To(BeEmpty())
			})
		})

		When("the configure pipeline was still running", func() {
			var runningJob *batchv1.Job

			BeforeEach(func() {
				writeOldKratixStatus(map[string]any{
					"message": "Pending",
					"conditions": []any{
						oldKratixCondition("ConfigureWorkflowCompleted", "False", "PipelinesInProgress", "Pipelines are still in progress"),
						oldKratixCondition("Reconciled", "Unknown", "WorkflowPending", "Pending"),
					},
					"kratix": map[string]any{
						"workflows": map[string]any{
							"configure": map[string]any{"pipelines": oldPipelineStatus(v1alpha1.WorkflowPhaseRunning)},
						},
					},
				})

				runningJob = configurePipeline.Job.DeepCopy()
				runningJob.Status = batchv1.JobStatus{Active: 1}
				Expect(fakeK8sClient.Create(ctx, runningJob)).To(Succeed())
			})

			It("is Reconciling while the pipeline runs", func() {
				updated := reconcileRequest()

				Expect(resourceutil.GetCondition(updated, "Reconciling").Status).To(Equal(metav1.ConditionTrue))
				Expect(resourceutil.GetCondition(updated, "Ready").Status).To(Equal(metav1.ConditionFalse))
				Expect(resourceutil.GetCondition(updated, "Stalled").Status).To(Equal(metav1.ConditionFalse))
			})

			It("is Ready once the pipeline completes, without starting another pipeline", func() {
				reconcileRequest()

				setConfigureWorkflowStatus(request, metav1.ConditionTrue)
				Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(runningJob), runningJob)).To(Succeed())
				runningJob.Status = batchv1.JobStatus{
					Succeeded:  1,
					Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: v1.ConditionTrue}},
				}
				Expect(fakeK8sClient.Status().Update(ctx, runningJob)).To(Succeed())
				createWorkForRequest(metav1.ConditionTrue, "Ready")

				updated := reconcileRequest()

				Expect(resourceutil.GetCondition(updated, "Ready")).To(SatisfyAll(
					HaveField("Status", metav1.ConditionTrue),
					HaveField("ObservedGeneration", int64(1)),
				))
				Expect(resourceutil.GetObservedGeneration(updated)).To(Equal(int64(1)))
				Expect(listAllJobs()).To(HaveLen(1))
			})
		})

		When("the request was paused", func() {
			BeforeEach(func() {
				status := healthyOldKratixStatus()
				status["conditions"] = []any{
					oldKratixCondition("ConfigureWorkflowCompleted", "True", "PipelinesExecutedSuccessfully", "Pipelines completed"),
					oldKratixCondition("Reconciled", "Unknown", "PausedReconciliation", "Paused"),
					oldKratixCondition("WorksSucceeded", "True", "WorksSucceeded", "All works associated with this resource are ready"),
				}
				writeOldKratixStatus(status)
				createWorkForRequest(metav1.ConditionTrue, "Ready")

				Expect(fakeK8sClient.Get(ctx, requestName, request)).To(Succeed())
				request.SetLabels(map[string]string{
					v1alpha1.PromiseNameLabel: promise.GetName(),
					"kratix.io/paused":        "true",
				})
				Expect(fakeK8sClient.Update(ctx, request)).To(Succeed())
			})

			It("is Reconciling because it is paused", func() {
				updated := reconcileRequest()

				Expect(resourceutil.GetCondition(updated, "Reconciling")).To(SatisfyAll(
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", "Paused"),
				))
				Expect(resourceutil.GetCondition(updated, "Ready").Status).To(Equal(metav1.ConditionFalse))
				Expect(listAllJobs()).To(BeEmpty())
			})
		})

		When("the request's Works were failing", func() {
			BeforeEach(func() {
				status := healthyOldKratixStatus()
				status["conditions"] = []any{
					oldKratixCondition("ConfigureWorkflowCompleted", "True", "PipelinesExecutedSuccessfully", "Pipelines completed"),
					oldKratixCondition("Reconciled", "False", "WorksFailing", "Failing"),
					oldKratixCondition("WorksSucceeded", "False", "WorksFailing", "Some works associated with this resource failed: [upgrade-test-work]"),
				}
				writeOldKratixStatus(status)
				createWorkForRequest(metav1.ConditionFalse, "Failing")
			})

			It("is Stalled", func() {
				updated := reconcileRequest()

				Expect(resourceutil.GetCondition(updated, "Stalled")).To(SatisfyAll(
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", "WorksFailing"),
				))
				Expect(resourceutil.GetCondition(updated, "Ready").Status).To(Equal(metav1.ConditionFalse))
				Expect(listAllJobs()).To(BeEmpty())
			})
		})

		When("a pipeline wrote its own Ready condition", func() {
			BeforeEach(func() {
				pipelineReady := oldKratixCondition("Ready", "False", "DatabaseStarting", "The database is starting")
				writeOldKratixStatus(healthyOldKratixStatus(pipelineReady))
				createWorkForRequest(metav1.ConditionTrue, "Ready")
			})

			It("replaces it with the Ready condition Kratix works out", func() {
				updated := reconcileRequest()

				Expect(resourceutil.GetCondition(updated, "Ready")).To(SatisfyAll(
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", "ReconciliationSucceeded"),
					HaveField("ObservedGeneration", int64(1)),
				))
			})
		})

		When("the conditions have a severity and the old order", func() {
			BeforeEach(func() {
				status := healthyOldKratixStatus()
				databaseCondition := oldKratixCondition("DatabaseAvailable", "False", "Starting", "The database is starting")
				databaseCondition["severity"] = "Warning"
				status["conditions"] = []any{
					oldKratixCondition("ConfigureWorkflowCompleted", "True", "PipelinesExecutedSuccessfully", "Pipelines completed"),
					databaseCondition,
					oldKratixCondition("Reconciled", "True", "Reconciled", "Reconciled"),
					oldKratixCondition("WorksSucceeded", "True", "WorksSucceeded", "All works associated with this resource are ready"),
				}
				writeOldKratixStatus(status)
				createWorkForRequest(metav1.ConditionTrue, "Ready")
			})

			It("reads them and keeps them as they were", func() {
				updated := reconcileRequest()

				Expect(resourceutil.GetCondition(updated, "Ready").Status).To(Equal(metav1.ConditionTrue))

				conditions, _, err := unstructured.NestedSlice(updated.Object, "status", "conditions")
				Expect(err).NotTo(HaveOccurred())
				var conditionTypes []any
				for _, condition := range conditions {
					conditionTypes = append(conditionTypes, condition.(map[string]any)["type"])
				}
				Expect(conditionTypes[:4]).To(Equal([]any{"ConfigureWorkflowCompleted", "DatabaseAvailable", "Reconciled", "WorksSucceeded"}))
				Expect(conditions[1]).To(SatisfyAll(
					HaveKeyWithValue("severity", "Warning"),
					HaveKeyWithValue("status", "False"),
					HaveKeyWithValue("reason", "Starting"),
					HaveKeyWithValue("message", "The database is starting"),
				))
			})
		})
	})

	Describe("Promises", func() {
		var (
			promiseReconciler *controller.PromiseReconciler
			existingRequest   *unstructured.Unstructured
		)

		BeforeEach(func() {
			ctx = context.Background()
			promiseResourceName = "redis"
			expectedCRDName = promiseResourceName + "." + promiseGroup
			l = ctrl.Log.WithName("controllers").WithName("Promise")

			manager := &controllerfakes.FakeManager{}
			manager.GetControllerOptionsReturns(controllerConfig.Controller{SkipNameValidation: ptr.True()})
			manager.GetCacheReturns(&informertest.FakeInformers{Scheme: scheme.Scheme})
			promiseReconciler = &controller.PromiseReconciler{
				Client:                 fakeK8sClient,
				ApiextensionsClient:    fakeApiExtensionsClient,
				Log:                    l,
				Manager:                manager,
				ReconciliationInterval: controller.DefaultReconciliationInterval,
				ReconcileAfterFailure:  true,
				EventRecorder:          events.NewFakeRecorder(1024),
			}

			promise = createPromise(promiseWithWorkflowPath)
			existingRequest = createRedisRequest("existing")
		})

		setPromiseGeneration := func(generation int64) {
			GinkgoHelper()
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			promise.SetGeneration(generation)
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
		}

		oldPromisePipelineStatus := func(firstPipelinePhase string) []v1alpha1.WorkflowPipelineStatus {
			GinkgoHelper()
			pipelines, err := promise.GeneratePromisePipelines(v1alpha1.WorkflowActionConfigure, l)
			Expect(err).NotTo(HaveOccurred())
			Expect(pipelines).To(HaveLen(2))

			secondPipelinePhase := v1alpha1.WorkflowPhaseSucceeded
			if firstPipelinePhase != v1alpha1.WorkflowPhaseSucceeded {
				secondPipelinePhase = v1alpha1.WorkflowPhasePending
			}
			return []v1alpha1.WorkflowPipelineStatus{
				{
					Name:               pipelines[0].Name,
					Phase:              firstPipelinePhase,
					Job:                pipelines[0].Job.Name,
					Hash:               pipelines[0].Job.Labels[v1alpha1.KratixResourceHashLabel],
					LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Minute)),
				},
				{
					Name:               pipelines[1].Name,
					Phase:              secondPipelinePhase,
					Job:                pipelines[1].Job.Name,
					Hash:               pipelines[1].Job.Labels[v1alpha1.KratixResourceHashLabel],
					LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Minute)),
				},
			}
		}

		oldPromiseCondition := func(conditionType string, status metav1.ConditionStatus, reason, message string) metav1.Condition {
			return metav1.Condition{
				Type:               conditionType,
				Status:             status,
				Reason:             reason,
				Message:            message,
				LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Minute)),
			}
		}

		writeAvailableOldKratixStatus := func(observedGeneration int64) {
			GinkgoHelper()
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			promise.Status = v1alpha1.PromiseStatus{
				Status:             v1alpha1.PromiseStatusAvailable,
				ObservedGeneration: observedGeneration,
				Conditions: []metav1.Condition{
					oldPromiseCondition("Available", metav1.ConditionTrue, "PromiseAvailable", "Ready to fulfil resource requests"),
					oldPromiseCondition("ConfigureWorkflowCompleted", metav1.ConditionTrue, "PipelinesExecutedSuccessfully", "Pipelines completed"),
					oldPromiseCondition("Reconciled", metav1.ConditionTrue, "Reconciled", "Reconciled"),
					oldPromiseCondition("WorksSucceeded", metav1.ConditionTrue, "WorksSucceeded", "All works associated with this promise are ready"),
				},
				Kratix: v1alpha1.KratixPromiseStatus{
					Status:    v1alpha1.PromiseStatusAvailable,
					Workflows: v1alpha1.WorkflowStatuses{"configure": {Pipelines: oldPromisePipelineStatus(v1alpha1.WorkflowPhaseSucceeded)}},
				},
			}
			Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())
		}

		writeFailedOldKratixStatus := func() {
			GinkgoHelper()
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			promise.Status = v1alpha1.PromiseStatus{
				Status: v1alpha1.PromiseStatusUnavailable,
				Conditions: []metav1.Condition{
					oldPromiseCondition("Available", metav1.ConditionFalse, "PromiseUnavailable", "Cannot fulfil resource requests"),
					oldPromiseCondition("ConfigureWorkflowCompleted", metav1.ConditionFalse, "ConfigureWorkflowFailed", "A Configure Pipeline has failed: first-pipeline"),
					oldPromiseCondition("Reconciled", metav1.ConditionFalse, "ConfigureWorkflowFailed", "Failing"),
				},
				Kratix: v1alpha1.KratixPromiseStatus{
					Status:    v1alpha1.PromiseStatusUnavailable,
					Workflows: v1alpha1.WorkflowStatuses{"configure": {Pipelines: oldPromisePipelineStatus(v1alpha1.WorkflowPhaseFailed)}},
				},
			}
			Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())
		}

		reconcilePromise := func() *v1alpha1.Promise {
			GinkgoHelper()
			_, err := t.reconcileUntilCompletion(promiseReconciler, promise, &opts{
				funcs: []func(client.Object) error{autoMarkCRDAsEstablished, markAllWorksAsReady},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			return promise
		}

		expectPromiseToBeReady := func(updated *v1alpha1.Promise) {
			GinkgoHelper()
			ready := apimeta.FindStatusCondition(updated.Status.Conditions, "Ready")
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			Expect(ready.ObservedGeneration).To(Equal(updated.GetGeneration()))
			Expect(apimeta.IsStatusConditionFalse(updated.Status.Conditions, "Reconciling")).To(BeTrue())
			Expect(apimeta.IsStatusConditionFalse(updated.Status.Conditions, "Stalled")).To(BeTrue())
		}

		When("the Promise was available at generation 1 and its observed generation was never written", func() {
			BeforeEach(func() {
				setPromiseGeneration(1)
				writeAvailableOldKratixStatus(0)
				setReconcileConfigureWorkflowToReturnFinished()
			})

			It("is Ready, does not run its requests again and records the generation its requests were reconciled for", func() {
				updated := reconcilePromise()

				expectPromiseToBeReady(updated)
				Expect(redisRequestLabels(existingRequest)).NotTo(HaveKey(resourceutil.WorkflowRunFromStartLabel))
				Expect(updated.Status.Kratix.ResourcesLastReconciledAtGeneration).To(Equal(int64(1)))
			})
		})

		When("the Promise was available and had observed its latest generation", func() {
			BeforeEach(func() {
				setPromiseGeneration(3)
				writeAvailableOldKratixStatus(3)
				setReconcileConfigureWorkflowToReturnFinished()
			})

			It("is Ready and does not run its requests again", func() {
				updated := reconcilePromise()

				expectPromiseToBeReady(updated)
				Expect(redisRequestLabels(existingRequest)).NotTo(HaveKey(resourceutil.WorkflowRunFromStartLabel))
				Expect(updated.Status.Kratix.ResourcesLastReconciledAtGeneration).To(Equal(int64(3)))
			})
		})

		When("the Promise spec changed just before the upgrade", func() {
			BeforeEach(func() {
				setPromiseGeneration(3)
				writeAvailableOldKratixStatus(2)
				setReconcileConfigureWorkflowToReturnFinished()
			})

			It("runs its requests again once, as the older Kratix would have done", func() {
				updated := reconcilePromise()

				expectPromiseToBeReady(updated)
				Expect(redisRequestLabels(existingRequest)).To(HaveKeyWithValue(resourceutil.WorkflowRunFromStartLabel, "true"))
				Expect(updated.Status.Kratix.ResourcesLastReconciledAtGeneration).To(Equal(int64(3)))
			})
		})

		When("the Promise configure workflow had failed at generation 1", func() {
			BeforeEach(func() {
				setPromiseGeneration(1)
				writeFailedOldKratixStatus()
				controller.SetReconcileConfigureWorkflow(workflow.ReconcileConfigure)
			})

			It("is Stalled, naming the pipeline, without running the pipeline again", func() {
				updated := reconcilePromise()

				stalled := apimeta.FindStatusCondition(updated.Status.Conditions, "Stalled")
				Expect(stalled).NotTo(BeNil())
				Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
				Expect(stalled.Reason).To(Equal("ConfigureWorkflowFailed"))
				Expect(stalled.Message).To(ContainSubstring("first-pipeline"))
				Expect(apimeta.IsStatusConditionFalse(updated.Status.Conditions, "Ready")).To(BeTrue())
				Expect(apimeta.IsStatusConditionFalse(updated.Status.Conditions, "Reconciling")).To(BeTrue())
				Expect(updated.Status.ObservedGeneration).To(Equal(int64(1)))
				Expect(listAllJobs()).To(BeEmpty())
			})
		})
	})
})
