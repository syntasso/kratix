package controller_test

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gstruct"
	"github.com/syntasso/kratix/internal/controller"
	"github.com/syntasso/kratix/internal/ptr"
	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/lib/objectutil"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/resourceutil"
	"github.com/syntasso/kratix/lib/workflow"
)

var _ = Describe("DynamicResourceRequestController", func() {
	var (
		reconciler          *controller.DynamicResourceRequestController
		resReq              *unstructured.Unstructured
		resReqNameNamespace types.NamespacedName
		startTime           time.Time
		eventRecorder       *events.FakeRecorder
	)

	BeforeEach(func() {
		startTime = time.Now().Add(-time.Minute)
		ctx = context.Background()
		promise = createPromise(promisePath)

		rrGVK, rrCRD, err := promise.GetAPI()
		Expect(err).ToNot(HaveOccurred())

		l = ctrl.Log.WithName("controllers").WithName("dynamic")

		eventRecorder = events.NewFakeRecorder(1024)

		reconciler = &controller.DynamicResourceRequestController{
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
			EventRecorder:          eventRecorder,
		}

		resReq = createResourceRequest()
		resReqNameNamespace = client.ObjectKeyFromObject(resReq)
		createPromiseRevision(fakeK8sClient, promise, "v1.0.0")
	})

	When("resource is being created", func() {
		// TODO: remove soon, once users have upgraded to per-version pipeline RBAC.
		// TODO: remove soon, once users have upgraded to per-version pipeline RBAC.
		It("removes the destination selectors ConfigMap without a promise version label for a request on a versioned promise", func() {
			unversionedConfigMap := func(namespace string) *v1.ConfigMap {
				return &v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
					Name:      "destination-selectors-" + promise.GetName(),
					Namespace: namespace,
					Labels:    map[string]string{"kratix.io/promise-name": promise.GetName()},
				}}
			}
			inRequestNamespace := unversionedConfigMap(resReq.GetNamespace())
			promiseWorkflows := unversionedConfigMap(v1alpha1.SystemNamespace)
			Expect(fakeK8sClient.Create(ctx, inRequestNamespace)).To(Succeed())
			Expect(fakeK8sClient.Create(ctx, promiseWorkflows)).To(Succeed())

			_, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(err).NotTo(HaveOccurred())

			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(inRequestNamespace), inRequestNamespace)).To(
				MatchError(ContainSubstring("not found")))
			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(promiseWorkflows), promiseWorkflows)).To(Succeed())
		})

		It("removes pipeline RBAC without a promise version label for a request on a versioned promise", func() {
			unversionedSA := &v1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
				Name:      "redis-resource-configure-first-pipeline",
				Namespace: resReq.GetNamespace(),
				Labels:    map[string]string{"kratix.io/promise-name": promise.GetName()},
			}}
			Expect(fakeK8sClient.Create(ctx, unversionedSA)).To(Succeed())

			_, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(err).NotTo(HaveOccurred())

			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(unversionedSA), unversionedSA)).To(
				MatchError(ContainSubstring("not found")))
		})

		It("re-reconciles until completion", func() {
			result, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

			versionLabels := map[string]string{
				"kratix.io/promise-name":    promise.GetName(),
				"kratix.io/promise-version": "v1.0.0",
			}

			resources := reconcileConfigureOptsArg.Resources[0].GetObjects()
			var sa *v1.ServiceAccount
			By("creating a service account for the pipeline's promise version", func() {
				Expect(resources[0]).To(BeAssignableToTypeOf(&v1.ServiceAccount{}))
				sa = resources[0].(*v1.ServiceAccount)
				Expect(sa.GetName()).To(MatchRegexp(`^redis-resource-configure-first-pipeline-\w{5}$`))
				Expect(sa.GetLabels()).To(Equal(versionLabels))
			})

			var role *rbacv1.Role
			By("creating a role for the pipeline service account", func() {
				Expect(resources[2]).To(BeAssignableToTypeOf(&rbacv1.Role{}))
				role = resources[2].(*rbacv1.Role)
				Expect(role.GetLabels()).To(Equal(versionLabels))
				Expect(role.Rules).To(ConsistOf(
					rbacv1.PolicyRule{
						Verbs:     []string{"get", "list", "update", "create", "patch"},
						APIGroups: []string{promiseGroup},
						Resources: []string{"redis", "redis/status"},
					},
					rbacv1.PolicyRule{
						Verbs:     []string{"*"},
						APIGroups: []string{"platform.kratix.io"},
						Resources: []string{"works"},
					},
				))
			})

			By("associating the new role with the new service account", func() {
				Expect(resources[3]).To(BeAssignableToTypeOf(&rbacv1.RoleBinding{}))
				binding := resources[3].(*rbacv1.RoleBinding)
				Expect(binding.RoleRef.Name).To(Equal(role.GetName()))
				Expect(binding.Subjects).To(HaveLen(1))
				Expect(binding.Subjects[0]).To(Equal(rbacv1.Subject{
					Kind:      "ServiceAccount",
					Namespace: resReq.GetNamespace(),
					Name:      sa.GetName(),
				}))
				Expect(binding.GetLabels()).To(Equal(versionLabels))
			})

			By("creating a config map with the promise version's scheduling in it", func() {
				Expect(resources[1]).To(BeAssignableToTypeOf(&v1.ConfigMap{}))
				configMap := resources[1].(*v1.ConfigMap)
				Expect(configMap.GetName()).To(MatchRegexp(`^destination-selectors-` + promise.GetName() + `-\w{5}$`))
				Expect(configMap.GetNamespace()).To(Equal("default"))
				Expect(configMap.GetLabels()).To(Equal(versionLabels))
				Expect(configMap.Data).To(HaveKey("destinationSelectors"))
				space := regexp.MustCompile(`\s+`)
				destinationSelectors := space.ReplaceAllString(configMap.Data["destinationSelectors"], " ")
				Expect(strings.TrimSpace(destinationSelectors)).To(Equal(`- matchlabels: environment: dev source: promise`))
			})

			By("not requeuing, since the controller is watching the job", func() {
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))
			})

			By("finishing the creation once the job is finished", func() {
				setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
				setReconcileConfigureWorkflowToReturnFinished()
				result, err = t.reconcileUntilCompletion(reconciler, resReq)

				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
			})

			By("setting the finalizers on the resource", func() {
				Expect(resReq.GetFinalizers()).To(ConsistOf(
					"kratix.io/work-cleanup",
					"kratix.io/workflows-cleanup",
					"kratix.io/delete-workflows",
					"kratix.io/resource-binding-cleanup",
				))
			})

			By("setting the labels on the resource", func() {
				Expect(resReq.GetLabels()).To(Equal(
					map[string]string{
						"kratix.io/promise-name": promise.GetName(),
						"non-kratix-label":       "true",
					},
				))
			})

			By("setting the observedGeneration in the resource status", func() {
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				status := resReq.Object["status"]
				Expect(status).NotTo(BeNil())
				statusMap := status.(map[string]interface{})
				Expect(statusMap["observedGeneration"]).To(Equal(int64(1)))
			})

			By("setting the lastSuccessfulConfigureWorkflowTime in the resource status", func() {
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				configuredWorkflowTime := resourceutil.GetKratixWorkflowsStatus(resReq, "lastSuccessfulConfigureWorkflowTime")
				lastSuccessfulConfigureWorkflowTime, err := time.Parse(time.RFC3339, configuredWorkflowTime)
				Expect(err).NotTo(HaveOccurred())
				Expect(lastSuccessfulConfigureWorkflowTime).To(BeTemporally(">", startTime))
			})

			By("setting the right status.conditions", func() {
				worksCondition := resourceutil.GetCondition(resReq, resourceutil.WorksSucceededCondition)
				Expect(worksCondition).NotTo(BeNil())
				Expect(string(worksCondition.Status)).To(Equal("True"))
				Expect(worksCondition.Reason).To(Equal("WorksSucceeded"))
				Expect(worksCondition.Message).To(ContainSubstring("All works associated with this resource are ready"))

				condition := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
				Expect(condition).NotTo(BeNil())
				Expect(string(condition.Status)).To(Equal("True"))
				Expect(condition.Reason).To(Equal("Reconciled"))
				Expect(condition.Message).To(ContainSubstring("Reconciled"))
			})

			By("publishing events", func() {
				events := aggregateEvents(eventRecorder.Events)
				Expect(events).To(SatisfyAll(
					ContainSubstring("Normal WorksSucceeded All works associated with this resource are ready"),
					ContainSubstring("Normal ReconcileSucceeded Successfully reconciled"),
				))
			})
		})

		When("CanCreateResources is set to false", func() {
			BeforeEach(func() {
				canCreate := false
				reconciler.CanCreateResources = &canCreate
			})

			It("sets the status of resource request to pending", func() {
				_, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).To(MatchError("reconcile loop detected"))
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				status := resReq.Object["status"]
				statusMap := status.(map[string]interface{})
				Expect(statusMap["message"].(string)).To(Equal("Pending"))
			})
		})

		When("the promise Available condition is False", func() {
			BeforeEach(func() {
				reconcileConfigureOptsArg = workflow.Opts{}
				Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(promise), promise)).To(Succeed())
				promise.Status.Conditions = append(promise.Status.Conditions, metav1.Condition{
					Type:               v1alpha1.PromiseAvailableConditionType,
					Status:             metav1.ConditionFalse,
					Reason:             "PromiseUnavailable",
					Message:            "Cannot fulfil resource requests",
					LastTransitionTime: metav1.Now(),
				})
				Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())
			})

			It("sets the resource request status to pending without triggering workflows", func() {
				_, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).To(MatchError("reconcile loop detected"))
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				Expect(resourceutil.IsPromiseMarkedAsUnavailable(resReq)).To(BeTrue())
				Expect(reconcileConfigureOptsArg.Resources).To(BeEmpty())
			})

			When("the promise becomes available again", func() {
				BeforeEach(func() {
					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).To(MatchError("reconcile loop detected"))

					reconcileConfigureOptsArg = workflow.Opts{}

					Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(promise), promise)).To(Succeed())
					promise.Status.Conditions = []metav1.Condition{
						{
							Type:               v1alpha1.PromiseAvailableConditionType,
							Status:             metav1.ConditionTrue,
							Reason:             "PromiseAvailable",
							Message:            "Ready to fulfil resource requests",
							LastTransitionTime: metav1.Now(),
						},
					}
					Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())
				})

				It("clears the pending status on the resource request and triggers the configure workflow", func() {
					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
					Expect(resourceutil.IsPromiseMarkedAsUnavailable(resReq)).To(BeFalse())
					Expect(reconcileConfigureOptsArg.Resources).NotTo(BeEmpty())
				})
			})
		})
	})

	When("the promise is being deleted", func() {
		BeforeEach(func() {
			setReconcileConfigureWorkflowToReturnFinished()
			_, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(err).NotTo(HaveOccurred())

			Expect(fakeK8sClient.Get(ctx, types.NamespacedName{Name: promise.GetName()}, promise)).To(Succeed())
			promise.SetFinalizers(append(promise.GetFinalizers(), "kratix.io/test-finalizer"))
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
			Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
		})

		It("skips the configure workflow", func() {
			reconcileConfigureOptsArg = workflow.Opts{}
			_, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(err).NotTo(HaveOccurred())
			Expect(reconcileConfigureOptsArg.Resources).To(BeEmpty())
		})
	})

	When("resource is being deleted", func() {
		BeforeEach(func() {
			setReconcileConfigureWorkflowToReturnFinished()
			result, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
			Expect(resReq.GetFinalizers()).To(ConsistOf(
				"kratix.io/work-cleanup",
				"kratix.io/workflows-cleanup",
				"kratix.io/delete-workflows",
				"kratix.io/resource-binding-cleanup",
			))
			Expect(fakeK8sClient.Delete(ctx, resReq)).To(Succeed())
			_, err = t.reconcileUntilCompletion(reconciler, resReq)
			Expect(err).To(MatchError("reconcile loop detected"))
		})

		It("re-reconciles until completion", func() {
			setReconcileDeleteWorkflowToReturnFinished(resReq)
			result, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(MatchError(ContainSubstring("not found")))

			jobs := &batchv1.JobList{}
			works := &v1alpha1.WorkList{}
			Expect(fakeK8sClient.List(ctx, works)).To(Succeed())
			Expect(fakeK8sClient.List(ctx, jobs)).To(Succeed())
			Expect(works.Items).To(BeEmpty())
			Expect(jobs.Items).To(BeEmpty())
		})

		Describe("while its Works wait for their removal to be delivered", func() {
			createRemainingWork := func(placements ...v1alpha1.WorkPlacementWriteStatus) {
				GinkgoHelper()
				remaining := &v1alpha1.Work{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "remaining-work",
						Namespace:  resReq.GetNamespace(),
						Finalizers: []string{"kratix.io/work-cleanup"},
						Labels: map[string]string{
							v1alpha1.PromiseNameLabel:  promise.GetName(),
							v1alpha1.ResourceNameLabel: resReq.GetName(),
						},
					},
				}
				Expect(fakeK8sClient.Create(ctx, remaining)).To(Succeed())
				remaining.Status.WorkPlacementStatuses = placements
				Expect(fakeK8sClient.Status().Update(ctx, remaining)).To(Succeed())
			}

			reconcileDeletion := func() ctrl.Result {
				GinkgoHelper()
				setReconcileDeleteWorkflowToReturnFinished(resReq)
				result, err := t.reconcileUntilCompletion(reconciler, resReq, &opts{requeueExpected: true})
				Expect(err).NotTo(HaveOccurred())
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				Expect(resReq.GetFinalizers()).To(ContainElement("kratix.io/work-cleanup"))
				return result
			}

			It("says the removal is waiting for approval and checks again slowly", func() {
				createRemainingWork(v1alpha1.WorkPlacementWriteStatus{
					Name: "remaining-work-a", Destination: "prod", Status: "Unknown",
					Reason: v1alpha1.WorkloadsAwaitingDeliveryReason, Message: "Waiting for approval to remove: https://github.com/acme/platform-repo/pull/123",
				})

				result := reconcileDeletion()

				reconciled := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
				Expect(reconciled).NotTo(BeNil())
				Expect(reconciled.Status).To(Equal(metav1.ConditionUnknown))
				Expect(string(reconciled.Reason)).To(Equal("WorksAwaitingDelivery"))
				Expect(reconciled.Message).To(Equal("Waiting for approval to remove: https://github.com/acme/platform-repo/pull/123"))
				Expect(result.RequeueAfter).To(Equal(time.Minute))
			})

			It("says the removal was rejected", func() {
				rejection := "Removal rejected; the workloads are still on prod. Rejected in https://github.com/acme/platform-repo/pull/123: \"" +
					strings.Repeat("x", 200) + "\""
				createRemainingWork(v1alpha1.WorkPlacementWriteStatus{
					Name: "remaining-work-a", Destination: "prod", Status: "False",
					Reason: v1alpha1.WorkloadsRejectedReason, Message: rejection,
				})

				reconcileDeletion()

				reconciled := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
				Expect(reconciled).NotTo(BeNil())
				Expect(reconciled.Status).To(Equal(metav1.ConditionFalse))
				Expect(string(reconciled.Reason)).To(Equal("WorksRejected"))
				Expect(reconciled.Message).To(HavePrefix("Removal rejected; the workloads are still on prod."))
			})

			failRemainingWorkWrite := func() {
				GinkgoHelper()
				remaining := &v1alpha1.Work{}
				Expect(fakeK8sClient.Get(ctx, types.NamespacedName{Name: "remaining-work", Namespace: resReq.GetNamespace()}, remaining)).To(Succeed())
				apiMeta.SetStatusCondition(&remaining.Status.Conditions, metav1.Condition{
					Type: v1alpha1.WriteSucceededConditionType, Status: metav1.ConditionFalse,
					Reason: v1alpha1.WorkplacementsFailingReason, Message: "prod: host down",
				})
				Expect(fakeK8sClient.Status().Update(ctx, remaining)).To(Succeed())
			}

			expectWorksFailing := func() {
				GinkgoHelper()
				reconciled := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
				Expect(reconciled).NotTo(BeNil())
				Expect(reconciled.Status).To(Equal(metav1.ConditionFalse))
				Expect(string(reconciled.Reason)).To(Equal("WorksFailing"))
			}

			It("says the Works are failing when one failed to write while a removal waits for approval", func() {
				createRemainingWork(
					v1alpha1.WorkPlacementWriteStatus{
						Name: "remaining-work-a", Destination: "prod", Status: "Unknown",
						Reason: v1alpha1.WorkloadsAwaitingDeliveryReason, Message: "Waiting for approval to remove: u",
					},
					v1alpha1.WorkPlacementWriteStatus{
						Name: "remaining-work-b", Destination: "dev", Status: "False",
						Reason: "WorkloadsFailedWrite", Message: "host down",
					},
				)
				failRemainingWorkWrite()

				result := reconcileDeletion()

				expectWorksFailing()
				Expect(result.RequeueAfter).To(Equal(time.Minute))
			})

			It("says the Works are failing when one failed to write while a removal was rejected", func() {
				createRemainingWork(
					v1alpha1.WorkPlacementWriteStatus{
						Name: "remaining-work-a", Destination: "prod", Status: "False",
						Reason: v1alpha1.WorkloadsRejectedReason, Message: "Removal rejected; the workloads are still on prod.",
					},
					v1alpha1.WorkPlacementWriteStatus{
						Name: "remaining-work-b", Destination: "dev", Status: "False",
						Reason: "WorkloadsFailedWrite", Message: "host down",
					},
				)
				failRemainingWorkWrite()

				reconcileDeletion()

				expectWorksFailing()
			})

			It("says the Works are failing when a removal failed to deliver", func() {
				createRemainingWork(v1alpha1.WorkPlacementWriteStatus{
					Name: "remaining-work-a", Destination: "prod", Status: "False",
					Reason: "WorkloadsFailedWrite", Message: "host down",
				})
				failRemainingWorkWrite()

				result := reconcileDeletion()

				expectWorksFailing()
				Expect(result.RequeueAfter).To(Equal(time.Minute))
			})

			It("leaves Reconciled alone when no Work is waiting on a delivery", func() {
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				before := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
				createRemainingWork(v1alpha1.WorkPlacementWriteStatus{
					Name: "remaining-work-a", Destination: "prod", Status: "True",
					Reason: "WorkloadsWrittenToStateStore", Message: "Workloads written to State Store",
				})

				result := reconcileDeletion()

				Expect(resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)).To(Equal(before))
				Expect(result.RequeueAfter).To(Equal(5 * time.Second))
			})
		})

		When("the delete pipeline is suspended with a retryAfter interval that has elapsed", func() {
			BeforeEach(func() {
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

				labels := resReq.GetLabels()
				labels[v1alpha1.WorkflowSuspendedLabel] = "true"
				resReq.SetLabels(labels)
				Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())

				Expect(unstructured.SetNestedSlice(resReq.Object, []any{
					map[string]any{
						"name":        "delete",
						"phase":       "Suspended",
						"nextRetryAt": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
					},
				}, "status", "kratix", "workflows", "delete", "pipelines")).To(Succeed())
				Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

				controller.SetReconcileDeleteWorkflow(func(w workflow.Opts) (bool, error) {
					return true, nil
				})
			})

			It("removes the workflow-suspended label so the delete pipeline can be re-triggered", func() {
				_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
				Expect(err).NotTo(HaveOccurred())

				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				Expect(resReq.GetLabels()).NotTo(HaveKey(v1alpha1.WorkflowSuspendedLabel))
			})
		})

		When("the configure pipeline was suspended when the delete was requested", func() {
			var deleteWorkflowCalled bool

			BeforeEach(func() {
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

				labels := resReq.GetLabels()
				labels[v1alpha1.WorkflowSuspendedLabel] = "true"
				resReq.SetLabels(labels)
				Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())

				Expect(unstructured.SetNestedSlice(resReq.Object, []any{
					map[string]any{
						"name":        "configure",
						"phase":       "Suspended",
						"nextRetryAt": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
					},
				}, "status", "kratix", "workflows", "configure", "pipelines")).To(Succeed())
				Expect(unstructured.SetNestedField(resReq.Object, int64(1),
					"status", "kratix", "workflows", "configure", "suspendedGeneration")).To(Succeed())
				Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

				deleteWorkflowCalled = false
				controller.SetReconcileDeleteWorkflow(func(w workflow.Opts) (bool, error) {
					deleteWorkflowCalled = true
					return true, nil
				})
			})

			It("removes the workflow-suspended label and runs the delete workflow", func() {
				_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
				Expect(err).NotTo(HaveOccurred())

				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				Expect(resReq.GetLabels()).NotTo(HaveKey(v1alpha1.WorkflowSuspendedLabel))

				_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
				Expect(err).NotTo(HaveOccurred())
				Expect(deleteWorkflowCalled).To(BeTrue())
			})
		})

		When("the delete pipeline is actively suspended (waiting before Works are deleted)", func() {
			BeforeEach(func() {
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

				labels := resReq.GetLabels()
				labels[v1alpha1.WorkflowSuspendedLabel] = "true"
				resReq.SetLabels(labels)
				Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())

				Expect(unstructured.SetNestedSlice(resReq.Object, []any{
					map[string]any{
						"name":    "delete",
						"phase":   "Suspended",
						"message": "waiting for approval before deleting",
					},
				}, "status", "kratix", "workflows", "delete", "pipelines")).To(Succeed())
				Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

				controller.SetReconcileDeleteWorkflow(func(w workflow.Opts) (bool, error) {
					return true, nil
				})
			})

			It("sets the DeleteWorkflowCompleted condition to make clear the wait is on delete", func() {
				_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
				Expect(err).NotTo(HaveOccurred())

				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				condition := resourceutil.GetCondition(resReq, resourceutil.DeleteWorkflowCompletedCondition)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				Expect(condition.Reason).To(Equal(resourceutil.DeleteWorkflowSuspendedReason))
			})

			It("also sets the Reconciled condition to Suspended", func() {
				_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
				Expect(err).NotTo(HaveOccurred())

				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				reconciled := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
				Expect(reconciled).NotTo(BeNil())
				Expect(reconciled.Status).To(Equal(metav1.ConditionUnknown))
				Expect(reconciled.Reason).To(Equal("WorkflowSuspended"))
			})
		})

		When("the delete pipeline fails", func() {
			BeforeEach(func() {
				setReconcileDeleteWorkflowToReturnError(resReq)
				Expect(fakeK8sClient.Delete(ctx, resReq)).To(Succeed())
				result, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(result).To(Equal(ctrl.Result{}))
				Expect(err).NotTo(HaveOccurred())
			})

			It("stops reconciling instead of requeuing the failed delete workflow", func() {
				result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))
			})

			It("updates the resource request status", func() {
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				status := resReq.Object["status"]
				statusMap := status.(map[string]interface{})
				conditions := statusMap["conditions"].([]interface{})
				Expect(conditions).To(HaveLen(5))
				condition := resourceutil.GetCondition(resReq, resourceutil.DeleteWorkflowCompletedCondition)
				Expect(string(condition.Status)).To(Equal("False"))
				Expect(condition.Reason).To(Equal(resourceutil.DeleteWorkflowCompletedFailedReason))
				Expect(condition.Message).To(ContainSubstring("The Delete Pipeline has failed"))
			})

			It("records an event on the resource request", func() {
				events := aggregateEvents(eventRecorder.Events)
				Expect(events).To(SatisfyAll(
					ContainSubstring("Normal WorksSucceeded All works associated with this resource are ready"),
					ContainSubstring("Warning Failed Pipeline The Delete Pipeline has failed"),
				))
			})
		})
	})

	Describe("deleting a resource when the promise has workflow config namespace specified", func() {
		configureResource := func() {
			GinkgoHelper()
			deletePipeline := promise.Spec.Workflows.Resource.Configure[0].DeepCopy()
			deletePipeline.SetName("delete-pipeline")
			promise.Spec.Workflows.Resource.Delete = []unstructured.Unstructured{*deletePipeline}
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
			createPromiseRevision(fakeK8sClient, promise, "v1.1.0")

			setReconcileConfigureWorkflowToReturnFinished()
			_, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(err).NotTo(HaveOccurred())
		}

		deleteResource := func() {
			GinkgoHelper()
			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
			Expect(fakeK8sClient.Delete(ctx, resReq)).To(Succeed())
			setReconcileDeleteWorkflowToReturnFinished(resReq)
			_, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(err).NotTo(HaveOccurred())
		}

		deleteJobNamespace := func() string {
			GinkgoHelper()
			Expect(reconcileDeleteOptsArg.Resources).NotTo(BeEmpty())
			jobNamespace := reconcileDeleteOptsArg.Resources[0].Job.GetNamespace()
			Expect(reconcileDeleteOptsArg.Namespace()).To(Equal(jobNamespace), "the delete Job is looked up where it runs")
			return jobNamespace
		}

		for _, field := range resourcePipelineNamespaceFields {
			When("it is set via "+field.name, func() {
				const pipelineNamespace = "pipelines"
				var ownWork, otherWork *v1alpha1.Work

				pipelineWork := func(name, resourceNamespace string) *v1alpha1.Work {
					GinkgoHelper()
					work := &v1alpha1.Work{ObjectMeta: metav1.ObjectMeta{
						Name:      name,
						Namespace: pipelineNamespace,
						Labels: resourceutil.GetWorkLabels(promise.GetName(), resReq.GetName(), resourceNamespace,
							"configure", v1alpha1.WorkTypeResource),
					}}
					Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
					return work
				}

				BeforeEach(func() {
					field.set(promise, pipelineNamespace)
					configureResource()
					ownWork = pipelineWork("own-work", resReq.GetNamespace())
					otherWork = pipelineWork("other-namespace-work", "team-b")
				})

				When("the request is deleted", func() {
					BeforeEach(func() {
						deleteResource()
					})

					It("runs the delete pipeline in the pipeline namespace", func() {
						Expect(deleteJobNamespace()).To(Equal(pipelineNamespace))
					})

					It("deletes only its own Works", func() {
						Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(ownWork), ownWork)).To(MatchError(ContainSubstring("not found")))
						Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(otherWork), otherWork)).To(Succeed())
					})
				})

				When("the request is labelled as a dry run and then deleted", func() {
					labelAndDelete := func() {
						GinkgoHelper()
						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
						resReq.SetLabels(labels.Merge(resReq.GetLabels(), labels.Set{v1alpha1.DryRunLabel: "true"}))
						Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())
						deleteResource()
					}

					When("the dry-run feature is on", func() {
						BeforeEach(func() {
							reconciler.DryRunEnabled = true
							labelAndDelete()
						})

						It("runs the delete pipeline in the request namespace, as dry runs do", func() {
							Expect(deleteJobNamespace()).To(Equal(resReq.GetNamespace()))
						})

						It("still deletes its live Works from the pipeline namespace, and only its own", func() {
							Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(ownWork), ownWork)).To(MatchError(ContainSubstring("not found")))
							Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(otherWork), otherWork)).To(Succeed())
						})
					})
				})
			})
		}

		When("only the Promise pipelineNamespace is set", func() {
			It("runs the delete pipeline in the request namespace", func() {
				promise.Spec.Workflows.Config.Promise = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: "promise-ns"}
				configureResource()
				deleteResource()
				Expect(deleteJobNamespace()).To(Equal(resReq.GetNamespace()))
			})
		})
	})

	When("the DefaultReconciliationInterval is reached", func() {
		var request ctrl.Request
		BeforeEach(func() {
			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

			lastTransitionTime := time.Now().Add(-reconciler.ReconciliationInterval).Add(-time.Hour * 1)
			setConfigureWorkflowStatus(resReq, metav1.ConditionTrue, lastTransitionTime)
			setWorksSucceeded(resReq)
			setReconciled(resReq)
			Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

			request = ctrl.Request{NamespacedName: types.NamespacedName{Name: resReqNameNamespace.Name, Namespace: resReqNameNamespace.Namespace}}
			result, err := reconciler.Reconcile(ctx, request)
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(err).NotTo(HaveOccurred())
			result, err = reconciler.Reconcile(ctx, request)
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(err).NotTo(HaveOccurred())
		})

		It("re-runs the resource.configure workflows", func() {
			// Reconcile until the reconciliation loop reaches the evaluation of whether the
			// pipelines should re-run
			result, err := reconciler.Reconcile(ctx, request)
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(err).NotTo(HaveOccurred())
			result, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			By("setting the manual reconciliation label", func() {
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				Expect(resReq.GetLabels()[resourceutil.ManualReconciliationLabel]).To(Equal("true"))
			})

			By("updating the observed generation", func() {
				observedGeneration := resourceutil.GetObservedGeneration(resReq)
				setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
				setReconcileConfigureWorkflowToReturnFinished()
				// Reconcile until the reconciliation loop reaches observed generation update
				// first reconcile will return at updating workflow execution phases to 'pending'
				result, err = reconciler.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))
				result, err = reconciler.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				Expect(resourceutil.GetObservedGeneration(resReq)).To(Equal(observedGeneration + 1))
			})

			By("running the configure workflows successfully", func() {
				result, err = reconciler.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))
			})

			By("requeuing on the Default Reconciliation Schedule", func() {
				result, err = reconciler.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				result, err = reconciler.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				result, err = reconciler.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
			})

			By("updating the last successful workflow configure time", func() {
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				Expect(resourceutil.GetCondition(resReq, resourceutil.ConfigureWorkflowCompletedCondition).Status).To(Equal(metav1.ConditionTrue))
			})
		})
	})

	When("the previous configure workflow failed", func() {
		var request ctrl.Request
		BeforeEach(func() {
			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

			lastTransitionTime := time.Now().Add(-reconciler.ReconciliationInterval).Add(-time.Hour * 1)
			if resReq.Object["status"] == nil {
				resReq.Object["status"] = map[string]interface{}{}
			}
			resourceutil.SetCondition(resReq, &metav1.Condition{
				Type:               resourceutil.ConfigureWorkflowCompletedCondition,
				Status:             metav1.ConditionFalse,
				Reason:             resourceutil.ConfigureWorkflowCompletedFailedReason,
				Message:            "the pipeline failed",
				LastTransitionTime: metav1.NewTime(lastTransitionTime),
			})
			setWorksSucceeded(resReq)
			setReconciled(resReq)
			Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

			request = ctrl.Request{NamespacedName: types.NamespacedName{Name: resReqNameNamespace.Name, Namespace: resReqNameNamespace.Namespace}}
			result, err := reconciler.Reconcile(ctx, request)
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(err).NotTo(HaveOccurred())
		})

		When("reconcileAfterFailure is true", func() {
			BeforeEach(func() {
				reconciler.ReconcileAfterFailure = true
			})

			It("sets the manual reconciliation label to re-run the workflow", func() {
				// the failed condition is already past the interval (outer BeforeEach)
				Eventually(func(g Gomega) {
					_, err := reconciler.Reconcile(ctx, request)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
					g.Expect(resReq.GetLabels()[resourceutil.ManualReconciliationLabel]).To(Equal("true"))
				}).Should(Succeed())
			})

			It("schedules the next reconciliation so a failed run is retried on the interval", func() {
				// A failed configure workflow settles on the passive-requeue path; the
				// controller must schedule the periodic reconcile itself.
				Eventually(func(g Gomega) {
					result, err := reconciler.Reconcile(ctx, request)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
				}).Should(Succeed())
			})
		})

		When("reconcileAfterFailure is false", func() {
			BeforeEach(func() {
				reconciler.ReconcileAfterFailure = false
			})

			It("does not schedule a periodic reconciliation", func() {
				result, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))
			})

			It("does not re-run the resource configure workflows", func() {
				_, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())

				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				Expect(resReq.GetLabels()[resourceutil.ManualReconciliationLabel]).NotTo(Equal("true"))
			})
		})
	})

	Describe("Reconciliation interval resolution", func() {
		// reachSteadyState drives rr through configure to where the workflow has
		// completed successfully and the controller has nothing left to do but
		// schedule the next reconciliation, still at the undeclared global default.
		reachSteadyState := func(rr *unstructured.Unstructured) types.NamespacedName {
			GinkgoHelper()
			_, err := t.reconcileUntilCompletion(reconciler, rr)
			Expect(err).NotTo(HaveOccurred())

			setReconcileConfigureWorkflowToReturnFinished()
			setConfigureWorkflowStatus(rr, metav1.ConditionTrue)
			result, err := t.reconcileUntilCompletion(reconciler, rr)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
			return client.ObjectKeyFromObject(rr)
		}

		setRevisionReconciliationInterval := func(version string, interval time.Duration) {
			GinkgoHelper()
			rev := &v1alpha1.PromiseRevision{}
			name := fmt.Sprintf("%s-%s", promise.GetName(), version)
			Expect(fakeK8sClient.Get(ctx, types.NamespacedName{Name: name}, rev)).To(Succeed())

			rev.Spec.PromiseSpec.Workflows.Config.ReconciliationInterval = &metav1.Duration{Duration: interval}
			Expect(fakeK8sClient.Update(ctx, rev)).To(Succeed())
		}

		// setRevisionReconciliationIntervalAnnotation updates only the revision's metadata.
		setRevisionReconciliationIntervalAnnotation := func(version, raw string) {
			GinkgoHelper()
			rev := &v1alpha1.PromiseRevision{}
			name := fmt.Sprintf("%s-%s", promise.GetName(), version)
			Expect(fakeK8sClient.Get(ctx, types.NamespacedName{Name: name}, rev)).To(Succeed())

			annotations := rev.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			annotations[v1alpha1.ReconciliationIntervalAnnotation] = raw
			rev.SetAnnotations(annotations)
			Expect(fakeK8sClient.Update(ctx, rev)).To(Succeed())
		}

		It("requeues after the interval its bound revision declares", func() {
			nn := reachSteadyState(resReq)
			setRevisionReconciliationInterval("v1.0.0", 3*time.Minute)

			// Reconcile directly to observe the returned RequeueAfter.
			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{RequeueAfter: 3 * time.Minute}))
		})

		It("requeues after the interval its revision's annotation declares, though the live Promise agrees with neither", func() {
			nn := reachSteadyState(resReq)
			setRevisionReconciliationIntervalAnnotation("v1.0.0", "5m")

			// Reconcile directly rather than via t.reconcileUntilCompletion, which loops
			// past any RequeueAfter other than the global default.
			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{RequeueAfter: 5 * time.Minute}))
		})

		Describe("force-run gate", func() {
			var nn types.NamespacedName

			BeforeEach(func() {
				nn = reachSteadyState(resReq)

				Expect(fakeK8sClient.Get(ctx, nn, resReq)).To(Succeed())
				// conditionsutil.Set preserves LastTransitionTime for a condition whose
				// type already exists, so the prior (recent) transition must be cleared
				// before a custom, older one can be recorded.
				removeCondition(resReq, resourceutil.ConfigureWorkflowCompletedCondition)
				resourceutil.SetCondition(resReq, &metav1.Condition{
					Type:               resourceutil.ConfigureWorkflowCompletedCondition,
					Status:             metav1.ConditionTrue,
					Reason:             resourceutil.PipelinesExecutedSuccessfully,
					Message:            "Pipelines completed",
					LastTransitionTime: metav1.NewTime(time.Now().Add(-4 * time.Minute)),
				})
				Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())
			})

			When("the completed workflow is older than a short declared interval", func() {
				BeforeEach(func() {
					setRevisionReconciliationInterval("v1.0.0", time.Minute)
				})

				It("forces a re-run", func() {
					result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nn})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))

					Expect(fakeK8sClient.Get(ctx, nn, resReq)).To(Succeed())
					Expect(resReq.GetLabels()[resourceutil.ManualReconciliationLabel]).To(Equal("true"))
				})
			})

			When("the same elapsed time is within a long declared interval", func() {
				BeforeEach(func() {
					setRevisionReconciliationInterval("v1.0.0", time.Hour)
				})

				It("does not force a re-run", func() {
					result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nn})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))

					Expect(fakeK8sClient.Get(ctx, nn, resReq)).To(Succeed())
					Expect(resReq.GetLabels()[resourceutil.ManualReconciliationLabel]).NotTo(Equal("true"))
				})
			})
		})
	})

	Describe("resource workflow namespace", func() {
		configureJobNamespace := func() string {
			GinkgoHelper()
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
			createPromiseRevision(fakeK8sClient, promise, "v1.1.0")
			_, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(err).NotTo(HaveOccurred())
			Expect(reconcileConfigureOptsArg.Resources).NotTo(BeEmpty())
			return reconcileConfigureOptsArg.Resources[0].Job.GetNamespace()
		}

		It("runs in the request namespace when only the Promise pipelineNamespace is set", func() {
			promise.Spec.Workflows.Config.Promise = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: "promise-ns"}
			Expect(configureJobNamespace()).To(Equal(resReq.GetNamespace()))
		})

		It("runs in the resource pipelineNamespace when it is set", func() {
			promise.Spec.Workflows.Config.PipelineNamespace = "shared-ns"
			promise.Spec.Workflows.Config.Resource = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: "resource-ns"}
			Expect(configureJobNamespace()).To(Equal("resource-ns"))
		})
	})

	Describe("stale dry-run Works", func() {
		dryRunWork := func(name, namespace string, extraLabels map[string]string) *v1alpha1.Work {
			GinkgoHelper()
			workLabels := map[string]string{
				v1alpha1.PromiseNameLabel:  promise.GetName(),
				v1alpha1.ResourceNameLabel: resReq.GetName(),
				v1alpha1.WorkTypeLabel:     v1alpha1.WorkTypeResource,
				v1alpha1.DryRunLabel:       "true",
			}
			for key, value := range extraLabels {
				workLabels[key] = value
			}
			work := &v1alpha1.Work{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: workLabels}}
			Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
			return work
		}

		reconcileResource := func() {
			GinkgoHelper()
			_, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(err).NotTo(HaveOccurred())
		}

		BeforeEach(func() {
			reconciler.DryRunEnabled = true
		})

		It("removes the dry-run Works of a request that is no longer a dry run", func() {
			work := dryRunWork("dry-run-work", resReq.GetNamespace(), nil)

			reconcileResource()

			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(work), work)).To(MatchError(ContainSubstring("not found")))
		})

		for _, field := range resourcePipelineNamespaceFields {
			When("the promise runs its live resource workflows in a pipeline namespace via "+field.name, func() {
				BeforeEach(func() {
					field.set(promise, "team-a")
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
					createPromiseRevision(fakeK8sClient, promise, "v1.1.0")
				})

				It("removes the request's dry-run Works from the request namespace, where dry runs write them", func() {
					work := dryRunWork("dry-run-work", resReq.GetNamespace(), nil)

					reconcileResource()

					Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(work), work)).To(MatchError(ContainSubstring("not found")))
				})
			})
		}

		When("the promise runs its dry-run resource workflows in a dry-run pipeline namespace", func() {
			const dryRunNamespace = "dry-runs"

			BeforeEach(func() {
				promise.Spec.Workflows.Config.PipelineNamespace = "team-a"
				promise.Spec.Workflows.Config.DryRun = &v1alpha1.DryRunWorkflowConfig{Supported: true, PipelineNamespace: dryRunNamespace}
				Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
				createPromiseRevision(fakeK8sClient, promise, "v1.1.0")
			})

			It("removes the request's dry-run Works from the dry-run pipeline namespace", func() {
				work := dryRunWork("dry-run-work", dryRunNamespace,
					map[string]string{v1alpha1.ResourceNamespaceLabel: resReq.GetNamespace()})

				reconcileResource()

				Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(work), work)).To(MatchError(ContainSubstring("not found")))
			})

			It("keeps the dry-run Works of a same-named request in another namespace", func() {
				work := dryRunWork("other-namespace-dry-run-work", dryRunNamespace,
					map[string]string{v1alpha1.ResourceNamespaceLabel: "team-b"})

				reconcileResource()

				Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(work), work)).To(Succeed())
			})
		})

		When("only the Promise workflows run in a pipeline namespace", func() {
			BeforeEach(func() {
				promise.Spec.Workflows.Config.Promise = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: "team-a"}
				Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
				createPromiseRevision(fakeK8sClient, promise, "v1.1.0")
			})

			It("removes the request's dry-run Works from the request namespace", func() {
				work := dryRunWork("dry-run-work", resReq.GetNamespace(), nil)

				reconcileResource()

				Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(work), work)).To(MatchError(ContainSubstring("not found")))
			})
		})
	})

	Describe("dry-run summary", func() {
		createDiffWork := func(namespace string, workLabels map[string]string) {
			GinkgoHelper()
			diff, err := compression.CompressContent([]byte("**1 added**\n"))
			Expect(err).NotTo(HaveOccurred())
			workLabels[v1alpha1.DryRunLabel] = "true"
			Expect(fakeK8sClient.Create(ctx, &v1alpha1.Work{
				ObjectMeta: metav1.ObjectMeta{Name: "dry-run-work", Namespace: namespace, Labels: workLabels},
				Spec: v1alpha1.WorkSpec{WorkloadGroups: []v1alpha1.WorkloadGroup{{
					Workloads: []v1alpha1.Workload{{Filepath: "kratix-diff.md", Content: string(diff)}},
				}}},
			})).To(Succeed())
		}

		expectSummaryWithDiff := func() {
			GinkgoHelper()
			Expect(controller.EnsureDryRunSummary(ctx, reconciler, resReq, promise)).To(Succeed())

			summaryWork := &v1alpha1.Work{}
			Expect(fakeK8sClient.Get(ctx, client.ObjectKey{
				Name:      objectutil.GenerateDeterministicObjectName(promise.GetName() + "-" + resReq.GetName() + "-dry-run-summary"),
				Namespace: resReq.GetNamespace(),
			}, summaryWork)).To(Succeed())
			summary, err := compression.DecompressContent(
				[]byte(summaryWork.Spec.WorkloadGroups[0].Workloads[0].Content))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(summary)).To(ContainSubstring("**1 added**"))
		}

		for _, field := range resourcePipelineNamespaceFields {
			When("the promise runs its live resource workflows in a pipeline namespace via "+field.name, func() {
				It("collects the diffs from the dry-run Works in the request namespace", func() {
					field.set(promise, "pipelines")
					createDiffWork(resReq.GetNamespace(), resourceutil.GetWorkLabels(promise.GetName(), resReq.GetName(), "",
						"configure", v1alpha1.WorkTypeResource))

					expectSummaryWithDiff()
				})
			})
		}

		When("the promise runs its dry-run resource workflows in a dry-run pipeline namespace", func() {
			It("collects the diffs from the dry-run Works in the dry-run pipeline namespace", func() {
				const dryRunNamespace = "dry-runs"
				promise.Spec.Workflows.Config.PipelineNamespace = "pipelines"
				promise.Spec.Workflows.Config.DryRun = &v1alpha1.DryRunWorkflowConfig{Supported: true, PipelineNamespace: dryRunNamespace}
				createDiffWork(dryRunNamespace, resourceutil.GetWorkLabels(promise.GetName(), resReq.GetName(), resReq.GetNamespace(),
					"configure", v1alpha1.WorkTypeResource))

				expectSummaryWithDiff()
			})
		})
	})

	Describe("dry-run requests", func() {
		const dryRunNamespace = "dry-runs"

		setDryRunPipelineNamespace := func(namespace string) {
			promise.Spec.Workflows.Config.DryRun = &v1alpha1.DryRunWorkflowConfig{Supported: true, PipelineNamespace: namespace}
		}

		updatePromise := func() {
			GinkgoHelper()
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
			createPromiseRevision(fakeK8sClient, promise, "v1.1.0")
		}

		BeforeEach(func() {
			reconciler.DryRunEnabled = true
			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
			resReq.SetLabels(labels.Merge(resReq.GetLabels(), labels.Set{v1alpha1.DryRunLabel: "true"}))
			Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())
		})

		Describe("the configure pipeline", func() {
			configureJobNamespace := func() string {
				GinkgoHelper()
				updatePromise()
				_, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())
				Expect(reconcileConfigureOptsArg.Resources).NotTo(BeEmpty())
				jobNamespace := reconcileConfigureOptsArg.Resources[0].Job.GetNamespace()
				Expect(reconcileConfigureOptsArg.Namespace()).To(Equal(jobNamespace), "the configure Job is looked up where it runs")
				return jobNamespace
			}

			It("runs in the dry-run pipeline namespace when it is set", func() {
				promise.Spec.Workflows.Config.PipelineNamespace = "pipelines"
				setDryRunPipelineNamespace(dryRunNamespace)
				Expect(configureJobNamespace()).To(Equal(dryRunNamespace))
			})

			It("tells every container it is a dry run", func() {
				configureJobNamespace()
				Expect(jobContainers(reconcileConfigureOptsArg.Resources[0].Job)).To(HaveEach(HaveField("Env",
					ContainElement(v1.EnvVar{Name: v1alpha1.KratixDryRunEnvVar, Value: "true"}))))
			})

			for _, field := range resourcePipelineNamespaceFields {
				It("runs in the request namespace when only "+field.name+" is set", func() {
					field.set(promise, "pipelines")
					Expect(configureJobNamespace()).To(Equal(resReq.GetNamespace()))
				})
			}
		})

		When("the promise sets a dry-run pipeline namespace", func() {
			BeforeEach(func() {
				promise.Spec.Workflows.Config.PipelineNamespace = "pipelines"
				setDryRunPipelineNamespace(dryRunNamespace)
			})

			createWork := func(name, resourceNamespace, readyMessage string) *v1alpha1.Work {
				GinkgoHelper()
				work := &v1alpha1.Work{ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: dryRunNamespace,
					Labels: map[string]string{
						v1alpha1.PromiseNameLabel:       promise.GetName(),
						v1alpha1.ResourceNameLabel:      resReq.GetName(),
						v1alpha1.WorkTypeLabel:          v1alpha1.WorkTypeResource,
						v1alpha1.ResourceNamespaceLabel: resourceNamespace,
						v1alpha1.PipelineNameLabel:      "configure",
						v1alpha1.DryRunLabel:            "true",
					},
				}}
				Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
				work.Status.Conditions = []metav1.Condition{{
					Type: "Ready", Status: metav1.ConditionFalse, Reason: "Test", Message: readyMessage, LastTransitionTime: metav1.Now(),
				}}
				Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())
				return work
			}

			worksSucceeded := func() *metav1.Condition {
				GinkgoHelper()
				setReconcileConfigureWorkflowToReturnFinished()
				_, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				condition := resourceutil.GetCondition(resReq, resourceutil.WorksSucceededCondition)
				Expect(condition).NotTo(BeNil())
				return condition
			}

			It("reports the status of its Works in the dry-run pipeline namespace", func() {
				updatePromise()
				createWork("dry-run-work", resReq.GetNamespace(), "Pending")

				condition := worksSucceeded()
				Expect(condition.Reason).To(Equal("WorksPending"))
				Expect(condition.Message).To(ContainSubstring("dry-run-work"))
			})

			It("ignores the Works of a same-named request in another namespace", func() {
				updatePromise()
				createWork("other-namespace-work", "team-b", "Pending")

				Expect(worksSucceeded().Message).NotTo(ContainSubstring("other-namespace-work"))
			})

			When("the request is deleted", func() {
				var ownWork *v1alpha1.Work

				BeforeEach(func() {
					deletePipeline := promise.Spec.Workflows.Resource.Configure[0].DeepCopy()
					deletePipeline.SetName("delete-pipeline")
					promise.Spec.Workflows.Resource.Delete = []unstructured.Unstructured{*deletePipeline}
					updatePromise()

					setReconcileConfigureWorkflowToReturnFinished()
					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					ownWork = createWork("dry-run-work", resReq.GetNamespace(), "Ready")

					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
					Expect(fakeK8sClient.Delete(ctx, resReq)).To(Succeed())
					setReconcileDeleteWorkflowToReturnFinished(resReq)
					_, err = t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
				})

				It("runs the delete pipeline as a dry run in the dry-run pipeline namespace", func() {
					Expect(reconcileDeleteOptsArg.Resources).NotTo(BeEmpty())
					job := reconcileDeleteOptsArg.Resources[0].Job
					Expect(job.GetNamespace()).To(Equal(dryRunNamespace))
					Expect(reconcileDeleteOptsArg.Namespace()).To(Equal(dryRunNamespace), "the delete Job is looked up where it runs")
					Expect(jobContainers(job)).To(HaveEach(HaveField("Env",
						ContainElement(v1.EnvVar{Name: v1alpha1.KratixDryRunEnvVar, Value: "true"}))))
				})

				It("removes its Works from the dry-run pipeline namespace", func() {
					Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(ownWork), ownWork)).To(MatchError(ContainSubstring("not found")))
				})
			})
		})
	})

	Describe("requests labelled as a dry run while the dry-run feature is off", func() {
		BeforeEach(func() {
			deletePipeline := promise.Spec.Workflows.Resource.Configure[0].DeepCopy()
			deletePipeline.SetName("delete-pipeline")
			promise.Spec.Workflows.Resource.Delete = []unstructured.Unstructured{*deletePipeline}
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
			createPromiseRevision(fakeK8sClient, promise, "v1.1.0")

			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
			resReq.SetLabels(labels.Merge(resReq.GetLabels(), labels.Set{v1alpha1.DryRunLabel: "true"}))
			Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())
			// The fake client stores an unset status as null, which conditions cannot be set on.
			resReq.Object["status"] = map[string]any{}
			Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

			reconcileConfigureOptsArg = workflow.Opts{}
			reconcileDeleteOptsArg = workflow.Opts{}
		})

		It("runs no pipeline and marks the request as paused", func() {
			_, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(err).NotTo(HaveOccurred())

			Expect(reconcileConfigureOptsArg.Resources).To(BeEmpty())
			verifyPauseReconciliationStatus(resReq, resReqNameNamespace)
			Expect(eventRecorder.Events).To(Receive(ContainSubstring("the dryRun feature flag is off")))
		})

		It("runs no delete pipeline and keeps its finalizers when it is deleted", func() {
			finalizers := []string{"kratix.io/work-cleanup", "kratix.io/workflows-cleanup", "kratix.io/delete-workflows", "kratix.io/resource-binding-cleanup"}
			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
			resReq.SetFinalizers(finalizers)
			Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())
			Expect(fakeK8sClient.Delete(ctx, resReq)).To(Succeed())

			_, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(err).NotTo(HaveOccurred())

			Expect(reconcileDeleteOptsArg.Resources).To(BeEmpty())
			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
			Expect(resReq.GetFinalizers()).To(ConsistOf(finalizers))
		})
	})

	Describe("Resource Request Status", func() {
		BeforeEach(func() {
			result, err := t.reconcileUntilCompletion(reconciler, resReq)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
			setReconcileConfigureWorkflowToReturnFinished()
		})

		Describe("lastSuccessfulConfigureWorkflowTime", func() {
			When("it's empty", func() {
				It("remains empty when the workflow fails", func() {
					setConfigureWorkflowStatus(resReq, metav1.ConditionFalse)

					result, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))
					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

					status := resourceutil.GetKratixWorkflowsStatus(resReq, "lastSuccessfulConfigureWorkflowTime")
					Expect(status).To(BeEmpty())
				})

				It("is set to the time the workflow finished with the right reason", func() {
					lastTransitionTime := time.Now().Add(-time.Minute)
					setConfigureWorkflowStatus(resReq, metav1.ConditionTrue, lastTransitionTime)

					result, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

					lastSuccessfulConfigureWorkflowTime := resourceutil.GetKratixWorkflowsStatus(resReq, "lastSuccessfulConfigureWorkflowTime")
					Expect(lastSuccessfulConfigureWorkflowTime).To(Equal(lastTransitionTime.Format(time.RFC3339)))
				})
			})

			When("it is set to a time", func() {
				BeforeEach(func() {
					lastTransitionTime := time.Now().Add(-time.Hour)
					setConfigureWorkflowStatus(resReq, metav1.ConditionTrue, lastTransitionTime)

					result, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				})

				It("remains the same when the workflow fails", func() {
					before := resourceutil.GetKratixWorkflowsStatus(resReq, "lastSuccessfulConfigureWorkflowTime")
					Expect(before).NotTo(BeEmpty())

					setConfigureWorkflowStatus(resReq, metav1.ConditionFalse, time.Now())

					result, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))

					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
					after := resourceutil.GetKratixWorkflowsStatus(resReq, "lastSuccessfulConfigureWorkflowTime")
					Expect(after).NotTo(BeEmpty())
					Expect(before).To(Equal(after))
				})

				It("remains the same when the condition is True but not for the right Reason", func() {
					before := resourceutil.GetKratixWorkflowsStatus(resReq, "lastSuccessfulConfigureWorkflowTime")
					Expect(before).NotTo(BeEmpty())
					resourceutil.SetCondition(resReq, &metav1.Condition{
						Type:               resourceutil.ConfigureWorkflowCompletedCondition,
						Status:             metav1.ConditionTrue,
						Reason:             "SomeOtherReason",
						Message:            fmt.Sprintf("some-reason-%s", time.Now().Format(time.RFC3339)),
						LastTransitionTime: metav1.NewTime(time.Now()),
					})
					Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

					result, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))

					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
					after := resourceutil.GetKratixWorkflowsStatus(resReq, "lastSuccessfulConfigureWorkflowTime")
					Expect(after).NotTo(BeEmpty())
					Expect(before).To(Equal(after))
				})

				It("is updated when the workflow finishes successfully at a later time", func() {
					before := resourceutil.GetKratixWorkflowsStatus(resReq, "lastSuccessfulConfigureWorkflowTime")
					Expect(before).NotTo(BeEmpty())

					expectedAfter := time.Now()
					setConfigureWorkflowStatus(resReq, metav1.ConditionTrue, expectedAfter)

					result, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

					actualAfter := resourceutil.GetKratixWorkflowsStatus(resReq, "lastSuccessfulConfigureWorkflowTime")
					Expect(actualAfter).NotTo(BeEmpty())
					Expect(actualAfter).To(Equal(expectedAfter.Format(time.RFC3339)))
				})
			})
		})

		Describe("Conditions", func() {
			var work *v1alpha1.Work
			BeforeEach(func() {
				work = &v1alpha1.Work{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: resReq.GetNamespace(),
						Labels: map[string]string{
							"kratix.io/promise-name":  promise.GetName(),
							"kratix.io/resource-name": resReq.GetName(),
							"kratix.io/work-type":     "resource",
						},
					},
					Spec: v1alpha1.WorkSpec{},
				}
			})

			createPlacement := func(name, destination, reason, message string) {
				GinkgoHelper()
				status := metav1.ConditionFalse
				if reason == v1alpha1.WorkloadsAwaitingDeliveryReason {
					status = metav1.ConditionUnknown
				}
				Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(work), work)).To(Succeed())
				work.Status.WorkPlacementStatuses = append(work.Status.WorkPlacementStatuses, v1alpha1.WorkPlacementWriteStatus{
					Name:        name,
					Destination: destination,
					Status:      string(status),
					Reason:      reason,
					Message:     message,
				})
				Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())
			}

			createOtherWork := func(name, readyMessage, writeReason string, placements ...v1alpha1.WorkPlacementWriteStatus) {
				GinkgoHelper()
				other := work.DeepCopy()
				other.Name = name
				other.ResourceVersion = ""
				other.Status = v1alpha1.WorkStatus{
					Conditions:            []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Message: readyMessage, Reason: "Test", LastTransitionTime: metav1.Now()}},
					WorkPlacementStatuses: placements,
				}
				if writeReason != "" {
					other.Status.Conditions = append(other.Status.Conditions, metav1.Condition{
						Type: v1alpha1.WriteSucceededConditionType, Status: metav1.ConditionFalse, Reason: writeReason, LastTransitionTime: metav1.Now(),
					})
				}
				Expect(fakeK8sClient.Create(ctx, other)).To(Succeed())
				Expect(fakeK8sClient.Status().Update(ctx, other)).To(Succeed())
			}

			awaiting := func(name, destination, message string) v1alpha1.WorkPlacementWriteStatus {
				return v1alpha1.WorkPlacementWriteStatus{
					Name: name, Destination: destination, Status: "Unknown",
					Reason: v1alpha1.WorkloadsAwaitingDeliveryReason, Message: message,
				}
			}

			createWorkWithReadyMessage := func(message string) {
				GinkgoHelper()
				work.Status = v1alpha1.WorkStatus{
					Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Message: message}},
				}
				Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
				Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())
			}

			reconcileAndGetCondition := func(conditionType string) *metav1.Condition {
				GinkgoHelper()
				_, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				condition := resourceutil.GetCondition(resReq, conditionType)
				Expect(condition).NotTo(BeNil())
				return condition
			}

			Context("WorksSucceeded", func() {
				When("a WorkPlacement is waiting for its delivery", func() {
					It("names the Destination and the delivery text", func() {
						createWorkWithReadyMessage("Pending")
						createPlacement("test-prod", "prod", v1alpha1.WorkloadsAwaitingDeliveryReason,
							"Waiting for approval: https://github.com/org/repo/pull/7")

						condition := reconcileAndGetCondition(resourceutil.WorksSucceededCondition)
						Expect(string(condition.Status)).To(Equal("Unknown"))
						Expect(condition.Reason).To(Equal("WorksPending"))
						Expect(condition.Message).To(Equal("Some works associated with this resource are not ready: [test]. " +
							"Destination prod: Waiting for approval: https://github.com/org/repo/pull/7"))
					})
				})

				When("a WorkPlacement's delivery was rejected", func() {
					It("includes the rejection text", func() {
						setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
						createWorkWithReadyMessage("Failing")
						createPlacement("test-prod", "prod", v1alpha1.WorkloadsRejectedReason,
							`Rejected in https://github.com/org/repo/pull/7: "not this week"`)

						condition := reconcileAndGetCondition(resourceutil.WorksSucceededCondition)
						Expect(string(condition.Status)).To(Equal("False"))
						Expect(condition.Reason).To(Equal("WorksFailing"))
						Expect(condition.Message).To(ContainSubstring(`Rejected in https://github.com/org/repo/pull/7: "not this week"`))
					})

					It("sends no new WorksFailing event when only the delivery text changes", func() {
						setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
						createWorkWithReadyMessage("Failing")
						createPlacement("test-prod", "prod", v1alpha1.WorkloadsRejectedReason,
							"Rejected in https://github.com/org/repo/pull/7 with no comment")
						reconcileAndGetCondition(resourceutil.WorksSucceededCondition)
						Expect(strings.Count(aggregateEvents(eventRecorder.Events), "Warning WorksFailing")).To(Equal(1))

						Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(work), work)).To(Succeed())
						work.Status.WorkPlacementStatuses[0].Message = `Rejected in https://github.com/org/repo/pull/7: "not this week"`
						Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())
						condition := reconcileAndGetCondition(resourceutil.WorksSucceededCondition)

						Expect(condition.Message).To(ContainSubstring("not this week"))
						Expect(aggregateEvents(eventRecorder.Events)).NotTo(ContainSubstring("Warning WorksFailing"))
					})
				})

				When("a WorkPlacement failed to write for another reason", func() {
					It("names the Work but does not copy the write error", func() {
						setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
						createWorkWithReadyMessage("Failing")
						createPlacement("test-prod", "prod", "WorkloadsFailedWrite", "authentication required")

						condition := reconcileAndGetCondition(resourceutil.WorksSucceededCondition)
						Expect(condition.Message).To(ContainSubstring("[test]"))
						Expect(condition.Message).NotTo(ContainSubstring("authentication required"))
					})
				})

				It("lists the Works in name order", func() {
					reorderListResults = func(list client.ObjectList) {
						if works, ok := list.(*v1alpha1.WorkList); ok {
							slices.Reverse(works.Items)
						}
					}
					for _, name := range []string{"test-c", "test-a", "test-b"} {
						pendingWork := work.DeepCopy()
						pendingWork.Name = name
						pendingWork.Status = v1alpha1.WorkStatus{
							Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Message: "Pending"}},
						}
						Expect(fakeK8sClient.Create(ctx, pendingWork)).To(Succeed())
						Expect(fakeK8sClient.Status().Update(ctx, pendingWork)).To(Succeed())
					}

					condition := reconcileAndGetCondition(resourceutil.WorksSucceededCondition)
					Expect(condition.Message).To(Equal("Some works associated with this resource are not ready: [test-a,test-b,test-c]"))
				})

				It("set to unknown when works are pending", func() {
					work.Status = v1alpha1.WorkStatus{
						Conditions: []metav1.Condition{
							{
								Type:    "Ready",
								Status:  metav1.ConditionFalse,
								Message: "Pending",
							},
						},
					}
					Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
					Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())

					result, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))
					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

					condition := resourceutil.GetCondition(resReq, resourceutil.WorksSucceededCondition)
					Expect(condition).NotTo(BeNil())
					Expect(string(condition.Status)).To(Equal("Unknown"))
					Expect(condition.Reason).To(Equal("WorksPending"))
					Expect(condition.Message).To(ContainSubstring("Some works associated with this resource are not ready: [test]"))
				})

				It("relists the pending works when a different work becomes pending", func() {
					setWorksSucceededCondition(resReq, metav1.ConditionUnknown, "WorksPending",
						"Some works associated with this resource are not ready: [an-older-work]")
					work.Status = v1alpha1.WorkStatus{
						Conditions: []metav1.Condition{
							{
								Type:    "Ready",
								Status:  metav1.ConditionFalse,
								Message: "Pending",
							},
						},
					}
					Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
					Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())

					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

					condition := resourceutil.GetCondition(resReq, resourceutil.WorksSucceededCondition)
					Expect(condition).NotTo(BeNil())
					Expect(condition.Message).To(ContainSubstring("Some works associated with this resource are not ready: [test]"))
				})

				It("set to unknown when works condition is not set", func() {
					work.Status = v1alpha1.WorkStatus{
						Conditions: []metav1.Condition{},
					}
					Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
					Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())

					result, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))
					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

					condition := resourceutil.GetCondition(resReq, resourceutil.WorksSucceededCondition)
					Expect(condition).NotTo(BeNil())
					Expect(string(condition.Status)).To(Equal("Unknown"))
					Expect(condition.Reason).To(Equal("WorksPending"))
					Expect(condition.Message).To(ContainSubstring("Some works associated with this resource are not ready: [test]"))
				})

				It("set to false when works failed", func() {
					work.Status = v1alpha1.WorkStatus{
						Conditions: []metav1.Condition{
							{
								Type:    "Ready",
								Status:  metav1.ConditionFalse,
								Message: "Failing",
							},
						},
					}
					Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
					Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())

					result, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))
					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

					condition := resourceutil.GetCondition(resReq, resourceutil.WorksSucceededCondition)
					Expect(condition).NotTo(BeNil())
					Expect(string(condition.Status)).To(Equal("False"))
					Expect(condition.Reason).To(Equal("WorksFailing"))
					Expect(condition.Message).To(ContainSubstring("Some works associated with this resource failed: [test]"))

					Expect(aggregateEvents(eventRecorder.Events)).To(ContainSubstring(
						"Warning WorksFailing Some works associated with this resource failed: [test]",
					))
				})

				It("set to false when works are misplaced", func() {
					work.Status = v1alpha1.WorkStatus{
						Conditions: []metav1.Condition{
							{
								Type:   "ScheduleSucceeded",
								Status: metav1.ConditionFalse,
							},
							{
								Type:    "Ready",
								Status:  metav1.ConditionFalse,
								Message: "Misplaced",
							},
						},
					}
					Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
					Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())

					result, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))
					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

					condition := resourceutil.GetCondition(resReq, resourceutil.WorksSucceededCondition)
					Expect(condition).NotTo(BeNil())
					Expect(string(condition.Status)).To(Equal("False"))
					Expect(condition.Reason).To(Equal("WorksMisplaced"))
					Expect(condition.Message).To(ContainSubstring("Some works associated with this resource are misplaced: [test]"))

					Expect(aggregateEvents(eventRecorder.Events)).To(ContainSubstring(
						"Warning WorksMisplaced Some works associated with this resource are misplaced: [test]",
					))
				})

				It("set to true when works are ready", func() {
					work.Status = v1alpha1.WorkStatus{
						Conditions: []metav1.Condition{
							{
								Type:    "Ready",
								Status:  metav1.ConditionFalse,
								Message: "Ready",
							},
						},
					}
					Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
					Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())

					result, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))
					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

					condition := resourceutil.GetCondition(resReq, resourceutil.WorksSucceededCondition)
					Expect(condition).NotTo(BeNil())
					Expect(string(condition.Status)).To(Equal("True"))
					Expect(condition.Reason).To(Equal("WorksSucceeded"))
					Expect(condition.Message).To(ContainSubstring("All works associated with this resource are ready"))
				})
			})

			Context("Reconciled", func() {
				When("a WorkPlacement is waiting for its delivery", func() {
					It("shows the delivery text", func() {
						createWorkWithReadyMessage("Pending")
						createPlacement("test-prod", "prod", v1alpha1.WorkloadsAwaitingDeliveryReason,
							"Waiting for approval: https://github.com/org/repo/pull/7")

						condition := reconcileAndGetCondition(resourceutil.ReconciledCondition)
						Expect(string(condition.Status)).To(Equal("Unknown"))
						Expect(condition.Reason).To(Equal("WorksAwaitingDelivery"))
						Expect(condition.Message).To(Equal("Waiting for approval: https://github.com/org/repo/pull/7"))
					})

					It("cuts a long delivery text to 120 characters", func() {
						createWorkWithReadyMessage("Pending")
						longText := strings.Repeat("a", 118) + "éé" + strings.Repeat("b", 180)
						createPlacement("test-prod", "prod", v1alpha1.WorkloadsAwaitingDeliveryReason, longText)

						condition := reconcileAndGetCondition(resourceutil.ReconciledCondition)
						Expect(utf8.ValidString(condition.Message)).To(BeTrue())
						Expect(utf8.RuneCountInString(condition.Message)).To(Equal(120))
						Expect(condition.Message).To(Equal(strings.Repeat("a", 118) + "é…"))
					})

					It("shows the first text and counts the others", func() {
						createWorkWithReadyMessage("Pending")
						createPlacement("test-z", "dev", v1alpha1.WorkloadsAwaitingDeliveryReason, "Waiting for approval: z")
						createPlacement("test-a", "prod", v1alpha1.WorkloadsAwaitingDeliveryReason, strings.Repeat("a", 200))

						condition := reconcileAndGetCondition(resourceutil.ReconciledCondition)
						Expect(utf8.RuneCountInString(condition.Message)).To(Equal(120))
						Expect(condition.Message).To(Equal(strings.Repeat("a", 109) + "… (+1 more)"))
					})
				})

				When("a WorkPlacement's delivery was rejected", func() {
					It("shows the rejection text", func() {
						setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
						createWorkWithReadyMessage("Failing")
						createPlacement("test-prod", "prod", v1alpha1.WorkloadsRejectedReason,
							"Rejected in https://github.com/org/repo/pull/7 with no comment")

						condition := reconcileAndGetCondition(resourceutil.ReconciledCondition)
						Expect(string(condition.Status)).To(Equal("False"))
						Expect(condition.Reason).To(Equal("WorksRejected"))
						Expect(condition.Message).To(Equal("Rejected in https://github.com/org/repo/pull/7 with no comment"))
					})
				})

				It("reads the delivery text from the Work's status", func() {
					createWorkWithReadyMessage("Pending")
					createPlacement("test-prod", "prod", v1alpha1.WorkloadsAwaitingDeliveryReason, "Waiting for approval: url")
					var placements v1alpha1.WorkPlacementList
					Expect(fakeK8sClient.List(ctx, &placements)).To(Succeed())
					Expect(placements.Items).To(BeEmpty())

					condition := reconcileAndGetCondition(resourceutil.ReconciledCondition)
					Expect(condition.Message).To(Equal("Waiting for approval: url"))
				})

				When("a misplaced Work's WorkPlacement is waiting for its delivery", func() {
					BeforeEach(func() {
						setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
						createWorkWithReadyMessage("Misplaced")
						createPlacement("test-prod", "prod", v1alpha1.WorkloadsAwaitingDeliveryReason, "Waiting for approval: url")
					})

					It("shows the delivery text instead of Failing", func() {
						condition := reconcileAndGetCondition(resourceutil.ReconciledCondition)
						Expect(string(condition.Status)).To(Equal("Unknown"))
						Expect(condition.Reason).To(Equal("WorksAwaitingDelivery"))
						Expect(condition.Message).To(Equal("Waiting for approval: url"))
					})

					It("adds the delivery text to WorksSucceeded", func() {
						condition := reconcileAndGetCondition(resourceutil.WorksSucceededCondition)
						Expect(condition.Reason).To(Equal("WorksMisplaced"))
						Expect(condition.Message).To(Equal("Some works associated with this resource are misplaced: [test]. " +
							"Destination prod: Waiting for approval: url"))
					})
				})

				When("one Work failed to write and another Work waits for its delivery", func() {
					It("shows Failing", func() {
						setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
						createWorkWithReadyMessage("Misplaced")
						createPlacement("test-prod", "prod", v1alpha1.WorkloadsAwaitingDeliveryReason, "Waiting for approval: url")
						createOtherWork("test-broken", "Failing", v1alpha1.WorkplacementsFailingReason, v1alpha1.WorkPlacementWriteStatus{
							Name: "test-broken-dev", Destination: "dev", Status: "False", Reason: "WorkloadsFailedWrite", Message: "authentication required",
						})

						condition := reconcileAndGetCondition(resourceutil.ReconciledCondition)
						Expect(string(condition.Status)).To(Equal("False"))
						Expect(condition.Reason).To(Equal("WorksFailing"))
						Expect(condition.Message).To(Equal("Failing"))
					})
				})

				When("a failing Work has no write state and another Work waits for its delivery", func() {
					It("shows the delivery text", func() {
						setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
						createWorkWithReadyMessage("Misplaced")
						createPlacement("test-prod", "prod", v1alpha1.WorkloadsAwaitingDeliveryReason, "Waiting for approval: url")
						createOtherWork("test-older", "Failing", "")

						condition := reconcileAndGetCondition(resourceutil.ReconciledCondition)
						Expect(condition.Reason).To(Equal("WorksAwaitingDelivery"))
						Expect(condition.Message).To(Equal("Waiting for approval: url"))
					})
				})

				When("one Work was rejected and another Work waits for its delivery", func() {
					It("shows the rejection", func() {
						setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
						createWorkWithReadyMessage("Failing")
						createPlacement("test-prod", "prod", v1alpha1.WorkloadsRejectedReason, "Rejected with no comment")
						createOtherWork("test-a", "Misplaced", "", awaiting("test-a-dev", "dev", "Waiting for approval: a"))

						condition := reconcileAndGetCondition(resourceutil.ReconciledCondition)
						Expect(string(condition.Status)).To(Equal("False"))
						Expect(condition.Reason).To(Equal("WorksRejected"))
						Expect(condition.Message).To(Equal("Rejected with no comment"))
					})
				})

				When("the workflow state decides Reconciled while a WorkPlacement waits for delivery", func() {
					BeforeEach(func() {
						createWorkWithReadyMessage("Pending")
						createPlacement("test-prod", "prod", v1alpha1.WorkloadsAwaitingDeliveryReason, "Waiting for approval: url")
					})

					It("keeps WorkflowPending while the workflow is running", func() {
						setConfigureWorkflowAsRunning(resReq)

						condition := reconcileAndGetCondition(resourceutil.ReconciledCondition)
						Expect(condition.Reason).To(Equal("WorkflowPending"))
						Expect(condition.Message).To(Equal("Pending"))
					})

					It("keeps WorksPending while waiting for a pipeline's output", func() {
						setConfigureWorkflowAsWaitingForPipelineOutput(resReq)

						condition := reconcileAndGetCondition(resourceutil.ReconciledCondition)
						Expect(condition.Reason).To(Equal("WorksPending"))
						Expect(condition.Message).To(Equal("Pending"))
					})
				})

				When("workflows and works are all passing", func() {
					BeforeEach(func() {
						setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
						setReconcileConfigureWorkflowToReturnFinished()
						work.Status = v1alpha1.WorkStatus{
							Conditions: []metav1.Condition{
								{
									Type:    "Ready",
									Status:  metav1.ConditionFalse,
									Message: "Ready",
								},
							},
						}
						Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
						Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())
					})

					It("sets Reconciled to true with message Reconciled", func() {
						_, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

						condition := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("True"))
						Expect(condition.Reason).To(Equal("Reconciled"))
						Expect(condition.Message).To(ContainSubstring("Reconciled"))
					})
				})

				When("there are failed workflows", func() {
					BeforeEach(func() {
						setConfigureWorkflowStatus(resReq, metav1.ConditionFalse)
						work.Status = v1alpha1.WorkStatus{
							Conditions: []metav1.Condition{
								{
									Type:    "Ready",
									Status:  metav1.ConditionFalse,
									Message: "Ready",
								},
							},
						}
						Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
						Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())
					})

					It("sets Reconciled to false with message failing", func() {
						_, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

						condition := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("False"))
						Expect(condition.Reason).To(Equal("ConfigureWorkflowFailed"))
						Expect(condition.Message).To(ContainSubstring("Failing"))
					})
				})

				When("there are failed works", func() {
					BeforeEach(func() {
						setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
					})

					It("sets Reconciled to false with message failing", func() {
						work.Status = v1alpha1.WorkStatus{
							Conditions: []metav1.Condition{
								{
									Type:    "Ready",
									Status:  metav1.ConditionFalse,
									Message: "Failing",
								},
							},
						}
						Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
						Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())

						_, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

						condition := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("False"))
						Expect(condition.Reason).To(Equal("WorksFailing"))
						Expect(condition.Message).To(ContainSubstring("Failing"))
					})
				})

				When("workflows are running", func() {
					BeforeEach(func() {
						setConfigureWorkflowAsRunning(resReq)
					})

					It("sets Reconciled to false with message pending", func() {
						result, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{}))
						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

						condition := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("Unknown"))
						Expect(condition.Reason).To(Equal("WorkflowPending"))
						Expect(condition.Message).To(ContainSubstring("Pending"))
					})
				})

				When("workflows are waiting for a pipeline's output to be written", func() {
					BeforeEach(func() {
						setConfigureWorkflowAsWaitingForPipelineOutput(resReq)
					})

					It("sets Reconciled to unknown with message pending and says the Works are pending", func() {
						result, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{}))
						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

						condition := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("Unknown"))
						Expect(condition.Reason).To(Equal("WorksPending"))
						Expect(condition.Message).To(ContainSubstring("Pending"))
					})
				})

				When("works are pending", func() {
					BeforeEach(func() {
						work.Status = v1alpha1.WorkStatus{
							Conditions: []metav1.Condition{
								{
									Type:    "Ready",
									Status:  metav1.ConditionFalse,
									Message: "Pending",
								},
							},
						}
						Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
						Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())
					})

					It("sets Reconciled to false with message pending", func() {
						result, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{}))
						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

						condition := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("Unknown"))
						Expect(condition.Reason).To(Equal("WorksPending"))
						Expect(condition.Message).To(ContainSubstring("Pending"))
					})
				})

				When("the workflow finishes while the works are still pending", func() {
					BeforeEach(func() {
						setReconciledCondition(resReq, metav1.ConditionUnknown, "WorkflowPending", "Pending")
						setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
						setReconcileConfigureWorkflowToReturnFinished()
						work.Status = v1alpha1.WorkStatus{
							Conditions: []metav1.Condition{
								{
									Type:    "Ready",
									Status:  metav1.ConditionFalse,
									Message: "Pending",
								},
							},
						}
						Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
						Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())
					})

					It("replaces the WorkflowPending reason with WorksPending", func() {
						_, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

						condition := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("Unknown"))
						Expect(condition.Reason).To(Equal("WorksPending"))
					})
				})

				When("the works fail after the workflow has already failed", func() {
					BeforeEach(func() {
						setReconciledCondition(resReq, metav1.ConditionFalse,
							resourceutil.ConfigureWorkflowCompletedFailedReason, "Failing")
						setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
						setReconcileConfigureWorkflowToReturnFinished()
						work.Status = v1alpha1.WorkStatus{
							Conditions: []metav1.Condition{
								{
									Type:    "Ready",
									Status:  metav1.ConditionFalse,
									Message: "Failing",
								},
							},
						}
						Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
						Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())
					})

					It("replaces the ConfigureWorkflowFailed reason with WorksFailing", func() {
						_, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

						condition := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("False"))
						Expect(condition.Reason).To(Equal("WorksFailing"))
					})
				})
			})

			for _, field := range resourcePipelineNamespaceFields {
				When("the promise runs its resource workflows in a pipeline namespace via "+field.name, func() {
					const pipelineNamespace = "team-a"

					BeforeEach(func() {
						field.set(promise, pipelineNamespace)
						Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
						createPromiseRevision(fakeK8sClient, promise, "v1.1.0")

						work.Namespace = pipelineNamespace
						work.Labels[v1alpha1.ResourceNamespaceLabel] = resReq.GetNamespace()
					})

					createPendingWork := func(name, namespace string, labels map[string]string) {
						GinkgoHelper()
						pending := &v1alpha1.Work{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels}}
						Expect(fakeK8sClient.Create(ctx, pending)).To(Succeed())
						pending.Status.Conditions = []metav1.Condition{{
							Type: "Ready", Status: metav1.ConditionFalse, Reason: "Test", Message: "Pending", LastTransitionTime: metav1.Now(),
						}}
						Expect(fakeK8sClient.Status().Update(ctx, pending)).To(Succeed())
					}

					It("says the request is pending while its Work is pending", func() {
						createWorkWithReadyMessage("Pending")

						worksSucceeded := reconcileAndGetCondition(resourceutil.WorksSucceededCondition)
						Expect(string(worksSucceeded.Status)).To(Equal("Unknown"))
						Expect(worksSucceeded.Reason).To(Equal("WorksPending"))
						reconciled := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
						Expect(reconciled).NotTo(BeNil())
						Expect(string(reconciled.Status)).NotTo(Equal("True"))
					})

					It("says the request is waiting for approval while a pull request is open", func() {
						createWorkWithReadyMessage("Pending")
						createPlacement("test-prod", "prod", v1alpha1.WorkloadsAwaitingDeliveryReason,
							"Waiting for approval: https://github.com/org/repo/pull/7")

						reconcileAndGetCondition(resourceutil.WorksSucceededCondition)
						reconciled := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
						Expect(reconciled).NotTo(BeNil())
						Expect(string(reconciled.Reason)).To(Equal("WorksAwaitingDelivery"))
						Expect(reconciled.Message).To(ContainSubstring("https://github.com/org/repo/pull/7"))
					})

					It("says the Works succeeded once its Work is ready", func() {
						createWorkWithReadyMessage("Ready")

						Expect(string(reconcileAndGetCondition(resourceutil.WorksSucceededCondition).Status)).To(Equal("True"))
					})

					It("ignores a pending Work of a same-named request in another namespace", func() {
						createWorkWithReadyMessage("Ready")
						createPendingWork("other-namespace-work", pipelineNamespace, map[string]string{
							v1alpha1.PromiseNameLabel:       promise.GetName(),
							v1alpha1.ResourceNameLabel:      resReq.GetName(),
							v1alpha1.WorkTypeLabel:          v1alpha1.WorkTypeResource,
							v1alpha1.ResourceNamespaceLabel: "team-b",
						})

						Expect(string(reconcileAndGetCondition(resourceutil.WorksSucceededCondition).Status)).To(Equal("True"))
					})

					It("ignores a Work left in the request's own namespace", func() {
						createWorkWithReadyMessage("Ready")
						createPendingWork("orphaned-work", resReq.GetNamespace(), map[string]string{
							v1alpha1.PromiseNameLabel:  promise.GetName(),
							v1alpha1.ResourceNameLabel: resReq.GetName(),
							v1alpha1.WorkTypeLabel:     v1alpha1.WorkTypeResource,
						})

						Expect(string(reconcileAndGetCondition(resourceutil.WorksSucceededCondition).Status)).To(Equal("True"))
					})
				})
			}

			Context("Ready, Reconciling and Stalled", func() {
				createWorkWithConditions := func(conditions ...metav1.Condition) {
					GinkgoHelper()
					work.Status = v1alpha1.WorkStatus{Conditions: conditions}
					Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
					Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())
				}

				reconcileAndGetRequest := func() *unstructured.Unstructured {
					GinkgoHelper()
					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
					return resReq
				}

				makeRequestReady := func() {
					GinkgoHelper()
					setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
					createWorkWithConditions(metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Message: "Ready"})
					request := reconcileAndGetRequest()
					Expect(resourceutil.GetCondition(request, "Ready").Status).To(Equal(metav1.ConditionTrue))
				}

				It("is Ready at the current generation once the workflow completed and the Works succeeded", func() {
					makeRequestReady()

					request := reconcileAndGetRequest()
					Expect(resourceutil.GetObservedGeneration(request)).To(Equal(request.GetGeneration()))
					Expect(resourceutil.GetCondition(request, "Ready")).To(SatisfyAll(
						HaveField("Status", metav1.ConditionTrue),
						HaveField("Reason", "ReconciliationSucceeded"),
						HaveField("ObservedGeneration", request.GetGeneration()),
					))
					Expect(resourceutil.GetCondition(request, "Reconciling")).To(SatisfyAll(
						HaveField("Status", metav1.ConditionFalse),
						HaveField("ObservedGeneration", request.GetGeneration()),
					))
					Expect(resourceutil.GetCondition(request, "Stalled")).To(SatisfyAll(
						HaveField("Status", metav1.ConditionFalse),
						HaveField("ObservedGeneration", request.GetGeneration()),
					))
				})

				It("is Stalled, naming the pipeline, when the configure workflow failed", func() {
					setConfigureWorkflowAsFailed(resReq, "first-pipeline")

					request := reconcileAndGetRequest()
					Expect(resourceutil.GetCondition(request, "Stalled")).To(SatisfyAll(
						HaveField("Status", metav1.ConditionTrue),
						HaveField("Reason", "ConfigureWorkflowFailed"),
						HaveField("Message", ContainSubstring("first-pipeline")),
					))
					Expect(resourceutil.GetCondition(request, "Ready").Status).To(Equal(metav1.ConditionFalse))
					Expect(resourceutil.GetCondition(request, "Reconciling").Status).To(Equal(metav1.ConditionFalse))
				})

				It("is Reconciling at the new generation while the workflow runs after a spec change, and keeps the old Ready", func() {
					makeRequestReady()

					resReq.SetGeneration(2)
					Expect(unstructured.SetNestedField(resReq.Object, "large", "spec", "size")).To(Succeed())
					Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())
					controller.SetReconcileConfigureWorkflow(workflow.ReconcileConfigure)

					request := reconcileAndGetRequest()
					Expect(resourceutil.GetConfigureWorkflowCompletedConditionStatus(request)).To(Equal(metav1.ConditionFalse))
					Expect(resourceutil.GetObservedGeneration(request)).To(Equal(int64(2)))
					Expect(resourceutil.GetCondition(request, "Reconciling")).To(SatisfyAll(
						HaveField("Status", metav1.ConditionTrue),
						HaveField("Reason", "WorkflowRunning"),
						HaveField("ObservedGeneration", int64(2)),
					))
					Expect(resourceutil.GetCondition(request, "Ready")).To(SatisfyAll(
						HaveField("Status", metav1.ConditionTrue),
						HaveField("ObservedGeneration", int64(1)),
					))
				})

				It("is Reconciling while the request is paused", func() {
					makeRequestReady()

					resReq.SetLabels(map[string]string{"kratix.io/paused": "true"})
					Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())

					request := reconcileAndGetRequest()
					Expect(resourceutil.GetCondition(request, "Reconciling")).To(SatisfyAll(
						HaveField("Status", metav1.ConditionTrue),
						HaveField("Reason", "Paused"),
					))
					Expect(resourceutil.GetCondition(request, "Ready").Status).To(Equal(metav1.ConditionFalse))
					Expect(resourceutil.GetCondition(request, "Stalled").Status).To(Equal(metav1.ConditionFalse))
				})

				It("is Stalled when a Work is failing", func() {
					createWorkWithConditions(metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Message: "Failing"})

					request := reconcileAndGetRequest()
					Expect(resourceutil.GetCondition(request, "Stalled")).To(SatisfyAll(
						HaveField("Status", metav1.ConditionTrue),
						HaveField("Reason", "WorksFailing"),
					))
					Expect(resourceutil.GetCondition(request, "Ready").Status).To(Equal(metav1.ConditionFalse))
				})

				It("is Stalled when a Work is misplaced", func() {
					createWorkWithConditions(
						metav1.Condition{Type: "ScheduleSucceeded", Status: metav1.ConditionFalse, Reason: "DestinationSelectorMismatch"},
						metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Misplaced", Message: "Misplaced"},
					)

					request := reconcileAndGetRequest()
					Expect(resourceutil.GetCondition(request, "Stalled")).To(SatisfyAll(
						HaveField("Status", metav1.ConditionTrue),
						HaveField("Reason", "WorksMisplaced"),
					))
					Expect(resourceutil.GetCondition(request, "Ready").Status).To(Equal(metav1.ConditionFalse))
				})

				It("is Stalled, naming the Work, when a Work could not be scheduled", func() {
					createWorkWithConditions(
						metav1.Condition{Type: "ScheduleSucceeded", Status: metav1.ConditionFalse, Reason: "UnscheduledWorkloads"},
						metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: "UnscheduledWorkloads", Message: "Pending"},
					)

					request := reconcileAndGetRequest()
					Expect(resourceutil.GetCondition(request, "Stalled")).To(SatisfyAll(
						HaveField("Status", metav1.ConditionTrue),
						HaveField("Reason", "WorksUnscheduled"),
						HaveField("Message", ContainSubstring("test")),
					))
					Expect(resourceutil.GetCondition(request, "Ready").Status).To(Equal(metav1.ConditionFalse))
				})
			})
		})

		Describe("HealthChecksSucceeded", func() {
			healthCondition := func() *metav1.Condition {
				GinkgoHelper()
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				return resourceutil.GetCondition(resReq, resourceutil.HealthChecksSucceededCondition)
			}

			When("the resource expects health records at a promise version", func() {
				BeforeEach(func() {
					Expect(unstructured.SetNestedMap(resReq.Object, map[string]any{
						"expectedPromiseVersion": "v2.0.0",
						"healthDefinitions":      int64(1),
					}, "status", "healthStatus")).To(Succeed())
					Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())
				})

				It("counts the placed health checks and mirrors the condition onto the binding", func() {
					work := createWorkForResource(promise, resReq, "test", 1)
					placeWorkGroup(work, 0, "worker-1")

					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					condition := healthCondition()
					Expect(condition).NotTo(BeNil())
					Expect(getResourceHealthStatus(resReq)).To(HaveKeyWithValue("expectedRecords", int64(1)))
					Expect(string(condition.Status)).To(Equal("Unknown"))
					Expect(condition.Reason).To(Equal("WaitingForRecords"))
					Expect(condition.Message).To(Equal("0 of 1 records have reported at v2.0.0"))

					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					Expect(binding.Status).To(MatchFields(IgnoreExtras, Fields{
						"HealthStatus": Equal(&v1alpha1.ResourceBindingHealthStatus{
							ExpectedPromiseVersion: "v2.0.0",
							ExpectedRecords:        ptr.To(int64(1)),
						}),
						"Conditions": ContainElement(metav1.Condition{
							Type:               string(condition.Type),
							Status:             metav1.ConditionStatus(condition.Status),
							Reason:             condition.Reason,
							Message:            condition.Message,
							LastTransitionTime: condition.LastTransitionTime,
						}),
					}))
				})

				It("requeues without an error when another writer updated the binding first", func() {
					work := createWorkForResource(promise, resReq, "test", 1)
					placeWorkGroup(work, 0, "worker-1")
					conflicting := &bindingHealthConflictClient{Client: fakeK8sClient, conflicts: 1}
					reconciler.Client = conflicting

					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(conflicting.conflicts).To(BeZero(), "the binding update never conflicted")

					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					Expect(binding.Status.HealthStatus).To(Equal(&v1alpha1.ResourceBindingHealthStatus{
						ExpectedPromiseVersion: "v2.0.0",
						ExpectedRecords:        ptr.To(int64(1)),
					}))
				})

				It("waits while the health checks are not placed on any destination", func() {
					createWorkForResource(promise, resReq, "test", 1)

					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					condition := healthCondition()
					Expect(condition).NotTo(BeNil())
					Expect(getResourceHealthStatus(resReq)).To(HaveKeyWithValue("expectedRecords", int64(0)))
					Expect(string(condition.Status)).To(Equal("Unknown"))
					Expect(condition.Reason).To(Equal("WaitingForRecords"))
					Expect(condition.Message).To(Equal("health checks for v2.0.0 have not been placed on a destination yet"))
				})
			})

			When("the resource does not expect health records at a promise version", func() {
				It("writes the usual conditions without an expected count or a health condition", func() {
					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					Expect(healthCondition()).To(BeNil())
					_, found, err := unstructured.NestedInt64(resReq.Object, "status", "healthStatus", "expectedRecords")
					Expect(err).NotTo(HaveOccurred())
					Expect(found).To(BeFalse())
					worksSucceeded := resourceutil.GetCondition(resReq, resourceutil.WorksSucceededCondition)
					Expect(worksSucceeded).NotTo(BeNil())
					Expect(string(worksSucceeded.Status)).To(Equal("True"))
				})
			})

			Describe("the Work watch", func() {
				resourceWork := func(promiseName string, labels map[string]string) *v1alpha1.Work {
					workLabels := map[string]string{
						v1alpha1.PromiseNameLabel:  promiseName,
						v1alpha1.ResourceNameLabel: "my-rr",
					}
					for key, value := range labels {
						workLabels[key] = value
					}
					return &v1alpha1.Work{ObjectMeta: metav1.ObjectMeta{Name: "work-x", Namespace: "team-a", Labels: workLabels}}
				}

				requestsFor := func(work *v1alpha1.Work) []reconcile.Request {
					return controller.WorkToResourceRequest(promise.GetName())(ctx, work)
				}

				It("maps a Work of the promise's resource to that resource in the Work's namespace", func() {
					Expect(requestsFor(resourceWork(promise.GetName(), nil))).To(ConsistOf(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "my-rr"}}))
				})

				It("maps a Work in a pipeline namespace to the resource namespace it records", func() {
					work := resourceWork(promise.GetName(), map[string]string{v1alpha1.ResourceNamespaceLabel: "default"})
					Expect(requestsFor(work)).To(ConsistOf(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "my-rr"}}))
				})

				It("ignores Works of other promises, promise-level Works and dry-run summary Works", func() {
					Expect(requestsFor(resourceWork("another-promise", nil))).To(BeEmpty())

					promiseLevel := resourceWork(promise.GetName(), nil)
					delete(promiseLevel.Labels, v1alpha1.ResourceNameLabel)
					Expect(requestsFor(promiseLevel)).To(BeEmpty())

					Expect(requestsFor(resourceWork(promise.GetName(), map[string]string{v1alpha1.DryRunSummaryLabel: "true"}))).To(BeEmpty())
				})
			})

			Describe("the WorkPlacement watch", func() {
				placement := func(promiseName, resourceName string) *v1alpha1.WorkPlacement {
					return &v1alpha1.WorkPlacement{
						ObjectMeta: metav1.ObjectMeta{Name: "placement", Namespace: "team-a"},
						Spec:       v1alpha1.WorkPlacementSpec{PromiseName: promiseName, ResourceName: resourceName},
					}
				}

				It("maps a placement of the promise's resource to that resource", func() {
					requests := controller.WorkPlacementToResourceRequest(fakeK8sClient, promise.GetName())(ctx, placement(promise.GetName(), "my-rr"))
					Expect(requests).To(ConsistOf(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "my-rr"}}))
				})

				It("maps to the resource namespace recorded on the work when the promise sets no pipeline namespace", func() {
					Expect(fakeK8sClient.Create(ctx, &v1alpha1.Work{ObjectMeta: metav1.ObjectMeta{
						Name: "work-x", Namespace: "kratix-pipelines", Labels: map[string]string{v1alpha1.ResourceNamespaceLabel: "default"},
					}})).To(Succeed())
					labelled := placement(promise.GetName(), "my-rr")
					labelled.Namespace = "kratix-pipelines"
					labelled.Labels = map[string]string{"kratix.io/work": "work-x"}

					requests := controller.WorkPlacementToResourceRequest(fakeK8sClient, promise.GetName())(ctx, labelled)
					Expect(requests).To(ConsistOf(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "my-rr"}}))
				})

				It("ignores placements of other promises and of promise-level works", func() {
					mapFn := controller.WorkPlacementToResourceRequest(fakeK8sClient, promise.GetName())
					Expect(mapFn(ctx, placement("another-promise", "my-rr"))).To(BeEmpty())
					Expect(mapFn(ctx, placement(promise.GetName(), ""))).To(BeEmpty())
				})

				When("the promise runs its pipelines in a dedicated namespace", func() {
					var pipelinePromise *v1alpha1.Promise

					BeforeEach(func() {
						pipelinePromise = promise.DeepCopy()
						pipelinePromise.Spec.Workflows.Config.PipelineNamespace = "team-a"
					})

					It("maps the placement to the resource namespace recorded on its work", func() {
						Expect(fakeK8sClient.Create(ctx, &v1alpha1.Work{ObjectMeta: metav1.ObjectMeta{
							Name: "work-x", Namespace: "team-a", Labels: map[string]string{v1alpha1.ResourceNamespaceLabel: "default"},
						}})).To(Succeed())
						labelled := placement(promise.GetName(), "my-rr")
						labelled.Labels = map[string]string{"kratix.io/work": "work-x"}

						requests := controller.WorkPlacementToResourceRequest(fakeK8sClient, pipelinePromise.GetName())(ctx, labelled)
						Expect(requests).To(ConsistOf(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "my-rr"}}))
					})

					It("maps to the placement namespace when the work records no resource namespace", func() {
						Expect(fakeK8sClient.Create(ctx, &v1alpha1.Work{ObjectMeta: metav1.ObjectMeta{
							Name: "work-y", Namespace: "team-a",
						}})).To(Succeed())
						labelled := placement(promise.GetName(), "my-rr")
						labelled.Labels = map[string]string{"kratix.io/work": "work-y"}

						requests := controller.WorkPlacementToResourceRequest(fakeK8sClient, pipelinePromise.GetName())(ctx, labelled)
						Expect(requests).To(ConsistOf(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "my-rr"}}))
					})

					It("maps to the placement namespace when the work is already gone", func() {
						labelled := placement(promise.GetName(), "my-rr")
						labelled.Labels = map[string]string{"kratix.io/work": "missing"}

						requests := controller.WorkPlacementToResourceRequest(fakeK8sClient, pipelinePromise.GetName())(ctx, labelled)
						Expect(requests).To(ConsistOf(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "my-rr"}}))
					})
				})
			})
		})

		Describe("Workflows", func() {
			When("there are no resource configure pipelines", func() {
				BeforeEach(func() {
					promise.Spec.Workflows.Resource.Configure = nil
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
					createPromiseRevision(fakeK8sClient, promise, "v1.1.0")
				})

				It("clears the workflow pipeline status", func() {
					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

					pipelines, _, err := unstructured.NestedSlice(resReq.Object, "status", "kratix", "workflows", "configure", "pipelines")
					Expect(err).NotTo(HaveOccurred())
					Expect(pipelines).To(BeEmpty())
				})

				It("removes workflow counters left behind by an older Kratix", func() {
					resourceutil.SetStatus(resReq, l,
						"workflows", int64(1),
						"workflowsSucceeded", int64(1),
						"workflowsFailed", int64(0),
					)
					Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

					Expect(resReq.Object["status"]).NotTo(SatisfyAny(
						HaveKey("workflows"),
						HaveKey("workflowsSucceeded"),
						HaveKey("workflowsFailed"),
					))
				})
			})

			It("initialises kratix workflow pipelines to pending before workflow reconciliation", func() {
				request := ctrl.Request{NamespacedName: resReqNameNamespace}
				result, err := reconciler.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				workflows, found, err := unstructured.NestedSlice(resReq.Object, "status", "kratix", "workflows", "configure", "pipelines")
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue())
				Expect(workflows).To(HaveLen(1))
				Expect(workflows[0]).To(SatisfyAll(
					HaveKeyWithValue("name", "first-pipeline"),
					HaveKeyWithValue("phase", v1alpha1.WorkflowPhasePending),
					HaveKeyWithValue("lastTransitionTime", Not(BeEmpty())),
				))
			})

			When("a Job for the workflow is still running and the pipelines no longer match the status", func() {
				var runningJob *batchv1.Job

				BeforeEach(func() {
					Expect(unstructured.SetNestedSlice(resReq.Object, []any{
						map[string]any{
							"name":  "old-pipeline",
							"phase": v1alpha1.WorkflowPhaseRunning,
							"job":   "old-pipeline-job",
						},
					}, "status", "kratix", "workflows", "configure", "pipelines")).To(Succeed())
					Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

					runningJob = &batchv1.Job{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "old-pipeline-job",
							Namespace: resReq.GetNamespace(),
							Labels: map[string]string{
								v1alpha1.WorkflowTypeLabel: string(v1alpha1.WorkflowTypeResource),
								v1alpha1.PromiseNameLabel:  promise.GetName(),
								v1alpha1.ResourceNameLabel: resReq.GetName(),
							},
						},
						Status: batchv1.JobStatus{Active: 1},
					}
					Expect(fakeK8sClient.Create(ctx, runningJob)).To(Succeed())
				})

				It("leaves the pipeline status alone while the Job is running", func() {
					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
					pipelines, _, err := unstructured.NestedSlice(resReq.Object, "status", "kratix", "workflows", "configure", "pipelines")
					Expect(err).NotTo(HaveOccurred())
					Expect(pipelines).To(HaveLen(1))
					Expect(pipelines[0]).To(SatisfyAll(
						HaveKeyWithValue("name", "old-pipeline"),
						HaveKeyWithValue("phase", v1alpha1.WorkflowPhaseRunning),
						HaveKeyWithValue("job", "old-pipeline-job"),
					))
				})

				It("resets the pipeline status to pending once the Job has finished", func() {
					runningJob.Status.Active = 0
					runningJob.Status.Conditions = []batchv1.JobCondition{{
						Type:   batchv1.JobComplete,
						Status: v1.ConditionTrue,
					}}
					Expect(fakeK8sClient.Status().Update(ctx, runningJob)).To(Succeed())

					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
					pipelines, _, err := unstructured.NestedSlice(resReq.Object, "status", "kratix", "workflows", "configure", "pipelines")
					Expect(err).NotTo(HaveOccurred())
					Expect(pipelines).To(HaveLen(1))
					Expect(pipelines[0]).To(SatisfyAll(
						HaveKeyWithValue("name", "first-pipeline"),
						HaveKeyWithValue("phase", v1alpha1.WorkflowPhasePending),
					))
				})
			})

			When("the resource request has workflow counters left behind by an older Kratix", func() {
				It("removes them from the status", func() {
					resourceutil.SetStatus(resReq, l,
						"workflows", int64(1),
						"workflowsSucceeded", int64(0),
						"workflowsFailed", int64(1),
					)
					Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())
					setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)

					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

					Expect(resReq.Object["status"]).NotTo(SatisfyAny(
						HaveKey("workflows"),
						HaveKey("workflowsSucceeded"),
						HaveKey("workflowsFailed"),
					))
				})
			})
		})
	})

	When("the promise is paused", func() {
		BeforeEach(func() {
			promise.Labels = map[string]string{
				"kratix.io/paused": "true",
			}
			Expect(fakeK8sClient.Update(context.TODO(), promise)).To(Succeed())
			reconcileConfigureOptsArg = workflow.Opts{}

			yamlFile, err := os.ReadFile(resourceRequestPath)
			Expect(err).ToNot(HaveOccurred())
			resReq = &unstructured.Unstructured{}
			Expect(yaml.Unmarshal(yamlFile, resReq)).To(Succeed())
			resReq.SetName("paused-resource")
			resReqNameNamespace = client.ObjectKeyFromObject(resReq)

			Expect(fakeK8sClient.Create(ctx, resReq)).To(Succeed())
		})

		When("the resource is created", func() {
			It("pauses the reconciliation for the resource", func() {
				result, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				By("not creating any workflow resource objects", func() {
					Expect(reconcileConfigureOptsArg.Resources).To(BeEmpty())
				})

				By("setting 'paused' for the reconciled status.condition", func() {
					verifyPauseReconciliationStatus(resReq, resReqNameNamespace)
				})

				By("publishing event", func() {
					Expect(eventRecorder.Events).To(Receive(ContainSubstring(
						"Warning PausedReconciliation 'kratix.io/paused' label set to 'true' for promise; pausing reconciliation for this resource request",
					)))
				})
			})
		})

		When("the resource is updated", func() {
			BeforeEach(func() {
				result, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				resReq.SetGeneration(10)
				Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())
			})

			It("pauses the reconciliation for the resource", func() {
				result, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				By("not creating any workflow resource objects", func() {
					Expect(reconcileConfigureOptsArg.Resources).To(BeEmpty())
				})

				By("setting 'paused' for the reconciled status.condition", func() {
					verifyPauseReconciliationStatus(resReq, resReqNameNamespace)
				})

				By("publishing event", func() {
					Expect(eventRecorder.Events).To(Receive(ContainSubstring(
						"Warning PausedReconciliation 'kratix.io/paused' label set to 'true' for promise; pausing reconciliation for this resource request",
					)))
				})
			})
		})
	})

	When("the resource request is paused", func() {
		BeforeEach(func() {
			Expect(fakeK8sClient.Update(context.TODO(), promise)).To(Succeed())
			reconcileConfigureOptsArg = workflow.Opts{}

			yamlFile, err := os.ReadFile(resourceRequestPath)
			Expect(err).ToNot(HaveOccurred())
			resReq = &unstructured.Unstructured{}
			Expect(yaml.Unmarshal(yamlFile, resReq)).To(Succeed())
			resReq.SetName("paused-resource-test")
			resReq.SetLabels(map[string]string{"kratix.io/paused": "true"})
			resReqNameNamespace = client.ObjectKeyFromObject(resReq)

			Expect(fakeK8sClient.Create(ctx, resReq)).To(Succeed())
		})

		When("the resource is updated", func() {
			BeforeEach(func() {
				result, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				resReq.SetGeneration(10)
				Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())
			})

			It("pauses the reconciliation for the resource", func() {
				result, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				By("not creating any workflow resource objects", func() {
					Expect(reconcileConfigureOptsArg.Resources).To(BeEmpty())
				})

				By("setting 'paused' for the reconciled status.condition", func() {
					verifyPauseReconciliationStatus(resReq, resReqNameNamespace)
				})

				By("publishing event", func() {
					Expect(eventRecorder.Events).To(Receive(ContainSubstring(
						"Warning PausedReconciliation 'kratix.io/paused' label set to 'true' for this resource request; pausing reconciliation",
					)))
				})
			})
		})

		When("the promise is updated", func() {
			BeforeEach(func() {
				result, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				promise.Spec.Workflows.Promise.Configure = []unstructured.Unstructured{}
				Expect(fakeK8sClient.Update(context.TODO(), promise)).To(Succeed())
			})

			It("pauses the reconciliation for the resource", func() {
				result, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				By("not creating any workflow resource objects", func() {
					Expect(reconcileConfigureOptsArg.Resources).To(BeEmpty())
				})

				By("setting 'paused' for the reconciled status.condition", func() {
					verifyPauseReconciliationStatus(resReq, resReqNameNamespace)
				})

				By("publishing event", func() {
					Expect(eventRecorder.Events).To(Receive(ContainSubstring(
						"Warning PausedReconciliation 'kratix.io/paused' label set to 'true' for this resource request; pausing reconciliation",
					)))
				})
			})
		})
	})

	When("the resource workflow is suspended", func() {
		BeforeEach(func() {
			yamlFile, err := os.ReadFile(resourceRequestPath)
			Expect(err).ToNot(HaveOccurred())
			resReq = &unstructured.Unstructured{}
			Expect(yaml.Unmarshal(yamlFile, resReq)).To(Succeed())
			resReq.SetName("suspended-resource")

			Expect(fakeK8sClient.Create(ctx, resReq)).To(Succeed())
			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
			resReq.SetFinalizers([]string{
				"kratix.io/work-cleanup",
				"kratix.io/workflows-cleanup",
				"kratix.io/delete-workflows",
				"kratix.io/resource-binding-cleanup",
			})
			resourceLabels := resReq.GetLabels()
			if resourceLabels == nil {
				resourceLabels = map[string]string{}
			}
			resourceLabels[v1alpha1.PromiseNameLabel] = promise.GetName()
			resourceLabels[v1alpha1.WorkflowSuspendedLabel] = "true"
			resReq.SetLabels(resourceLabels)
			Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())
			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

			_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
			Expect(err).NotTo(HaveOccurred())
			_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
			Expect(err).NotTo(HaveOccurred())

			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
			workflows, _, err := unstructured.NestedSlice(resReq.Object, "status", "kratix", "workflows", "configure", "pipelines")
			Expect(err).NotTo(HaveOccurred())

			firstPipeline := workflows[0].(map[string]any)
			firstPipeline["phase"] = v1alpha1.WorkflowPhaseSuspended
			firstPipeline["message"] = "waiting for approval"
			workflows[0] = firstPipeline

			Expect(unstructured.SetNestedSlice(resReq.Object, workflows, "status", "kratix", "workflows", "configure", "pipelines")).To(Succeed())
			Expect(resourceutil.SetKratixWorkflowsInt64Status(resReq, "suspendedGeneration", 1)).To(Succeed())
			Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())
		})

		It("marks the resource request as suspended", func() {
			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			By("setting the reconciled condition to suspended", func() {
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				reconciled := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
				Expect(reconciled).NotTo(BeNil())
				Expect(reconciled.Status).To(Equal(metav1.ConditionUnknown))
				Expect(reconciled.Reason).To(Equal("WorkflowSuspended"))
				Expect(reconciled.Message).To(Equal("Suspended"))
			})

			By("publishing an event", func() {
				Expect(aggregateEvents(eventRecorder.Events)).To(ContainSubstring(
					"Warning WorkflowSuspended 'kratix.io/workflow-suspended' label set to 'true' for resource request; skipping reconciliation",
				))
			})
		})

		It("resumes the suspended workflow when the reconciliation interval elapses", func() {
			setConfigureWorkflowStatus(resReq, metav1.ConditionTrue, time.Now().Add(-reconciler.ReconciliationInterval).Add(-time.Minute))

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
			Expect(resReq.GetLabels()[resourceutil.ManualReconciliationLabel]).To(Equal("true"))
			Expect(resReq.GetLabels()[v1alpha1.WorkflowSuspendedLabel]).To(Equal("true"))

			result, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
			Expect(resReq.GetLabels()[v1alpha1.WorkflowSuspendedLabel]).To(BeEmpty())
			Expect(resReq.GetLabels()[resourceutil.WorkflowRunFromStartLabel]).To(Equal("true"))
		})

		It("still resumes the suspended workflow when an operator sets the manual-reconciliation label directly", func() {
			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
			resourceLabels := resReq.GetLabels()
			resourceLabels[resourceutil.ManualReconciliationLabel] = "true"
			resReq.SetLabels(resourceLabels)
			Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
			Expect(resReq.GetLabels()[v1alpha1.WorkflowSuspendedLabel]).To(BeEmpty())
			Expect(resReq.GetLabels()[resourceutil.WorkflowRunFromStartLabel]).To(Equal("true"))
			workflows, found, err := unstructured.NestedSlice(resReq.Object, "status", "kratix", "workflows", "configure", "pipelines")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(workflows[0]).To(SatisfyAll(
				HaveKeyWithValue("name", "first-pipeline"),
				HaveKeyWithValue("phase", v1alpha1.WorkflowPhasePending),
			))
		})

		It("removes the suspend label when the resource request spec has changed", func() {
			resReq.SetGeneration(2)
			Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
			Expect(err).NotTo(HaveOccurred())
			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
			Expect(resReq.GetLabels()[v1alpha1.WorkflowSuspendedLabel]).To(BeEmpty())
			Expect(resReq.GetLabels()[resourceutil.WorkflowRunFromStartLabel]).To(Equal("true"))
			workflows, found, err := unstructured.NestedSlice(resReq.Object, "status", "kratix", "workflows", "configure", "pipelines")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(workflows[0]).To(SatisfyAll(
				HaveKeyWithValue("name", "first-pipeline"),
				HaveKeyWithValue("phase", v1alpha1.WorkflowPhasePending),
			))
		})

		When("the resource request is unpaused while suspended", func() {
			BeforeEach(func() {
				// Simulate the resource request having been paused: set the reconciled condition to paused
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				resourceutil.MarkReconciledPaused(resReq)
				Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())
			})

			It("clears the suspended label, sets workflow restart label, and updates condition to pending", func() {
				_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
				Expect(err).NotTo(HaveOccurred())

				result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())

				By("removing the workflow-suspended label")
				Expect(resReq.GetLabels()).NotTo(HaveKey(v1alpha1.WorkflowSuspendedLabel))

				By("setting the workflow-run-from-start label")
				Expect(resReq.GetLabels()).To(HaveKeyWithValue(resourceutil.WorkflowRunFromStartLabel, "true"))

				By("updating the reconciled condition to pending")
				reconciled := resourceutil.GetCondition(resReq, resourceutil.ReconciledCondition)
				Expect(reconciled).NotTo(BeNil())
				Expect(reconciled.Status).To(Equal(metav1.ConditionUnknown))
				Expect(reconciled.Reason).To(Equal("Unpaused"))
			})
		})

		When("the workflow is being retried", func() {
			It("schedules a reconciliation after the nextRetryAt in the request status", func() {
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				workflows, found, err := unstructured.NestedSlice(resReq.Object, "status", "kratix", "workflows", "configure", "pipelines")
				Expect(found).To(BeTrue())
				Expect(err).ToNot(HaveOccurred())

				workflow := workflows[0].(map[string]any)
				workflow["phase"] = v1alpha1.WorkflowPhaseSuspended
				workflow["nextRetryAt"] = time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
				workflows[0] = workflow

				Expect(unstructured.SetNestedSlice(resReq.Object, workflows, "status", "kratix", "workflows", "configure", "pipelines")).To(Succeed())
				Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

				result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).ToNot(BeZero())
			})

			It("removes the workflow suspended label when the nextRetryAt time is reached", func() {
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				workflows, found, err := unstructured.NestedSlice(resReq.Object, "status", "kratix", "workflows", "configure", "pipelines")
				Expect(found).To(BeTrue())
				Expect(err).ToNot(HaveOccurred())

				workflow := workflows[0].(map[string]any)
				workflow["nextRetryAt"] = time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
				workflows[0] = workflow

				Expect(unstructured.SetNestedSlice(resReq.Object, workflows, "status", "kratix", "workflows", "configure", "pipelines")).To(Succeed())
				Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

				result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: resReqNameNamespace})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				Expect(resReq.GetLabels()).NotTo(HaveKey(v1alpha1.WorkflowSuspendedLabel))
			})
		})
	})

	Describe("PromiseRevision and ResourceBinding behaviour", func() {
		BeforeEach(func() {
			Expect(fakeK8sClient.Delete(ctx, resReq)).To(Succeed())
			resReq = createResourceRequest()
			resReqNameNamespace = client.ObjectKeyFromObject(resReq)
		})

		When("a ResourceBinding already exists", func() {
			const handWrittenName = "my-hand-written-binding"

			BeforeEach(func() {
				createPromiseRevision(fakeK8sClient, promise, "v1.1.0")
				Expect(fakeK8sClient.Create(ctx, &v1alpha1.ResourceBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name:      handWrittenName,
						Namespace: resReq.GetNamespace(),
						Labels: map[string]string{
							"kratix.io/promise-name":  promise.GetName(),
							"kratix.io/resource-name": resReq.GetName(),
						},
					},
					Spec: v1alpha1.ResourceBindingSpec{
						PromiseRef:  v1alpha1.PromiseRef{Name: promise.GetName()},
						ResourceRef: v1alpha1.ResourceRef{Name: resReq.GetName(), Namespace: resReq.GetNamespace()},
						Version:     "v1.1.0",
					},
				})).To(Succeed())
			})

			It("adopts it instead of creating a second one", func() {
				setReconcileConfigureWorkflowToReturnFinished()
				_, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())

				bindings := &v1alpha1.ResourceBindingList{}
				Expect(fakeK8sClient.List(ctx, bindings)).To(Succeed())
				Expect(bindings.Items).To(HaveLen(1))
				Expect(bindings.Items[0].GetName()).To(Equal(handWrittenName))
				Expect(bindings.Items[0].Spec.Version).To(Equal("v1.1.0"))
			})

			It("reconciles the resource at the pinned version", func() {
				setReconcileConfigureWorkflowToReturnFinished()
				_, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())

				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				Expect(resourceutil.GetStatus(resReq, "promiseVersion")).To(Equal("v1.1.0"))
			})

			It("deletes it with the resource request", func() {
				setReconcileConfigureWorkflowToReturnFinished()
				_, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())

				Expect(fakeK8sClient.Delete(ctx, resReq)).To(Succeed())
				_, err = t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).To(MatchError("reconcile loop detected"))

				setReconcileDeleteWorkflowToReturnFinished(resReq)
				_, err = t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())

				bindings := &v1alpha1.ResourceBindingList{}
				Expect(fakeK8sClient.List(ctx, bindings)).To(Succeed())
				Expect(bindings.Items).To(BeEmpty())
			})
		})

		When("the binding pins a revision that differs from the Promise label", func() {
			BeforeEach(func() {
				promise.Labels[v1alpha1.PromiseVersionLabel] = "v3.0.0"
				deletePipeline := promise.Spec.Workflows.Resource.Configure[0].DeepCopy()
				deletePipeline.SetName("delete-pipeline")
				promise.Spec.Workflows.Resource.Delete = []unstructured.Unstructured{*deletePipeline}
				Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
				createPromiseRevision(fakeK8sClient, promise, "v2.0.0")
				createResourceBinding(fakeK8sClient, promise, resReq, "v2.0.0")
			})

			It("adds the revision version to the configure job, not the label", func() {
				_, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())

				Expect(reconcileConfigureOptsArg.Resources).To(HaveLen(1))
				expectPromiseVersionOnEveryContainer(reconcileConfigureOptsArg.Resources[0].Job, "v2.0.0")
			})

			It("adds the revision version to the delete job, not the label", func() {
				setReconcileConfigureWorkflowToReturnFinished()
				_, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())

				Expect(fakeK8sClient.Delete(ctx, resReq)).To(Succeed())
				_, err = t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).To(MatchError("reconcile loop detected"))

				setReconcileDeleteWorkflowToReturnFinished(resReq)
				_, err = t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())

				Expect(reconcileDeleteOptsArg.Resources).To(HaveLen(1))
				expectPromiseVersionOnEveryContainer(reconcileDeleteOptsArg.Resources[0].Job, "v2.0.0")
			})
		})

		When("the resource name is too long to be a label value", func() {
			It("can still generate a valid label value", func() {
				longName := strings.Repeat("a", 70)
				value := controller.ResourceNameLabelValue(longName)

				Expect(value).NotTo(Equal(longName))
				Expect(len(value)).To(BeNumerically("<=", content.LabelValueMaxLength))
			})

			It("leaves resource names that are within limit unchanged", func() {
				Expect(controller.ResourceNameLabelValue("example")).To(Equal("example"))
				Expect(controller.ResourceNameLabelValue(strings.Repeat("a", 63))).To(Equal(strings.Repeat("a", 63)))
			})
		})

		When("creating a new resource", func() {
			When("there is a promise revision marked as latest", func() {
				It("reconciles", func() {
					defaultBindingVersion := "latest"
					promiseVersion := "v1.1.0"
					createPromiseRevision(fakeK8sClient, promise, promiseVersion)

					result, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))

					By("setting the correct finalizers in the resource request", func() {
						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
						Expect(resReq.GetFinalizers()).To(ConsistOf(
							"kratix.io/work-cleanup",
							"kratix.io/workflows-cleanup",
							"kratix.io/delete-workflows",
							"kratix.io/resource-binding-cleanup",
						))
					})

					By("creating a resource binding for this resource request pinned to latest", func() {
						binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
						Expect(binding.Spec.PromiseRef.Name).To(Equal(promise.GetName()))
						Expect(binding.Spec.ResourceRef.Name).To(Equal(resReqNameNamespace.Name))
						Expect(binding.Spec.ResourceRef.Namespace).To(Equal(resReqNameNamespace.Namespace))
						Expect(binding.Spec.Version).To(Equal(defaultBindingVersion))
					})

					By("running the promise workflows successfully", func() {
						setReconcileConfigureWorkflowToReturnFinished()
						result, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{}))
					})

					By("setting the promise and binding version in the resource status", func() {
						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
						Expect(resourceutil.GetStatus(resReq, "promiseVersion")).To(Equal(promiseVersion))
						Expect(resourceutil.GetStatus(resReq, "resourceBindingVersion")).To(Equal(defaultBindingVersion))
					})

					By("publishing events", func() {
						events := aggregateEvents(eventRecorder.Events)
						Expect(events).To(SatisfyAll(
							ContainSubstring(
								"Normal BindingCreated Binding example-redis-e7f90 created for promise redis version latest",
							),
							ContainSubstring(
								"Normal ResourceBindingVersionUpdated Resource binding version updated to latest",
							),
						))
					})

					By("deleting the resource request", func() {
						Expect(fakeK8sClient.Delete(ctx, resReq)).To(Succeed())
						_, err = t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).To(MatchError("reconcile loop detected"))

						setReconcileDeleteWorkflowToReturnFinished(resReq)
						result, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(result).To(Equal(ctrl.Result{}))
						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(MatchError(ContainSubstring("not found")))
					})
				})
			})

			When("there is no promise revision marked as latest", func() {
				It("returns a reconciliation error", func() {
					deletePromiseRevisionsForPromise(promise.GetName())

					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).To(MatchError(ContainSubstring("cannot find any PromiseRevision for Promise redis with status.latest set to true")))
					Expect(eventRecorder.Events).To(Receive(ContainSubstring(
						"Warning FailedPromiseRevisionLookup cannot find any PromiseRevision for Promise redis with status.latest set to true",
					)))
				})
			})

			When("ResourceBindingPinned is true", func() {
				BeforeEach(func() {
					reconciler.ResourceBindingPinned = true
				})

				When("there is a promise revision marked as latest", func() {
					It("sets the binding version to the promise revision version, not latest", func() {
						promiseVersion := "v1.1.0"
						createPromiseRevision(fakeK8sClient, promise, promiseVersion)

						result, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{}))

						binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
						Expect(binding.Spec.Version).To(Equal(promiseVersion))

						By("running the promise workflows successfully", func() {
							setReconcileConfigureWorkflowToReturnFinished()
							result, err := t.reconcileUntilCompletion(reconciler, resReq)
							Expect(err).NotTo(HaveOccurred())
							Expect(result).To(Equal(ctrl.Result{}))
						})

						By("setting the binding version in the resource status", func() {
							Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
							Expect(resourceutil.GetStatus(resReq, "resourceBindingVersion")).To(Equal(promiseVersion))
						})
					})
				})

				When("there is no promise revision marked as latest", func() {
					It("returns a reconciliation error", func() {
						deletePromiseRevisionsForPromise(promise.GetName())

						_, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).To(MatchError(ContainSubstring("cannot find any PromiseRevision for Promise redis with status.latest set to true")))
					})
				})
			})
		})

		When("the resource was created from a revision but the resource binding doesn't exist", func() {
			When("the resource is reconciled", func() {
				const promiseVersion = "v0.0.1"

				BeforeEach(func() {
					createPromiseRevision(fakeK8sClient, promise, promiseVersion)
					createPromiseRevision(fakeK8sClient, promise, "v1.1.0")

					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
					resourceutil.SetStatus(resReq, l, "promiseVersion", promiseVersion)
				})

				It("recreates the resource binding using `latest` if the previous binding was `latest`", func() {
					resourceutil.SetStatus(resReq, l, "resourceBindingVersion", "latest")
					Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

					result, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))

					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					Expect(binding.Spec.PromiseRef.Name).To(Equal(promise.GetName()))
					Expect(binding.Spec.ResourceRef.Name).To(Equal(resReqNameNamespace.Name))
					Expect(binding.Spec.ResourceRef.Namespace).To(Equal(resReqNameNamespace.Namespace))
					Expect(binding.Spec.Version).To(Equal("latest"))
				})

				It("recreates the resource binding using the version if the previous binding was versioned", func() {
					resourceutil.SetStatus(resReq, l, "resourceBindingVersion", promiseVersion)
					Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

					result, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))

					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					Expect(binding.Spec.PromiseRef.Name).To(Equal(promise.GetName()))
					Expect(binding.Spec.ResourceRef.Name).To(Equal(resReqNameNamespace.Name))
					Expect(binding.Spec.ResourceRef.Namespace).To(Equal(resReqNameNamespace.Namespace))
					Expect(binding.Spec.Version).To(Equal(promiseVersion))
				})

				It("restores Status.LastAppliedVersion from the resource status promiseVersion", func() {
					resourceutil.SetStatus(resReq, l, "resourceBindingVersion", "latest")
					Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

					result, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))

					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					Expect(binding.Status.LastAppliedVersion).To(Equal(promiseVersion))
				})

				When("ResourceBindingPinned is true", func() {
					BeforeEach(func() {
						reconciler.ResourceBindingPinned = true
					})

					It("restores the version from status regardless of the pinned strategy", func() {
						resourceutil.SetStatus(resReq, l, "resourceBindingVersion", promiseVersion)
						Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

						result, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{}))

						binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
						Expect(binding.Spec.Version).To(Equal(promiseVersion))
					})
				})
			})

			When("the PromiseRevision from resource status doesn't exist", func() {
				It("returns a reconciliation error", func() {
					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
					resourceutil.SetStatus(resReq, l, "promiseVersion", "v2.0.0")
					Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).To(MatchError(ContainSubstring("cannot find a PromiseRevision for Promise redis with version v2.0.0")))
					Expect(eventRecorder.Events).To(Receive(ContainSubstring(
						"Warning FailedPromiseRevisionLookup cannot find a PromiseRevision for Promise redis with version v2.0.0",
					)))
				})
			})
		})

		When("updating an existing resource", func() {
			BeforeEach(func() {
				promiseVersion := "v1.1.0"
				createPromiseRevision(fakeK8sClient, promise, promiseVersion)
			})

			When("the corresponding PromiseRevision does not exist", func() {
				It("returns a reconciliation error", func() {
					inexistentPromiseRevisionVersion := "v1.2.0"

					resourceutil.SetStatus(resReq, l, "promiseVersion", inexistentPromiseRevisionVersion)
					Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

					createResourceBinding(fakeK8sClient, promise, resReq, inexistentPromiseRevisionVersion)

					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).To(MatchError(ContainSubstring("cannot find a PromiseRevision for Promise redis with version v1.2.0")))
					Expect(eventRecorder.Events).To(Receive(ContainSubstring(
						"Warning FailedPromiseRevisionLookup cannot find a PromiseRevision for Promise redis with version v1.2.0",
					)))
				})
			})

			When("the PromiseVersion is updated in the ResourceBinding for a pinned resource", func() {
				It("reconciles the resource with the new desired version", func() {
					By("reconciling successfully with version v1.1.0", func() {
						setReconcileConfigureWorkflowToReturnFinished()
						result, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{}))

						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
						Expect(resourceutil.GetStatus(resReq, "promiseVersion")).To(Equal("v1.1.0"))
					})

					upgradedPromiseVersion := "v1.2.0"
					By("registering an upgraded PromiseVersion", func() {
						promiseLabels := promise.GetLabels()
						promiseLabels[v1alpha1.PromiseVersionLabel] = upgradedPromiseVersion
						promise.SetLabels(promiseLabels)
						Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
						createPromiseRevision(fakeK8sClient, promise, upgradedPromiseVersion)
					})

					By("setting the upgraded version in the ResourceBinding to trigger the upgrade", func() {
						resBinding := getResourceBinding(promise.GetName(), resReqNameNamespace)
						resBinding.Spec.Version = upgradedPromiseVersion
						Expect(fakeK8sClient.Update(ctx, resBinding)).To(Succeed())
						Expect(resBinding.Spec.Version).To(Equal(upgradedPromiseVersion))

						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
						Expect(resourceutil.GetStatus(resReq, "promiseVersion")).To(Equal("v1.1.0"))
					})

					By("reconciling the ResourceRequest against the upgraded Promise", func() {
						setReconcileConfigureWorkflowToReturnFinished()
						result, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{}))
					})

					By("updating the Resource Status in the new revision version", func() {
						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
						Expect(resourceutil.GetStatus(resReq, "promiseVersion")).To(Equal(upgradedPromiseVersion))
					})

					By("publishing reconciliation events with the new promise revision", func() {
						eventMsgs := aggregateEvents(eventRecorder.Events)
						eventMsg := "Normal ReconcileSucceeded Resource request reconciled with promise redis version v1.2.0"
						Expect(eventMsgs).To(ContainSubstring(eventMsg))
					})
				})
			})

			When("the PromiseVersion is updated in the ResourceBinding for a resource using the latest PromiseVersion", func() {
				It("reconciles the resource with the current latest version", func() {
					By("reconciling successfully with version v1.1.0", func() {
						setReconcileConfigureWorkflowToReturnFinished()
						result, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{}))

						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
						Expect(resourceutil.GetStatus(resReq, "promiseVersion")).To(Equal("v1.1.0"))
					})

					By("setting the upgraded version in the ResourceBinding to latest", func() {
						resBinding := getResourceBinding(promise.GetName(), resReqNameNamespace)
						resBinding.Spec.Version = "latest"
						Expect(fakeK8sClient.Update(ctx, resBinding)).To(Succeed())

						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
						Expect(resourceutil.GetStatus(resReq, "promiseVersion")).To(Equal("v1.1.0"))
					})

					upgradedPromiseVersion := "v1.2.0"
					By("registering an upgraded PromiseVersion", func() {
						promiseLabels := promise.GetLabels()
						promiseLabels[v1alpha1.PromiseVersionLabel] = upgradedPromiseVersion
						promise.SetLabels(promiseLabels)
						Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
						createPromiseRevision(fakeK8sClient, promise, upgradedPromiseVersion)
					})

					By("reconciling the ResourceRequest against the latest Promise version", func() {
						setReconcileConfigureWorkflowToReturnFinished()
						result, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{}))
					})

					By("updating the Resource Status to the new revision version", func() {
						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
						Expect(resourceutil.GetStatus(resReq, "promiseVersion")).To(Equal(upgradedPromiseVersion))
					})

					By("publishing reconciliation events with the new promise revision", func() {
						eventMsgs := aggregateEvents(eventRecorder.Events)
						eventMsg := "Normal ReconcileSucceeded Resource request reconciled with promise redis version v1.2.0"
						Expect(eventMsgs).To(ContainSubstring(eventMsg))
					})
				})

			})

			When("there are multiple PromiseRevisions for the same PromiseVersion", func() {
				It("errors with a reconciliation error", func() {
					resourceutil.SetStatus(resReq, l, "promiseVersion", "v1.1.0")
					Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())
					createResourceBinding(fakeK8sClient, promise, resReq, "v1.1.0")
					createPromiseRevision(fakeK8sClient, promise, "v1.1.0", promise.GetName()+"-random")

					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).To(MatchError(ContainSubstring("multiple PromiseRevisions for Promise %s with version v1.1.0", promise.GetName())))
				})
			})
		})

		Context("deleting the resource request", func() {
			BeforeEach(func() {
				// This Context is not nested under "updating an existing resource", so we must
				// register a revision here for delete reconciliation (and for tests that pin an applied version).
				createPromiseRevision(fakeK8sClient, promise, "v1.1.0")
			})

			It("also deletes the associated resource binding", func() {
				Expect(fakeK8sClient.Delete(ctx, resReq)).To(Succeed())
				_, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).ToNot(HaveOccurred())
				binding := listBindings(promise.GetName(), resReqNameNamespace)
				Expect(binding.Items).To(BeEmpty())
			})

			When("the binding spec references a missing PromiseRevision but applied version is valid", func() {
				It("deletes the resource request and removes the resource binding", func() {
					appliedVersion := "v1.1.0"
					badDesiredVersion := "v1.2.0"

					resourceutil.SetStatus(resReq, l, "promiseVersion", appliedVersion)
					Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

					createResourceBinding(fakeK8sClient, promise, resReq, badDesiredVersion)
					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					binding.Status.LastAppliedVersion = appliedVersion
					Expect(fakeK8sClient.Status().Update(ctx, binding)).To(Succeed())

					// Without Kratix finalizers, the fake client drops the RR immediately on Delete,
					// so reconcile never runs deleteResources / ensureResourceBindingRemoved.
					addResourceRequestDeleteFinalizers(resReq)

					Expect(fakeK8sClient.Delete(ctx, resReq)).To(Succeed())
					setReconcileConfigureWorkflowToReturnFinished()
					setReconcileDeleteWorkflowToReturnFinished(resReq)
					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).ToNot(HaveOccurred())

					bindings := listBindings(promise.GetName(), resReqNameNamespace)
					Expect(bindings.Items).To(BeEmpty())
				})
			})
		})

		When("updating the resource binding version status", func() {
			const promiseVersion = "v1.1.0"

			BeforeEach(func() {
				createPromiseRevision(fakeK8sClient, promise, promiseVersion)
			})

			When("the resource binding Status.LastAppliedVersion does not yet reflect the current promise version", func() {
				It("updates Status.LastAppliedVersion without setting UpgradeSucceeded on a fresh deployment", func() {
					setReconcileConfigureWorkflowToReturnFinished()
					setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					Expect(binding.Spec.Version).To(Equal("latest"))
					Expect(binding.Status.LastAppliedVersion).To(Equal(promiseVersion))

					cond := apiMeta.FindStatusCondition(binding.Status.Conditions, v1alpha1.UpgradeSucceededCondition)
					Expect(cond).To(BeNil(), "fresh deployments should not set UpgradeSucceeded")
				})
			})

			When("an upgrade is in progress", func() {
				BeforeEach(func() {
					createResourceBinding(fakeK8sClient, promise, resReq, promiseVersion)
					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					binding.Status.LastAppliedVersion = "v1.0.0"
					apiMeta.SetStatusCondition(&binding.Status.Conditions, metav1.Condition{
						Type:   v1alpha1.UpgradeSucceededCondition,
						Status: metav1.ConditionUnknown,
						Reason: v1alpha1.UpgradeInProgressReason,
					})
					Expect(fakeK8sClient.Status().Update(ctx, binding)).To(Succeed())
				})

				It("sets UpgradeSucceeded=True when the configure workflow succeeds", func() {
					setReconcileConfigureWorkflowToReturnFinished()
					setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					Expect(binding.Status.LastAppliedVersion).To(Equal(promiseVersion))

					cond := apiMeta.FindStatusCondition(binding.Status.Conditions, v1alpha1.UpgradeSucceededCondition)
					Expect(cond).NotTo(BeNil())
					Expect(string(cond.Status)).To(Equal(string(metav1.ConditionTrue)))
					Expect(cond.Reason).To(Equal(v1alpha1.UpgradeCompleteReason))
				})
			})

			When("a failed upgrade is retried and the configure workflow is running", func() {
				It("sets UpgradeSucceeded=Unknown and clears FailedVersion", func() {
					createResourceBinding(fakeK8sClient, promise, resReq, promiseVersion)
					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					binding.Status.LastAppliedVersion = "v1.0.0"
					binding.Status.FailedVersion = promiseVersion
					apiMeta.SetStatusCondition(&binding.Status.Conditions, metav1.Condition{
						Type:    v1alpha1.UpgradeSucceededCondition,
						Status:  metav1.ConditionFalse,
						Reason:  v1alpha1.UpgradeFailedReason,
						Message: "A Configure Pipeline has failed: old-pipeline",
					})
					Expect(fakeK8sClient.Status().Update(ctx, binding)).To(Succeed())

					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
					labels := resReq.GetLabels()
					labels[resourceutil.ManualReconciliationLabel] = "true"
					resReq.SetLabels(labels)
					Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())
					setConfigureWorkflowAsFailed(resReq, "old-pipeline")
					controller.SetReconcileConfigureWorkflow(workflow.ReconcileConfigure)

					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					binding = getResourceBinding(promise.GetName(), resReqNameNamespace)
					Expect(binding.Status.LastAppliedVersion).To(Equal("v1.0.0"))
					Expect(binding.Status.FailedVersion).To(BeEmpty())

					cond := apiMeta.FindStatusCondition(binding.Status.Conditions, v1alpha1.UpgradeSucceededCondition)
					Expect(cond).NotTo(BeNil())
					Expect(cond.Status).To(Equal(metav1.ConditionUnknown))
					Expect(cond.Reason).To(Equal(v1alpha1.UpgradeInProgressReason))
					Expect(cond.Message).To(Equal("Upgrade to version v1.1.0 is in progress"))
				})
			})

			When("a fresh deployment configure workflow is running", func() {
				It("does not set UpgradeSucceeded on the resource binding", func() {
					setConfigureWorkflowAsRunning(resReq)

					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					Expect(binding.Status.LastAppliedVersion).To(BeEmpty())
					Expect(binding.Status.FailedVersion).To(BeEmpty())

					cond := apiMeta.FindStatusCondition(binding.Status.Conditions, v1alpha1.UpgradeSucceededCondition)
					Expect(cond).To(BeNil(), "fresh deployments should not set UpgradeSucceeded while running")
				})
			})

			When("the resource binding is pinned to a specific promise version", func() {
				BeforeEach(func() {
					createResourceBinding(fakeK8sClient, promise, resReq, promiseVersion)
				})

				It("updates Status.LastAppliedVersion without setting UpgradeSucceeded on a fresh deployment", func() {
					setReconcileConfigureWorkflowToReturnFinished()
					setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					Expect(binding.Spec.Version).To(Equal(promiseVersion))
					Expect(binding.Status.LastAppliedVersion).To(Equal(promiseVersion))

					cond := apiMeta.FindStatusCondition(binding.Status.Conditions, v1alpha1.UpgradeSucceededCondition)
					Expect(cond).To(BeNil(), "fresh deployments should not set UpgradeSucceeded")
				})
			})

			When("the configure workflow failed", func() {
				It("sets UpgradeSucceeded=False, records FailedVersion, and does not update LastAppliedVersion", func() {
					setReconcileConfigureWorkflowToReturnFinished()
					setConfigureWorkflowAsFailed(resReq, "pipeline-abc")
					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					Expect(binding.Status.LastAppliedVersion).To(BeEmpty())
					Expect(binding.Status.FailedVersion).To(Equal(promiseVersion))

					cond := apiMeta.FindStatusCondition(binding.Status.Conditions, v1alpha1.UpgradeSucceededCondition)
					Expect(cond).NotTo(BeNil())
					Expect(string(cond.Status)).To(Equal(string(metav1.ConditionFalse)))
					Expect(cond.Reason).To(Equal(v1alpha1.UpgradeFailedReason))
					Expect(cond.Message).To(ContainSubstring("pipeline-abc"))
				})
			})

			When("the configure workflow failed and reconcileConfigure returns passiveRequeue=true", func() {
				It("sets UpgradeSucceeded=False and records FailedVersion even when the reconcile loop short-circuits", func() {
					// The default test mock returns (true, nil) — matching the real production failure
					// path where setFailedConditionAndEvents always returns passiveRequeue=true.
					// This test verifies the fix: syncResourceBindingUpgradeStatus must be called
					// before the passiveRequeue early-return, not after it.
					setConfigureWorkflowAsFailed(resReq, "pipeline-abc")
					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					Expect(binding.Status.LastAppliedVersion).To(BeEmpty())
					Expect(binding.Status.FailedVersion).To(Equal(promiseVersion))

					cond := apiMeta.FindStatusCondition(binding.Status.Conditions, v1alpha1.UpgradeSucceededCondition)
					Expect(cond).NotTo(BeNil())
					Expect(string(cond.Status)).To(Equal(string(metav1.ConditionFalse)))
					Expect(cond.Reason).To(Equal(v1alpha1.UpgradeFailedReason))
					Expect(cond.Message).To(ContainSubstring("pipeline-abc"))
				})
			})

			When("the configure workflow succeeds after a previous failure", func() {
				It("clears FailedVersion when UpgradeSucceeded goes to True", func() {
					// First reconcile: creates the binding (reconcileConfigure returns passiveRequeue=true by default).
					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					// Simulate a pre-existing failure on the now-existing binding.
					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					binding.Status.FailedVersion = promiseVersion
					apiMeta.SetStatusCondition(&binding.Status.Conditions, metav1.Condition{
						Type:   v1alpha1.UpgradeSucceededCondition,
						Status: metav1.ConditionFalse,
						Reason: v1alpha1.UpgradeFailedReason,
					})
					Expect(fakeK8sClient.Status().Update(ctx, binding)).To(Succeed())

					setReconcileConfigureWorkflowToReturnFinished()
					setConfigureWorkflowStatus(resReq, metav1.ConditionTrue)
					_, err = t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					binding = getResourceBinding(promise.GetName(), resReqNameNamespace)
					Expect(binding.Status.FailedVersion).To(BeEmpty())
					Expect(binding.Status.LastAppliedVersion).To(Equal(promiseVersion))

					cond := apiMeta.FindStatusCondition(binding.Status.Conditions, v1alpha1.UpgradeSucceededCondition)
					Expect(cond).NotTo(BeNil())
					Expect(string(cond.Status)).To(Equal(string(metav1.ConditionTrue)))
				})
			})

			When("the configure workflow fails again with a different message while FailedVersion is already set", func() {
				It("updates the UpgradeSucceeded condition message to the latest failure", func() {
					// First reconcile: creates the binding.
					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					// Pre-set the binding with UpgradeSucceeded=False and FailedVersion already recorded.
					// This simulates the state after a first failure: the binding already has
					// FailedVersion=promiseVersion so needsFailedVersionUpdate will be false.
					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					apiMeta.SetStatusCondition(&binding.Status.Conditions, metav1.Condition{
						Type:    v1alpha1.UpgradeSucceededCondition,
						Status:  metav1.ConditionFalse,
						Reason:  v1alpha1.UpgradeFailedReason,
						Message: "A Configure Pipeline has failed: old-pipeline-xyz",
					})
					binding.Status.FailedVersion = promiseVersion
					Expect(fakeK8sClient.Status().Update(ctx, binding)).To(Succeed())

					// Update the RR's workflow condition to a new failure with a different message
					// (e.g., a new job was started and failed differently — without changing the version).
					setConfigureWorkflowAsFailed(resReq, "new-pipeline-abc")

					_, err = t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					binding = getResourceBinding(promise.GetName(), resReqNameNamespace)
					cond := apiMeta.FindStatusCondition(binding.Status.Conditions, v1alpha1.UpgradeSucceededCondition)
					Expect(cond).NotTo(BeNil())
					Expect(string(cond.Status)).To(Equal(string(metav1.ConditionFalse)))
					Expect(cond.Message).To(ContainSubstring("new-pipeline-abc"),
						"condition message should reflect the latest failure, not be silently dropped")
				})
			})

			When("there is no configure pipeline", func() {
				BeforeEach(func() {
					// Simulate a prior successful reconcile that set rrPromiseVersion,
					// then the pipeline was removed in a new promise version.
					resourceutil.SetStatus(resReq, l, "promiseVersion", "v1.0.0")
					Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())

					promise.Spec.Workflows.Resource.Configure = nil
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

					// The outer BeforeEach created the PromiseRevision while the promise still
					// had its configure pipeline. Update the revision's PromiseSpec to match the
					// current (no-pipeline) promise spec, because resolvePromiseRevisionForRR
					// replaces promise.Spec with revision.Spec.PromiseSpec — restoring the
					// pipeline if we don't update the revision here.
					revisionName := fmt.Sprintf("%s-%s", promise.GetName(), promiseVersion)
					revision := &v1alpha1.PromiseRevision{}
					Expect(fakeK8sClient.Get(ctx, types.NamespacedName{Name: revisionName}, revision)).To(Succeed())
					revision.Spec.PromiseSpec = promise.Spec
					Expect(fakeK8sClient.Update(ctx, revision)).To(Succeed())

					// Without a pipeline, workflow.ReconcileConfigure returns (false, nil) in
					// production. Mirror that here so reconcileAfterConfigure is entered.
					setReconcileConfigureWorkflowToReturnFinished()
				})

				It("sets UpgradeSucceeded=True and updates rrPromiseVersion so the upgrade resolves", func() {
					createResourceBinding(fakeK8sClient, promise, resReq, promiseVersion)
					binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
					binding.Status.FailedVersion = "v1.0.0"
					apiMeta.SetStatusCondition(&binding.Status.Conditions, metav1.Condition{
						Type:   v1alpha1.UpgradeSucceededCondition,
						Status: metav1.ConditionFalse,
						Reason: v1alpha1.UpgradeFailedReason,
					})
					Expect(fakeK8sClient.Status().Update(ctx, binding)).To(Succeed())

					_, err := t.reconcileUntilCompletion(reconciler, resReq)
					Expect(err).NotTo(HaveOccurred())

					Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
					Expect(resourceutil.GetStatus(resReq, "promiseVersion")).To(Equal(promiseVersion),
						"rrPromiseVersion must be updated so the ResourceBinding controller sees no mismatch")

					binding = getResourceBinding(promise.GetName(), resReqNameNamespace)
					cond := apiMeta.FindStatusCondition(binding.Status.Conditions, v1alpha1.UpgradeSucceededCondition)
					Expect(cond).NotTo(BeNil())
					Expect(string(cond.Status)).To(Equal(string(metav1.ConditionTrue)),
						"no-pipeline upgrade should be marked as succeeded immediately")
					Expect(binding.Status.LastAppliedVersion).To(Equal(promiseVersion))
					Expect(binding.Status.FailedVersion).To(BeEmpty(),
						"stale FailedVersion from a prior pipeline failure should be cleared")
				})

				When("manual reconciliation label is added", func() {
					It("removes the label", func() {
						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
						resourceLabels := resReq.GetLabels()
						resourceLabels[resourceutil.ManualReconciliationLabel] = "true"
						resReq.SetLabels(resourceLabels)
						Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())

						_, err := t.reconcileUntilCompletion(reconciler, resReq)
						Expect(err).NotTo(HaveOccurred())

						Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
						Expect(resReq.GetLabels()).NotTo(HaveKey(resourceutil.ManualReconciliationLabel))
					})
				})

			})
		})

		When("creating the resource binding", func() {
			BeforeEach(func() {
				createPromiseRevision(fakeK8sClient, promise, "v1.1.0")
			})

			It("merges the resource request's labels with the binding-specific labels", func() {
				setReconcileConfigureWorkflowToReturnFinished()
				result, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
				// Labels originating from the resource request itself
				Expect(binding.GetLabels()).To(HaveKeyWithValue("non-kratix-label", "true"))
				// Binding-specific labels added by resourceBindingLabels
				Expect(binding.GetLabels()).To(HaveKeyWithValue("kratix.io/promise-name", promise.GetName()))
				Expect(binding.GetLabels()).To(HaveKeyWithValue("kratix.io/resource-name", resReq.GetName()))
			})

			It("does not propagate ephemeral trigger labels from the resource request to the binding", func() {
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				labels := resReq.GetLabels()
				labels[resourceutil.ManualReconciliationLabel] = "true"
				labels[resourceutil.WorkflowRunFromStartLabel] = "true"
				resReq.SetLabels(labels)
				Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())

				setReconcileConfigureWorkflowToReturnFinished()
				result, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
				Expect(binding.GetLabels()).NotTo(HaveKey(resourceutil.ManualReconciliationLabel))
				Expect(binding.GetLabels()).NotTo(HaveKey(resourceutil.WorkflowRunFromStartLabel))
			})
		})

		When("updating the labels on an existing resource binding", func() {
			BeforeEach(func() {
				createPromiseRevision(fakeK8sClient, promise, "v1.1.0")
				setReconcileConfigureWorkflowToReturnFinished()
				_, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())
			})

			It("reflects a changed label from the resource request on the binding", func() {
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				updatedLabels := resReq.GetLabels()
				updatedLabels["non-kratix-label"] = "updated-value"
				resReq.SetLabels(updatedLabels)
				Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())

				result, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
				Expect(binding.GetLabels()).To(HaveKeyWithValue("non-kratix-label", "updated-value"))
			})

			It("removes a label from the binding when it is removed from the resource request", func() {
				Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
				updatedLabels := resReq.GetLabels()
				delete(updatedLabels, "non-kratix-label")
				resReq.SetLabels(updatedLabels)
				Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())

				result, err := t.reconcileUntilCompletion(reconciler, resReq)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				binding := getResourceBinding(promise.GetName(), resReqNameNamespace)
				Expect(binding.GetLabels()).NotTo(HaveKey("non-kratix-label"))
				// Binding-specific labels should remain untouched
				Expect(binding.GetLabels()).To(HaveKeyWithValue("kratix.io/promise-name", promise.GetName()))
				Expect(binding.GetLabels()).To(HaveKeyWithValue("kratix.io/resource-name", resReq.GetName()))
			})
		})
	})

})

func createPromiseRevision(fakeK8sClient client.Client, promise *v1alpha1.Promise, version string, names ...string) {
	GinkgoHelper()

	revisionList := v1alpha1.PromiseRevisionList{}
	Expect(fakeK8sClient.List(ctx, &revisionList, &client.ListOptions{
		LabelSelector: labels.SelectorFromSet(map[string]string{
			v1alpha1.PromiseNameLabel:    promise.GetName(),
			v1alpha1.LatestRevisionLabel: v1alpha1.MetadataBoolTrue,
		}),
	})).To(Succeed())

	for i := range revisionList.Items {
		rev := &revisionList.Items[i]
		rev.ClearLatestRevisionLabel()
		Expect(fakeK8sClient.Update(ctx, rev)).To(Succeed())

		rev.Status.Latest = false
		Expect(fakeK8sClient.Status().Update(ctx, rev)).To(Succeed())
	}

	name := fmt.Sprintf("%s-%s", promise.GetName(), version)
	if len(names) > 0 {
		name = names[0]
	}
	promiseRevision := &v1alpha1.PromiseRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				v1alpha1.PromiseNameLabel: promise.GetName(),
			},
		},
		Spec: v1alpha1.PromiseRevisionSpec{
			PromiseRef: v1alpha1.PromiseRef{
				Name: promise.GetName(),
			},
			PromiseSpec: promise.Spec,
			Version:     version,
		},
		Status: v1alpha1.PromiseRevisionStatus{
			Latest: true,
		},
	}
	promiseRevision.SetLatestRevisionLabel()
	Expect(fakeK8sClient.Create(ctx, promiseRevision)).To(Succeed())
	Expect(fakeK8sClient.Status().Update(ctx, promiseRevision)).To(Succeed())
}

func deletePromiseRevisionsForPromise(promiseName string) {
	GinkgoHelper()

	revisionList := v1alpha1.PromiseRevisionList{}
	Expect(fakeK8sClient.List(ctx, &revisionList, &client.ListOptions{
		LabelSelector: labels.SelectorFromSet(map[string]string{
			v1alpha1.PromiseNameLabel: promiseName,
		}),
	})).To(Succeed())

	for i := range revisionList.Items {
		revision := &revisionList.Items[i]
		Expect(fakeK8sClient.Delete(ctx, revision)).To(Succeed())
	}
}

func addResourceRequestDeleteFinalizers(rr *unstructured.Unstructured) {
	GinkgoHelper()
	Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(rr), rr)).To(Succeed())
	rr.SetFinalizers([]string{
		v1alpha1.KratixPrefix + "work-cleanup",
		v1alpha1.KratixPrefix + "workflows-cleanup",
		v1alpha1.KratixPrefix + "delete-workflows",
		v1alpha1.KratixPrefix + "resource-binding-cleanup",
	})
	Expect(fakeK8sClient.Update(ctx, rr)).To(Succeed())
}

func expectPromiseVersionOnEveryContainer(job *batchv1.Job, version string) {
	GinkgoHelper()
	podSpec := job.Spec.Template.Spec
	for _, c := range append(podSpec.InitContainers, podSpec.Containers...) {
		if c.Name == "work-writer" {
			Expect(flagValue(c.Args, "--promise-version")).To(Equal(version), c.Name)
			continue
		}
		Expect(c.Env).To(ContainElement(v1.EnvVar{Name: "KRATIX_PROMISE_VERSION", Value: version}), c.Name)
	}
}

// flagValue returns the arg following flag, or "<flag missing>" so a missing flag fails an Equal on any value.
func flagValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return "<flag missing>"
}

func createResourceBinding(client client.Client, promise *v1alpha1.Promise, rr *unstructured.Unstructured, version string) {
	resourceBinding := &v1alpha1.ResourceBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      objectutil.GenerateDeterministicObjectName(fmt.Sprintf("%s-%s", rr.GetName(), promise.GetName())),
			Namespace: rr.GetNamespace(),
			Labels: map[string]string{
				"kratix.io/promise-name":  promise.GetName(),
				"kratix.io/resource-name": rr.GetName(),
			},
		},
		Spec: v1alpha1.ResourceBindingSpec{
			PromiseRef: v1alpha1.PromiseRef{
				Name: promise.GetName(),
			},
			ResourceRef: v1alpha1.ResourceRef{
				Name:      rr.GetName(),
				Namespace: rr.GetNamespace(),
			},
			Version: version,
		},
	}
	ExpectWithOffset(1, client.Create(ctx, resourceBinding)).To(Succeed())
}

// removeCondition deletes conditionType from rr's status.conditions, so a subsequent
// SetCondition call records a custom LastTransitionTime instead of preserving the
// removed condition's.
func removeCondition(rr *unstructured.Unstructured, conditionType string) {
	GinkgoHelper()
	conditions, found, err := unstructured.NestedSlice(rr.Object, "status", "conditions")
	Expect(err).NotTo(HaveOccurred())
	if !found {
		return
	}

	filtered := make([]interface{}, 0, len(conditions))
	for _, c := range conditions {
		if m, ok := c.(map[string]interface{}); ok && m["type"] == conditionType {
			continue
		}
		filtered = append(filtered, c)
	}
	Expect(unstructured.SetNestedSlice(rr.Object, filtered, "status", "conditions")).To(Succeed())
}

func setConfigureWorkflowStatus(resReq *unstructured.Unstructured, status metav1.ConditionStatus, lastTransitionTime ...time.Time) {
	var t time.Time
	if len(lastTransitionTime) > 0 {
		t = lastTransitionTime[0]
	} else {
		t = time.Now()
	}

	if resReq.Object["status"] == nil {
		resReq.Object["status"] = map[string]interface{}{}
	}
	resourceutil.SetCondition(resReq, &metav1.Condition{
		Type:               resourceutil.ConfigureWorkflowCompletedCondition,
		Status:             status,
		Reason:             resourceutil.PipelinesExecutedSuccessfully,
		Message:            fmt.Sprintf("some-reason-%s", t.Format(time.RFC3339)),
		LastTransitionTime: metav1.NewTime(t),
	})
	Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())
}

func setReconciledCondition(resReq *unstructured.Unstructured, status metav1.ConditionStatus, reason, message string) {
	setConditionOnResourceRequest(resReq, resourceutil.ReconciledCondition, status, reason, message)
}

func setWorksSucceededCondition(resReq *unstructured.Unstructured, status metav1.ConditionStatus, reason, message string) {
	setConditionOnResourceRequest(resReq, resourceutil.WorksSucceededCondition, status, reason, message)
}

func setConditionOnResourceRequest(resReq *unstructured.Unstructured, conditionType string,
	status metav1.ConditionStatus, reason, message string,
) {
	if resReq.Object["status"] == nil {
		resReq.Object["status"] = map[string]interface{}{}
	}
	resourceutil.SetCondition(resReq, &metav1.Condition{
		Type:               conditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.NewTime(time.Now()),
	})
	Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())
}

func setConfigureWorkflowAsRunning(resReq *unstructured.Unstructured) {
	if resReq.Object["status"] == nil {
		resReq.Object["status"] = map[string]interface{}{}
	}
	resourceutil.SetCondition(resReq, &metav1.Condition{
		Type:               resourceutil.ConfigureWorkflowCompletedCondition,
		Status:             metav1.ConditionFalse,
		Message:            "Pipelines are still in progress",
		Reason:             resourceutil.PipelinesInProgressReason,
		LastTransitionTime: metav1.NewTime(time.Now()),
	})
	Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())
}

func setConfigureWorkflowAsWaitingForPipelineOutput(resReq *unstructured.Unstructured) {
	if resReq.Object["status"] == nil {
		resReq.Object["status"] = map[string]interface{}{}
	}
	resourceutil.SetCondition(resReq, &metav1.Condition{
		Type:               resourceutil.ConfigureWorkflowCompletedCondition,
		Status:             metav1.ConditionFalse,
		Message:            "Waiting for the output of pipeline \"first\" to be written to its Destinations",
		Reason:             resourceutil.WaitingForPipelineOutputReason,
		LastTransitionTime: metav1.NewTime(time.Now()),
	})
	Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())
}

func setConfigureWorkflowAsFailed(resReq *unstructured.Unstructured, pipeline string) {
	if resReq.Object["status"] == nil {
		resReq.Object["status"] = map[string]interface{}{}
	}
	resourceutil.SetCondition(resReq, &metav1.Condition{
		Type:               resourceutil.ConfigureWorkflowCompletedCondition,
		Status:             metav1.ConditionFalse,
		Reason:             resourceutil.ConfigureWorkflowCompletedFailedReason,
		Message:            fmt.Sprintf("A Configure Pipeline has failed: %s", pipeline),
		LastTransitionTime: metav1.NewTime(time.Now()),
	})
	Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())
}

func setWorksSucceeded(resReq *unstructured.Unstructured) {
	if resReq.Object["status"] == nil {
		resReq.Object["status"] = map[string]interface{}{}
	}
	resourceutil.SetCondition(resReq, &metav1.Condition{
		Type:   "WorksSucceeded",
		Status: metav1.ConditionTrue,
		Reason: "WorksSucceeded",
	})
	Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())
}

func setReconciled(resReq *unstructured.Unstructured) {
	if resReq.Object["status"] == nil {
		resReq.Object["status"] = map[string]interface{}{}
	}
	resourceutil.SetCondition(resReq, &metav1.Condition{
		Type:    "Reconciled",
		Status:  metav1.ConditionTrue,
		Reason:  "Reconciled",
		Message: "Reconciled",
	})
	Expect(fakeK8sClient.Status().Update(ctx, resReq)).To(Succeed())
}

func createResourceRequest() *unstructured.Unstructured {
	yamlFile, err := os.ReadFile(resourceRequestPath)
	Expect(err).ToNot(HaveOccurred())

	resReq := &unstructured.Unstructured{}
	Expect(yaml.Unmarshal(yamlFile, resReq)).To(Succeed())

	Expect(fakeK8sClient.Create(ctx, resReq)).To(Succeed())
	resReqNameNamespace := client.ObjectKeyFromObject(resReq)

	Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
	resReq.SetUID("1234abcd")
	resReq.SetGeneration(1)

	Expect(fakeK8sClient.Update(ctx, resReq)).To(Succeed())
	Expect(fakeK8sClient.Get(ctx, resReqNameNamespace, resReq)).To(Succeed())
	return resReq
}

func verifyPauseReconciliationStatus(rr *unstructured.Unstructured, rrNameNamespace client.ObjectKey) {
	ExpectWithOffset(1, fakeK8sClient.Get(ctx, rrNameNamespace, rr)).To(Succeed())
	condition := resourceutil.GetCondition(rr, resourceutil.ReconciledCondition)
	ExpectWithOffset(1, condition).NotTo(BeNil())
	ExpectWithOffset(1, string(condition.Status)).To(Equal("Unknown"))
	ExpectWithOffset(1, condition.Reason).To(Equal("PausedReconciliation"))
	ExpectWithOffset(1, condition.Message).To(ContainSubstring("Paused"))
}

func listBindings(promiseName string, resource types.NamespacedName) *v1alpha1.ResourceBindingList {
	GinkgoHelper()
	bindingLabels := map[string]string{
		"kratix.io/promise-name":  promiseName,
		"kratix.io/resource-name": resource.Name,
	}
	var bindingList v1alpha1.ResourceBindingList
	fakeK8sClient.List(ctx, &bindingList, &client.ListOptions{
		Namespace:     resource.Namespace,
		LabelSelector: labels.SelectorFromSet(bindingLabels),
	})
	return &bindingList
}

func getResourceBinding(promiseName string, resource types.NamespacedName) *v1alpha1.ResourceBinding {
	GinkgoHelper()
	bindingList := listBindings(promiseName, resource)
	Expect(bindingList.Items).To(HaveLen(1), "found multiple resource bindings, expecting one")
	return &bindingList.Items[0]
}

func jobContainers(job *batchv1.Job) []v1.Container {
	podSpec := job.Spec.Template.Spec
	return append(append([]v1.Container{}, podSpec.InitContainers...), podSpec.Containers...)
}
