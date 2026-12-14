package controller_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/syntasso/kratix/internal/controller"
	"github.com/syntasso/kratix/internal/controller/controllerfakes"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	controllerConfig "sigs.k8s.io/controller-runtime/pkg/config"

	"github.com/syntasso/kratix/internal/ptr"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/lib/objectutil"
	"github.com/syntasso/kratix/lib/resourceutil"
	"github.com/syntasso/kratix/lib/workflow"
)

// TODO: make this scoped to the test instead of to the entire suite
var (
	ctx                  context.Context
	reconciler           *controller.PromiseReconciler
	promise              *v1alpha1.Promise
	promiseName          types.NamespacedName
	promiseResourcesName types.NamespacedName

	promiseGroup           = "marketplace.kratix.io"
	promiseResourceName    string
	expectedCRDName        string
	promiseCommonLabels    map[string]string
	dynamicControllerCache *informertest.FakeInformers
	l                      logr.Logger
	eventRecorder          *events.FakeRecorder
)

var _ = Describe("PromiseController", func() {
	BeforeEach(func() {
		promiseResourceName = "redis"
		expectedCRDName = promiseResourceName + "." + promiseGroup
		ctx = context.Background()
		dynamicControllerCache = &informertest.FakeInformers{Scheme: scheme.Scheme}
		l = ctrl.Log.WithName("controllers").WithName("Promise")
		m := &controllerfakes.FakeManager{}
		m.GetControllerOptionsReturns(controllerConfig.Controller{
			SkipNameValidation: ptr.True()})
		m.GetCacheReturns(dynamicControllerCache)
		eventRecorder = events.NewFakeRecorder(1024)
		reconciler = &controller.PromiseReconciler{
			Client:                 fakeK8sClient,
			ApiextensionsClient:    fakeApiExtensionsClient,
			Log:                    l,
			Manager:                m,
			ReconciliationInterval: controller.DefaultReconciliationInterval,
			ReconcileAfterFailure:  true,
			EventRecorder:          eventRecorder,
		}
	})

	Describe("Promise Reconciliation", func() {
		When("the promise is being created", func() {
			When("the Promise has an API and no Workflows", func() {
				BeforeEach(func() {
					promise = createPromise(promisePath)
				})

				It("writes no view or edit ClusterRole unless featureFlags.promiseAggregationRoles is on", func() {
					_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())

					for _, name := range []string{promise.GetName() + "-promise-view", promise.GetName() + "-promise-edit"} {
						err := fakeK8sClient.Get(ctx, types.NamespacedName{Name: name}, &rbacv1.ClusterRole{})
						Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%s should not exist", name)
					}
					Expect(fakeK8sClient.Get(ctx, types.NamespacedName{Name: promise.GetControllerResourceName()}, &rbacv1.ClusterRole{})).To(Succeed())
				})

				It("re-reconciles until completion", func() {
					reconciler.PromiseAggregationRolesEnabled = true
					result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})

					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

					By("creating the CRD", func() {
						crd, err := fakeApiExtensionsClient.CustomResourceDefinitions().Get(ctx, expectedCRDName, metav1.GetOptions{})

						Expect(err).NotTo(HaveOccurred())
						Expect(crd.Spec.Names.Plural + "." + crd.Spec.Group).To(Equal(expectedCRDName))
						status, ok := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"]
						Expect(ok).To(BeTrue(), "expected .status to exist")

						Expect(status.XPreserveUnknownFields).ToNot(BeNil())
						Expect(*status.XPreserveUnknownFields).To(BeTrue())

						message, ok := status.Properties["message"]
						Expect(ok).To(BeTrue(), ".status.message did not exist. Spec %v", status)
						Expect(message.Type).To(Equal("string"))

						kratixStatus, ok := status.Properties["kratix"]
						Expect(ok).To(BeTrue(), ".status.kratix did not exist. Spec %v", status)
						Expect(kratixStatus.Type).To(Equal("object"))

						kratixStatusProperties := kratixStatus.Properties
						kratixWorkflows, ok := kratixStatusProperties["workflows"]
						Expect(ok).To(BeTrue(), ".status.kratix.workflows did not exist. Spec %v", status)
						Expect(kratixWorkflows.Type).To(Equal("object"))
						lastSuccessfulConfigureWorkflowTime, ok := kratixWorkflows.AdditionalProperties.Schema.Properties["lastSuccessfulConfigureWorkflowTime"]
						Expect(ok).To(BeTrue(), ".status.kratix.workflows.lastSuccessfulConfigureWorkflowTime did not exist. Spec %v", kratixWorkflows)
						Expect(lastSuccessfulConfigureWorkflowTime.Type).To(Equal("string"))
						pipelines, ok := kratixWorkflows.AdditionalProperties.Schema.Properties["pipelines"]
						Expect(ok).To(BeTrue(), ".status.kratix.workflows.configure.pipelines did not exist. Spec %v", kratixWorkflows)
						Expect(pipelines.Type).To(Equal("array"))
						Expect(pipelines.Items).NotTo(BeNil())
						Expect(pipelines.Items.Schema).NotTo(BeNil())
						Expect(pipelines.Items.Schema.Type).To(Equal("object"))
						Expect(pipelines.Items.Schema.Properties).To(
							SatisfyAll(HaveKey("name"),
								HaveKey("phase"),
								HaveKey("message"),
								HaveKey("nextRetryAt"),
								HaveKey("attempts"),
								HaveKey("lastTransitionTime")))
						Expect(pipelines.Items.Schema.Properties["name"].Type).To(Equal("string"))
						Expect(pipelines.Items.Schema.Properties["phase"].Type).To(Equal("string"))
						Expect(pipelines.Items.Schema.Properties["message"].Type).To(Equal("string"))
						Expect(pipelines.Items.Schema.Properties["nextRetryAt"].Type).To(Equal("string"))
						Expect(pipelines.Items.Schema.Properties["attempts"].Type).To(Equal("integer"))
						Expect(pipelines.Items.Schema.Properties["attempts"].Format).To(Equal("int64"))
						Expect(pipelines.Items.Schema.Properties["lastTransitionTime"].Type).To(Equal("string"))
						suspendedGeneration, ok := kratixWorkflows.AdditionalProperties.Schema.Properties["suspendedGeneration"]
						Expect(ok).To(BeTrue(), ".status.kratix.workflows.suspendedGeneration did not exist. Spec %v", kratixWorkflows)
						Expect(suspendedGeneration.Type).To(Equal("integer"))
						Expect(suspendedGeneration.Format).To(Equal("int64"))

						observedGeneration, ok := status.Properties["observedGeneration"]
						Expect(ok).To(BeTrue(), ".status.observedGeneration did not exist. Spec %v", status)
						Expect(observedGeneration.Type).To(Equal("integer"))
						Expect(observedGeneration.Format).To(Equal("int64"))

						conditions, ok := status.Properties["conditions"]
						Expect(ok).To(BeTrue())
						Expect(conditions.Type).To(Equal("array"))

						conditionsProperties := conditions.Items.Schema.Properties

						lastTransitionTime, ok := conditionsProperties["lastTransitionTime"]
						Expect(ok).To(BeTrue())
						Expect(lastTransitionTime.Type).To(Equal("string"))

						message, ok = conditionsProperties["message"]
						Expect(ok).To(BeTrue())
						Expect(message.Type).To(Equal("string"))

						conditionObservedGeneration, ok := conditionsProperties["observedGeneration"]
						Expect(ok).To(BeTrue())
						Expect(conditionObservedGeneration.Type).To(Equal("integer"))
						Expect(conditionObservedGeneration.Format).To(Equal("int64"))

						reason, ok := conditionsProperties["reason"]
						Expect(ok).To(BeTrue())
						Expect(reason.Type).To(Equal("string"))

						status, ok = conditionsProperties["status"]
						Expect(ok).To(BeTrue())
						Expect(status.Type).To(Equal("string"))

						typeField, ok := conditionsProperties["type"]
						Expect(ok).To(BeTrue())
						Expect(typeField.Type).To(Equal("string"))

						printerFields := crd.Spec.Versions[0].AdditionalPrinterColumns
						Expect(printerFields).ToNot(BeNil())
					})

					By("updating the status with the CRD values", func() {
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						Expect(promise.Status.APIVersion).To(Equal("marketplace.kratix.io/v1alpha1"))
						Expect(promise.Status.Kratix.APIVersion).To(Equal("marketplace.kratix.io/v1alpha1"))
						Expect(promise.Status.Kind).To(Equal("redis"))
						Expect(promise.Status.Kratix.Kind).To(Equal("redis"))
						Expect(promise.Status.Kratix.Version).To(Equal("v1.1.0"))
					})

					By("creating the resources for the dynamic controller", func() {
						controllerResourceName := types.NamespacedName{
							Name: promise.GetControllerResourceName(),
						}
						clusterrole := &rbacv1.ClusterRole{}
						Expect(fakeK8sClient.Get(ctx, controllerResourceName, clusterrole)).To(Succeed())

						Expect(clusterrole.Rules).To(ConsistOf(
							rbacv1.PolicyRule{
								Verbs:     []string{rbacv1.VerbAll},
								APIGroups: []string{promiseGroup},
								Resources: []string{promiseResourceName},
							},
							rbacv1.PolicyRule{
								Verbs:     []string{"update"},
								APIGroups: []string{promiseGroup},
								Resources: []string{promiseResourceName + "/finalizers"},
							},
							rbacv1.PolicyRule{
								Verbs:     []string{"get", "update", "patch"},
								APIGroups: []string{promiseGroup},
								Resources: []string{promiseResourceName + "/status"},
							},
						))
						Expect(clusterrole.GetLabels()).To(Equal(promiseCommonLabels))

						binding := &rbacv1.ClusterRoleBinding{}
						Expect(fakeK8sClient.Get(ctx, controllerResourceName, binding)).To(Succeed(), "Expected controller binding to exist")
						Expect(binding.RoleRef.Name).To(Equal(promise.GetControllerResourceName()))
						Expect(binding.Subjects).To(HaveLen(1))
						Expect(binding.Subjects[0]).To(Equal(rbacv1.Subject{
							Kind:      "ServiceAccount",
							Namespace: v1alpha1.SystemNamespace,
							Name:      "kratix-platform-controller-manager",
						}))
						Expect(binding.GetLabels()).To(Equal(promiseCommonLabels))
					})

					By("creating a view and an edit ClusterRole that can be aggregated", func() {
						view := &rbacv1.ClusterRole{}
						Expect(fakeK8sClient.Get(ctx, types.NamespacedName{Name: promise.GetName() + "-promise-view"}, view)).To(Succeed())
						Expect(view.Rules).To(Equal([]rbacv1.PolicyRule{{
							Verbs:     []string{"get", "list", "watch"},
							APIGroups: []string{promiseGroup},
							Resources: []string{promiseResourceName},
						}}))
						Expect(view.GetLabels()).To(Equal(map[string]string{
							"kratix.io/promise-name":      promise.GetName(),
							"kratix.io/aggregate-to-view": "true",
						}))

						edit := &rbacv1.ClusterRole{}
						Expect(fakeK8sClient.Get(ctx, types.NamespacedName{Name: promise.GetName() + "-promise-edit"}, edit)).To(Succeed())
						Expect(edit.Rules).To(Equal([]rbacv1.PolicyRule{{
							Verbs:     []string{"get", "list", "watch", "create", "update", "patch", "delete"},
							APIGroups: []string{promiseGroup},
							Resources: []string{promiseResourceName},
						}}))
						Expect(edit.GetLabels()).To(Equal(map[string]string{
							"kratix.io/promise-name":      promise.GetName(),
							"kratix.io/aggregate-to-edit": "true",
						}))
					})

					By("setting the finalizers", func() {
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						Expect(promise.Finalizers).To(ConsistOf(
							"kratix.io/workflows-cleanup",
							"kratix.io/dynamic-controller-dependant-resources-cleanup",
							"kratix.io/dependencies-cleanup",
							"kratix.io/resource-request-cleanup",
							"kratix.io/api-crd-cleanup",
							"kratix.io/revision-cleanup",
						))
					})

					By("creating a Work resource for the dependencies", func() {
						work := getWork("kratix-platform-system", promise.GetName(), "", "")
						Expect(inCompressedContents(work.Spec.WorkloadGroups[0].Workloads[0].Content, []byte("kind: Deployment"))).To(BeTrue())
						Expect(inCompressedContents(work.Spec.WorkloadGroups[0].Workloads[0].Content, []byte("kind: ClusterRoleBinding"))).To(BeTrue())
						Expect(work.GetAnnotations()).To(HaveKey("kratix.io/last-updated-at"))

					})

					By("updating the status.observedGeneration", func() {
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						Expect(promise.Status.ObservedGeneration).To(Equal(promise.Generation))
					})

					By("starting the dynamic controller", func() {
						Expect(reconciler.StartedDynamicControllers).To(HaveLen(1))
						Expect(*reconciler.StartedDynamicControllers[promise.GetDynamicControllerName(logr.Logger{})].CanCreateResources).To(BeTrue())
					})
				})
			})

			When("the promise has requirements", func() {
				var promise *v1alpha1.Promise

				BeforeEach(func() {
					promise = promiseFromFile(promiseWithRequirements)
					promiseName = types.NamespacedName{
						Name:      promise.GetName(),
						Namespace: promise.GetNamespace(),
					}
					promiseResourceName = "namespaces"
					expectedCRDName = promiseResourceName + "." + promiseGroup

					Expect(fakeK8sClient.Create(ctx, promise)).To(Succeed())
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					promise.UID = "1234abcd"
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
				})

				When("the promise requirements are not installed", func() {
					BeforeEach(func() {
						_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
							funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
						})
						Expect(err).To(MatchError("reconcile loop detected"))
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					})

					It("updates the status to indicate the dependencies are not installed and the promise is unavailable", func() {
						Expect(promise.Status.Conditions).To(HaveLen(6))

						requirementsCond, condErr := getCondition(promise, "RequirementsFulfilled")
						Expect(condErr).NotTo(HaveOccurred())
						Expect(requirementsCond.Type).To(Equal("RequirementsFulfilled"))
						Expect(requirementsCond.Status).To(Equal(metav1.ConditionFalse))
						Expect(requirementsCond.Message).To(Equal("Requirements not fulfilled"))
						Expect(requirementsCond.Reason).To(Equal("RequirementsNotInstalled"))
						Expect(requirementsCond.LastTransitionTime).ToNot(BeNil())
						Expect(promise.Status.RequiredPromises).To(ConsistOf(
							v1alpha1.RequiredPromiseStatus{
								Name:    "kafka",
								Version: "v1.2.0",
								State:   "Requirement not installed",
							},
							v1alpha1.RequiredPromiseStatus{
								Name:    "telemetry",
								Version: "v1.1.0",
								State:   "Requirement not installed",
							},
						))
						reconciledCond, condErr := getCondition(promise, "Reconciled")
						Expect(condErr).NotTo(HaveOccurred())
						Expect(reconciledCond.Status).To(Equal(metav1.ConditionUnknown))
						Expect(reconciledCond.Message).To(Equal("Pending"))
						Expect(reconciledCond.Reason).To(Equal("RequirementsNotFulfilled"))
						Expect(reconciledCond.LastTransitionTime).ToNot(BeNil())

						Expect(promise.Status.Status).To(Equal(v1alpha1.PromiseStatusUnavailable))
						Expect(promise.Status.Kratix.Status).To(Equal(v1alpha1.PromiseStatusUnavailable))
						cond, condErr := getCondition(promise, v1alpha1.PromiseAvailableConditionType)
						Expect(condErr).NotTo(HaveOccurred())
						assertPromiseUnavailableCondition(cond)

						Eventually(eventRecorder.Events).Should(Receive(ContainSubstring(
							"Normal RequirementsNotInstalled Required Promise kafka not installed or unknown state",
						)))
					})

					It("prevents RRs being reconciled", func() {
						Expect(reconciler.StartedDynamicControllers).To(HaveLen(1))
						Expect(*reconciler.StartedDynamicControllers[promise.GetDynamicControllerName(logr.Logger{})].CanCreateResources).To(BeFalse())
					})

					When("the requirements are installed later", func() {
						BeforeEach(func() {
							installRequiredPromise("kafka", "v1.2.0", "Available")
							installRequiredPromise("telemetry", "v1.1.0", "Available")

							_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
								funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
							})
							Expect(err).NotTo(HaveOccurred())
							Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						})

						It("marks the promise as reconciled", func() {
							requirementsCond, condErr := getCondition(promise, "RequirementsFulfilled")
							Expect(condErr).NotTo(HaveOccurred())
							Expect(requirementsCond.Status).To(Equal(metav1.ConditionTrue))

							Expect(promise.Status.Status).To(Equal(v1alpha1.PromiseStatusAvailable))

							reconciledCond, condErr := getCondition(promise, "Reconciled")
							Expect(condErr).NotTo(HaveOccurred())
							Expect(reconciledCond.Status).To(Equal(metav1.ConditionTrue))
							Expect(reconciledCond.Reason).To(Equal("Reconciled"))
							Expect(reconciledCond.Message).To(Equal("Reconciled"))
						})
					})
				})

				When("the a required promise version does not exist", func() {
					BeforeEach(func() {
						installRequiredPromise("kafka", "v1.0.0", "Available")
						installRequiredPromise("telemetry", "v1.1.0", "Available")
					})

					It("updates the status to indicate the dependencies are not installed at the specified version", func() {
						_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
							funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
						})

						Expect(err).To(MatchError("reconcile loop detected"))
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

						Expect(promise.Status.Conditions).To(HaveLen(6))

						requirementsCond, condErr := getCondition(promise, "RequirementsFulfilled")
						Expect(condErr).NotTo(HaveOccurred())
						Expect(requirementsCond.Type).To(Equal("RequirementsFulfilled"))
						Expect(requirementsCond.Status).To(Equal(metav1.ConditionFalse))
						Expect(requirementsCond.Message).To(Equal("Requirements not fulfilled"))
						Expect(requirementsCond.Reason).To(Equal("RequirementsNotInstalled"))
						Expect(requirementsCond.LastTransitionTime).ToNot(BeNil())

						Expect(promise.Status.RequiredPromises).To(ConsistOf(
							v1alpha1.RequiredPromiseStatus{
								Name:    "kafka",
								Version: "v1.2.0",
								State:   "Requirement not installed at the specified version",
							},
							v1alpha1.RequiredPromiseStatus{
								Name:    "telemetry",
								Version: "v1.1.0",
								State:   "Requirement installed",
							},
						))

						Expect(promise.Status.Status).To(Equal(v1alpha1.PromiseStatusUnavailable))
						Expect(promise.Status.Kratix.Status).To(Equal(v1alpha1.PromiseStatusUnavailable))
						cond, condErr := getCondition(promise, v1alpha1.PromiseAvailableConditionType)
						Expect(condErr).NotTo(HaveOccurred())
						assertPromiseUnavailableCondition(cond)

						Eventually(eventRecorder.Events).Should(Receive(ContainSubstring(
							"Normal RequirementsNotInstalled Waiting for required Promise kafka: Requirement not installed at the specified version",
						)))
					})
				})

				When("the required promise version is not the latest Promise revision", func() {
					BeforeEach(func() {
						installPromiseRevision("kafka", "v1.2.0")
						installRequiredPromise("kafka", "v2.0.0", "Available")
						installRequiredPromise("telemetry", "v1.1.0", "Available")
					})

					It("sets 'RequirementsFulfilled' condition to true and promise is available", func() {
						_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
							funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
						})

						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

						requirementsCond, condErr := getCondition(promise, "RequirementsFulfilled")
						Expect(condErr).NotTo(HaveOccurred())
						Expect(requirementsCond.Status).To(Equal(metav1.ConditionTrue))

						Expect(promise.Status.RequiredPromises).To(ConsistOf(
							v1alpha1.RequiredPromiseStatus{
								Name:    "kafka",
								Version: "v1.2.0",
								State:   "Requirement installed",
							},
							v1alpha1.RequiredPromiseStatus{
								Name:    "telemetry",
								Version: "v1.1.0",
								State:   "Requirement installed",
							},
						))

						Expect(promise.Status.Status).To(Equal(v1alpha1.PromiseStatusAvailable))
						Expect(promise.Status.Kratix.Status).To(Equal(v1alpha1.PromiseStatusAvailable))
						cond, condErr := getCondition(promise, v1alpha1.PromiseAvailableConditionType)
						Expect(condErr).NotTo(HaveOccurred())
						assertPromiseAvailableCondition(cond)
					})
				})

				When("a requirement does not specify a version", func() {
					BeforeEach(func() {
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						promise.Spec.RequiredPromises = []v1alpha1.RequiredPromise{{Name: "kafka"}}
						Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
					})

					When("the required promise is installed at some version", func() {
						BeforeEach(func() {
							installRequiredPromise("kafka", "v9.9.9", "Available")
						})

						It("sets 'RequirementsFulfilled' condition to true and promise is available", func() {
							_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
								funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
							})

							Expect(err).NotTo(HaveOccurred())
							Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

							requirementsCond, condErr := getCondition(promise, "RequirementsFulfilled")
							Expect(condErr).NotTo(HaveOccurred())
							Expect(requirementsCond.Status).To(Equal(metav1.ConditionTrue))
							Expect(promise.Status.RequiredPromises).To(ConsistOf(
								v1alpha1.RequiredPromiseStatus{
									Name:  "kafka",
									State: "Requirement installed",
								},
							))

							Expect(promise.Status.Status).To(Equal(v1alpha1.PromiseStatusAvailable))
							Expect(promise.Status.Kratix.Status).To(Equal(v1alpha1.PromiseStatusAvailable))
							cond, condErr := getCondition(promise, v1alpha1.PromiseAvailableConditionType)
							Expect(condErr).NotTo(HaveOccurred())
							assertPromiseAvailableCondition(cond)
						})
					})
				})

				When("a required promise is unavailable", func() {
					BeforeEach(func() {
						installRequiredPromise("kafka", "v2.0.0", "Unavailable")
						installPromiseRevision("kafka", "v1.2.0")
						installRequiredPromise("telemetry", "v1.1.0", "Available")
					})

					It("RequiredPromise is not fulfilled and promise is unavailable", func() {
						_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
							funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
						})

						Expect(err).To(MatchError("reconcile loop detected"))
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

						requirementsCond, condErr := getCondition(promise, "RequirementsFulfilled")
						Expect(condErr).NotTo(HaveOccurred())
						Expect(requirementsCond.Status).To(Equal(metav1.ConditionFalse))

						Expect(promise.Status.RequiredPromises).To(ConsistOf(
							v1alpha1.RequiredPromiseStatus{
								Name:    "kafka",
								Version: "v1.2.0",
								State:   "Requirement not available",
							},
							v1alpha1.RequiredPromiseStatus{
								Name:    "telemetry",
								Version: "v1.1.0",
								State:   "Requirement installed",
							},
						))

						Expect(promise.Status.Status).To(Equal(v1alpha1.PromiseStatusUnavailable))
						Expect(promise.Status.Kratix.Status).To(Equal(v1alpha1.PromiseStatusUnavailable))
						cond, condErr := getCondition(promise, v1alpha1.PromiseAvailableConditionType)
						Expect(condErr).NotTo(HaveOccurred())
						assertPromiseUnavailableCondition(cond)
					})
				})

				When("the promise requirements are installed at the specified version", func() {
					When("a required promise is not available", func() {
						BeforeEach(func() {
							installRequiredPromise("kafka", "v1.2.0", "Unavailable")
							installRequiredPromise("telemetry", "v1.1.0", "Available")
						})

						It("returns false for the RequirementsFulfilled condition and promise is unavailable", func() {
							_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
								funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
							})

							Expect(err).To(MatchError("reconcile loop detected"))
							Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

							Expect(promise.Status.Conditions).To(HaveLen(6))
							requirementCond, condErr := getCondition(promise, "RequirementsFulfilled")
							Expect(condErr).NotTo(HaveOccurred())
							Expect(requirementCond.Type).To(Equal("RequirementsFulfilled"))
							Expect(requirementCond.Status).To(Equal(metav1.ConditionFalse))
							Expect(promise.Status.RequiredPromises).To(ConsistOf(
								v1alpha1.RequiredPromiseStatus{
									Name:    "kafka",
									Version: "v1.2.0",
									State:   "Requirement not available",
								},
								v1alpha1.RequiredPromiseStatus{
									Name:    "telemetry",
									Version: "v1.1.0",
									State:   "Requirement installed",
								},
							))

							Expect(promise.Status.Status).To(Equal(v1alpha1.PromiseStatusUnavailable))
							Expect(promise.Status.Kratix.Status).To(Equal(v1alpha1.PromiseStatusUnavailable))
							cond, condErr := getCondition(promise, v1alpha1.PromiseAvailableConditionType)
							Expect(condErr).NotTo(HaveOccurred())
							assertPromiseUnavailableCondition(cond)

							Eventually(eventRecorder.Events).Should(Receive(ContainSubstring(
								"Normal RequirementsNotAvailable Waiting for required Promise kafka: Requirement not available",
							)))
						})
					})

					When("the required promises are available", func() {
						BeforeEach(func() {
							installRequiredPromise("kafka", "v1.2.0", "Available")
							installRequiredPromise("telemetry", "v1.1.0", "Available")
						})

						It("returns true for the RequirementsFulfilled condition", func() {
							_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
								funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
							})

							Expect(err).NotTo(HaveOccurred())
							Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

							By("updating the status to indicate the requirements are fulfilled", func() {
								Expect(promise.Status.Conditions).To(HaveLen(7))

								requirementsCond, condErr := getCondition(promise, "RequirementsFulfilled")
								Expect(condErr).NotTo(HaveOccurred())
								Expect(requirementsCond.Type).To(Equal("RequirementsFulfilled"))
								Expect(requirementsCond.Status).To(Equal(metav1.ConditionTrue))

								Expect(promise.Status.RequiredPromises).To(ConsistOf(
									v1alpha1.RequiredPromiseStatus{
										Name:    "kafka",
										Version: "v1.2.0",
										State:   "Requirement installed",
									},
									v1alpha1.RequiredPromiseStatus{
										Name:    "telemetry",
										Version: "v1.1.0",
										State:   "Requirement installed",
									},
								))
							})

							By("updating the status to indicate the promise is available", func() {

								Expect(promise.Status.Status).To(Equal(v1alpha1.PromiseStatusAvailable))
								Expect(promise.Status.Kratix.Status).To(Equal(v1alpha1.PromiseStatusAvailable))
								cond, condErr := getCondition(promise, v1alpha1.PromiseAvailableConditionType)
								Expect(condErr).NotTo(HaveOccurred())
								assertPromiseAvailableCondition(cond)
							})

							By("firing an event to indicate the promise is available", func() {
								Eventually(eventRecorder.Events).Should(Receive(ContainSubstring(
									"Normal RequirementsFulfilled All required promises are available",
								)))
								Eventually(eventRecorder.Events).Should(Receive(ContainSubstring(
									"Normal Available Promise is available")))
							})

							By("starting the dynamic controller", func() {
								Expect(reconciler.StartedDynamicControllers).To(HaveLen(1))
								Expect(*reconciler.StartedDynamicControllers[promise.GetDynamicControllerName(logr.Logger{})].CanCreateResources).To(BeTrue())
							})
						})
					})
				})

				When("the promise requirements are changed after being installed", func() {
					BeforeEach(func() {
						installRequiredPromise("kafka", "v1.2.0", "Available")
						installRequiredPromise("telemetry", "v1.1.0", "Available")
						requiredKafkaPromise := &v1alpha1.Promise{}
						requiredKafkaPromiseName := types.NamespacedName{
							Name: "kafka",
						}

						// Reconcile
						_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
							funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
						})

						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

						Expect(promise.Status.Status).To(Equal(v1alpha1.PromiseStatusAvailable))
						Expect(promise.Status.Kratix.Status).To(Equal(v1alpha1.PromiseStatusAvailable))
						cond, condErr := getCondition(promise, v1alpha1.PromiseAvailableConditionType)
						Expect(condErr).NotTo(HaveOccurred())
						assertPromiseAvailableCondition(cond)

						// Make the required Promise unavailable
						Expect(fakeK8sClient.Get(ctx, requiredKafkaPromiseName, requiredKafkaPromise)).To(Succeed())

						requiredKafkaPromise.Status.Status = "Unavailable"
						requiredKafkaPromise.Status.Kratix.Status = "Unavailable"
						Expect(fakeK8sClient.Status().Update(ctx, requiredKafkaPromise)).To(Succeed())

						// Reconcile
						_, err = t.reconcileUntilCompletion(reconciler, promise, &opts{
							funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
						})

						Expect(err).To(MatchError("reconcile loop detected"))
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					})

					It("updates the status to indicate the requirements are no longer fulfilled", func() {
						Expect(promise.Status.Conditions).To(HaveLen(7))

						requirementsCond, condErr := getCondition(promise, "RequirementsFulfilled")
						Expect(condErr).NotTo(HaveOccurred())
						Expect(requirementsCond.Type).To(Equal("RequirementsFulfilled"))
						Expect(requirementsCond.Status).To(Equal(metav1.ConditionFalse))

						Expect(promise.Status.RequiredPromises).To(ConsistOf(
							v1alpha1.RequiredPromiseStatus{
								Name:    "kafka",
								Version: "v1.2.0",
								State:   "Requirement not available",
							},
							v1alpha1.RequiredPromiseStatus{
								Name:    "telemetry",
								Version: "v1.1.0",
								State:   "Requirement installed",
							},
						))

						Expect(promise.Status.Status).To(Equal(v1alpha1.PromiseStatusUnavailable))
						Expect(promise.Status.Kratix.Status).To(Equal(v1alpha1.PromiseStatusUnavailable))
						cond, condErr := getCondition(promise, v1alpha1.PromiseAvailableConditionType)
						Expect(condErr).NotTo(HaveOccurred())
						assertPromiseUnavailableCondition(cond)
					})

					It("prevents RRs being reconciled", func() {
						Expect(reconciler.StartedDynamicControllers).To(HaveLen(1))
						Expect(*reconciler.StartedDynamicControllers[promise.GetDynamicControllerName(logr.Logger{})].CanCreateResources).To(BeFalse())
					})

					It("fires an event to indicate the promise is no longer available", func() {
						Eventually(eventRecorder.Events).Should(Receive(ContainSubstring(
							"Warning Unavailable Promise no longer available: Requirements have changed")))
					})
				})
			})

			When("it contains Promise workflows", func() {
				BeforeEach(func() {
					promise = promiseFromFile(promiseWithWorkflowPath)
					promiseName = types.NamespacedName{
						Name:      promise.GetName(),
						Namespace: promise.GetNamespace(),
					}
					promiseCommonLabels = map[string]string{
						"kratix.io/promise-name": promise.GetName(),
					}
					promiseResourcesName = types.NamespacedName{
						Name:      promise.GetName() + "-promise-pipeline",
						Namespace: "kratix-platform-system",
					}

					Expect(fakeK8sClient.Create(ctx, promise)).To(Succeed())
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					promise.UID = "1234abcd"
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
				})

				Describe("workflow namespace", func() {
					configureJobNamespace := func() string {
						GinkgoHelper()
						Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
						_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
							funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
						})
						Expect(err).NotTo(HaveOccurred())
						Expect(reconcileConfigureOptsArg.Resources).NotTo(BeEmpty())
						return reconcileConfigureOptsArg.Resources[0].Job.GetNamespace()
					}

					It("runs in the Promise pipelineNamespace when it is set", func() {
						promise.Spec.Workflows.Config.PipelineNamespace = "shared-ns"
						promise.Spec.Workflows.Config.Promise = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: "promise-ns"}
						Expect(configureJobNamespace()).To(Equal("promise-ns"))
					})

					It("runs in the system namespace when only the resource pipelineNamespace is set", func() {
						promise.Spec.Workflows.Config.Resource = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: "resource-ns"}
						Expect(configureJobNamespace()).To(Equal(v1alpha1.SystemNamespace))
					})
				})

				It("re-reconciles until completion", func() {
					result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})

					By("setting the finalizer for the Promise workflows", func() {
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						Expect(promise.Finalizers).To(ContainElement("kratix.io/workflows-cleanup"))
					})

					resources := reconcileConfigureOptsArg.Resources[0].GetObjects()
					By("creates a service account for pipeline", func() {
						Expect(resources[0]).To(BeAssignableToTypeOf(&v1.ServiceAccount{}))
						sa := resources[0].(*v1.ServiceAccount)
						Expect(sa.GetLabels()).To(Equal(promiseCommonLabels))
					})

					By("creates a config map with the promise scheduling in it", func() {
						Expect(resources[1]).To(BeAssignableToTypeOf(&v1.ConfigMap{}))
						configMap := resources[1].(*v1.ConfigMap)
						Expect(configMap.GetName()).To(Equal("destination-selectors-" + promise.GetName()))
						Expect(configMap.GetNamespace()).To(Equal("kratix-platform-system"))
						Expect(configMap.GetLabels()).To(Equal(promiseCommonLabels))
						Expect(configMap.Data).To(HaveKey("destinationSelectors"))
						space := regexp.MustCompile(`\s+`)
						destinationSelectors := space.ReplaceAllString(configMap.Data["destinationSelectors"], " ")
						Expect(strings.TrimSpace(destinationSelectors)).To(Equal(`- matchlabels: environment: dev source: promise`))
					})

					promiseResourcesName.Namespace = ""
					By("creates a role for the pipeline service account", func() {
						Expect(resources[2]).To(BeAssignableToTypeOf(&rbacv1.ClusterRole{}))
						role := resources[2].(*rbacv1.ClusterRole)
						Expect(role.GetLabels()).To(Equal(promiseCommonLabels))
						Expect(role.Rules).To(ConsistOf(
							rbacv1.PolicyRule{
								Verbs:     []string{"get", "list", "update", "create", "patch"},
								APIGroups: []string{"platform.kratix.io"},
								Resources: []string{"promises", "promises/status", "works"},
							},
						))
						Expect(role.GetLabels()).To(Equal(promiseCommonLabels))
					})

					By("associates the new role with the new service account", func() {
						Expect(resources[3]).To(BeAssignableToTypeOf(&rbacv1.ClusterRoleBinding{}))
						binding := resources[3].(*rbacv1.ClusterRoleBinding)
						Expect(binding.RoleRef.Name).To(Equal("promise-with-workflow-promise-configure-first-pipeline"))
						Expect(binding.Subjects).To(HaveLen(1))
						Expect(binding.Subjects[0]).To(Equal(rbacv1.Subject{
							Kind:      "ServiceAccount",
							Namespace: "kratix-platform-system",
							Name:      "promise-with-workflow-promise-configure-first-pipeline",
						}))
						Expect(binding.GetLabels()).To(Equal(promiseCommonLabels))
					})

					By("not requeueing while the job is in flight", func() {
						Expect(result).To(Equal(ctrl.Result{}))
						Expect(err).NotTo(HaveOccurred())
					})

					By("finishing the creation once the job is finished and publishes event", func() {
						setReconcileConfigureWorkflowToReturnFinished()
						markPromiseWorkflowAsCompleted(fakeK8sClient, promise)
						result, err = t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

						Eventually(eventRecorder.Events).Should(Receive(ContainSubstring(
							"Normal Available Promise is available",
						)))
						Eventually(eventRecorder.Events).Should(Receive(ContainSubstring(
							"Normal ConfigureWorkflowCompleted All workflows completed",
						)))
					})

					By("not creating a Work for the empty static dependencies", func() {
						works := &v1alpha1.WorkList{}
						Expect(fakeK8sClient.List(ctx, works)).To(Succeed())
						Expect(works.Items).To(BeEmpty())
					})
				})
			})

			When("it contains only dependencies, no API/workflows", func() {
				BeforeEach(func() {
					promise = promiseFromFile(promiseWithOnlyDepsPath)
					promiseName = types.NamespacedName{
						Name:      promise.GetName(),
						Namespace: promise.GetNamespace(),
					}
					promiseCommonLabels = map[string]string{
						"kratix.io/promise-name": promise.GetName(),
					}
					promiseResourcesName = types.NamespacedName{
						Name:      promise.GetName() + "-promise-pipeline",
						Namespace: "kratix-platform-system",
					}

					Expect(fakeK8sClient.Create(ctx, promise)).To(Succeed())
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					promise.UID = "1234abcd"
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
				})

				It("re-reconciles until completion", func() {
					result, err := t.reconcileUntilCompletion(reconciler, promise)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

					crds, err := fakeApiExtensionsClient.CustomResourceDefinitions().List(ctx, metav1.ListOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(crds.Items).To(BeEmpty())
					works := &v1alpha1.WorkList{}
					Expect(fakeK8sClient.List(ctx, works)).To(Succeed())
					Expect(works.Items).To(HaveLen(1))
					Expect(works.Items[0].Spec.WorkloadGroups[0].Workloads).To(HaveLen(1))
					Expect(inCompressedContents(works.Items[0].Spec.WorkloadGroups[0].Workloads[0].Content, []byte("redisoperator"))).To(BeTrue())
					Expect(works.Items[0].Spec.WorkloadGroups[0].DestinationSelectors).To(HaveLen(1))
					Expect(works.Items[0].Spec.WorkloadGroups[0].DestinationSelectors[0]).To(Equal(
						v1alpha1.WorkloadGroupScheduling{
							MatchLabels: map[string]string{
								"environment": "dev",
							},
							Source: "promise",
						},
					))
				})

				When("it also requires a promise that is not installed", func() {
					BeforeEach(func() {
						_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
							funcs:           []func(client.Object) error{markAllWorksAsReady},
							requeueExpected: true,
						})
						Expect(err).NotTo(HaveOccurred())

						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						promise.Spec.RequiredPromises = []v1alpha1.RequiredPromise{{Name: "kafka", Version: "v1.2.0"}}
						Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

						_, err = t.reconcileUntilCompletion(reconciler, promise, &opts{
							funcs:           []func(client.Object) error{markAllWorksAsReady},
							requeueExpected: true,
						})
						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					})

					It("does not report the promise as reconciled, even though its Works are ready", func() {
						worksCond, condErr := getCondition(promise, "WorksSucceeded")
						Expect(condErr).NotTo(HaveOccurred())
						Expect(worksCond.Status).To(Equal(metav1.ConditionTrue))

						requirementsCond, condErr := getCondition(promise, "RequirementsFulfilled")
						Expect(condErr).NotTo(HaveOccurred())
						Expect(requirementsCond.Status).To(Equal(metav1.ConditionFalse))

						reconciledCond, condErr := getCondition(promise, "Reconciled")
						Expect(condErr).NotTo(HaveOccurred())
						Expect(reconciledCond.Status).NotTo(Equal(metav1.ConditionTrue))
						Expect(reconciledCond.Reason).To(Equal("RequirementsNotFulfilled"))
					})

					It("does not mark the promise as available until the requirements are installed", func() {
						availableCond, condErr := getCondition(promise, "Available")
						Expect(condErr).NotTo(HaveOccurred())
						Expect(availableCond.Status).To(Equal(metav1.ConditionFalse))
						Expect(promise.Status.Status).To(Equal(v1alpha1.PromiseStatusUnavailable))

						installRequiredPromise("kafka", "v1.2.0", "Available")
						_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
							funcs:           []func(client.Object) error{markAllWorksAsReady},
							requeueExpected: true,
						})
						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

						availableCond, condErr = getCondition(promise, "Available")
						Expect(condErr).NotTo(HaveOccurred())
						Expect(availableCond.Status).To(Equal(metav1.ConditionTrue))
						Expect(promise.Status.Status).To(Equal(v1alpha1.PromiseStatusAvailable))
					})
				})

				It("preserves third-party finalizers and does not prune existing Kratix finalizers", func() {
					promise.SetFinalizers([]string{
						"example.com/cleanup",
						v1alpha1.KratixPrefix + "api-crd-cleanup",
					})
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

					result, err := t.reconcileUntilCompletion(reconciler, promise)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					Expect(promise.Finalizers).To(ConsistOf(
						"example.com/cleanup",
						v1alpha1.KratixPrefix+"api-crd-cleanup",
						v1alpha1.KratixPrefix+"dependencies-cleanup",
						v1alpha1.KratixPrefix+"workflows-cleanup",
						v1alpha1.KratixPrefix+"revision-cleanup",
					))
				})
			})
		})

		Describe("Conditions", func() {
			var work *v1alpha1.Work
			BeforeEach(func() {
				promise = createPromise(promisePath)
				promiseResourcesName = types.NamespacedName{
					Name:      promise.GetName(),
					Namespace: promise.GetNamespace(),
				}
				setReconcileConfigureWorkflowToReturnFinished()
				_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})
				Expect(err).ToNot(HaveOccurred())

				work = &v1alpha1.Work{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-work",
						Namespace: "kratix-plastform-system",
						Labels: map[string]string{
							"kratix.io/promise-name": "redis",
							"kratix.io/work-type":    "promise",
						},
					},
					Spec: v1alpha1.WorkSpec{},
				}
			})

			Context("WorksSucceeded", func() {
				When("works are failing", func() {
					It("sets the condition to False", func() {
						createAndUpdateWork(work, metav1.ConditionFalse, "Failing")

						result, err := t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{RequeueAfter: controller.DefaultReconciliationInterval}))
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())

						condition, err := getCondition(promise, string(resourceutil.WorksSucceededCondition))
						Expect(err).ToNot(HaveOccurred())
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("False"))
						Expect(condition.Reason).To(Equal("WorksFailing"))
						Expect(condition.Message).To(ContainSubstring("Some works associated with this promise are not ready: [test-work]"))

						Expect(aggregateEvents(eventRecorder.Events)).To(
							ContainSubstring("Warning WorksFailing Some works associated with this promise has failed: [test-work]"))
					})
				})

				When("works are Pending", func() {
					It("sets the condition to Unknown", func() {
						createAndUpdateWork(work, metav1.ConditionFalse, "Pending")

						result, err := t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{RequeueAfter: controller.DefaultReconciliationInterval}))
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())

						condition, err := getCondition(promise, string(resourceutil.WorksSucceededCondition))
						Expect(err).ToNot(HaveOccurred())
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("Unknown"))
						Expect(condition.Reason).To(Equal("WorksPending"))
						Expect(condition.Message).To(ContainSubstring("Some works associated with this promise are not ready: [test-work]"))
					})
				})

				When("works go from Pending to Failing", func() {
					It("sets the condition to False", func() {
						createAndUpdateWork(work, metav1.ConditionFalse, "Pending")
						_, err := t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())

						condition, err := getCondition(promise, string(resourceutil.WorksSucceededCondition))
						Expect(err).NotTo(HaveOccurred())
						Expect(string(condition.Status)).To(Equal("Unknown"))

						Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(work), work)).To(Succeed())
						work.Status.Conditions[0].Message = "Failing"
						Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())

						_, err = t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())

						condition, err = getCondition(promise, string(resourceutil.WorksSucceededCondition))
						Expect(err).NotTo(HaveOccurred())
						Expect(string(condition.Status)).To(Equal("False"))
						Expect(condition.Reason).To(Equal("WorksFailing"))
						Expect(aggregateEvents(eventRecorder.Events)).To(
							ContainSubstring("Warning WorksFailing Some works associated with this promise has failed: [test-work]"))
					})
				})

				When("works status condition is empty", func() {
					It("sets the condition to Unknown", func() {
						work.Status = v1alpha1.WorkStatus{}
						Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
						Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())

						result, err := t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{RequeueAfter: controller.DefaultReconciliationInterval}))
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())

						condition, err := getCondition(promise, string(resourceutil.WorksSucceededCondition))
						Expect(err).ToNot(HaveOccurred())
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("Unknown"))
						Expect(condition.Reason).To(Equal("WorksPending"))
						Expect(condition.Message).To(ContainSubstring("Some works associated with this promise are not ready: [test-work]"))
					})
				})

				When("works are misplaced", func() {
					It("sets the condition to False", func() {
						createAndUpdateWork(work, metav1.ConditionFalse, "Misplaced")
						result, err := t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{RequeueAfter: controller.DefaultReconciliationInterval}))
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())

						condition, err := getCondition(promise, string(resourceutil.WorksSucceededCondition))
						Expect(err).ToNot(HaveOccurred())
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("False"))
						Expect(condition.Reason).To(Equal("WorksMisplaced"))
						Expect(condition.Message).To(ContainSubstring("Some works associated with this promise are misplaced: [test-work]"))

						Expect(aggregateEvents(eventRecorder.Events)).To(
							ContainSubstring("Warning WorksMisplaced Some works associated with this promise are misplaced: [test-work]"))
					})
				})

				When("the works are ready", func() {
					It("sets the condition to True", func() {
						createAndUpdateWork(work, metav1.ConditionTrue, "Ready")

						result, err := t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{RequeueAfter: controller.DefaultReconciliationInterval}))
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())

						condition, err := getCondition(promise, string(resourceutil.WorksSucceededCondition))
						Expect(err).ToNot(HaveOccurred())
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("True"))
						Expect(condition.Reason).To(Equal("WorksSucceeded"))
						Expect(condition.Message).To(ContainSubstring("All works associated with this promise are ready"))

						Expect(aggregateEvents(eventRecorder.Events)).To(
							ContainSubstring("Normal WorksSucceeded All works associated with this promise are ready"))
					})
				})
			})

			Context("Reconciled", func() {
				When("workflows have run successfully and works are ready", func() {
					It("sets the condition to true", func() {
						createAndUpdateWork(work, metav1.ConditionTrue, "Ready")
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())
						markPromiseWorkflowAsCompleted(fakeK8sClient, promise)

						result, err := t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{RequeueAfter: controller.DefaultReconciliationInterval}))
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())

						condition, err := getCondition(promise, string(resourceutil.ReconciledCondition))
						Expect(err).ToNot(HaveOccurred())
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("True"))
						Expect(condition.Reason).To(Equal("Reconciled"))
						Expect(condition.Message).To(ContainSubstring("Reconciled"))
						allEvents := aggregateEvents(eventRecorder.Events)
						Expect(allEvents).To(ContainSubstring(
							"Normal WorksSucceeded All works associated with this promise are ready"))
						Expect(allEvents).NotTo(ContainSubstring("All required promises are available"))
					})
				})

				When("workflows are running", func() {
					It("sets the condition to unknown", func() {
						createAndUpdateWork(work, metav1.ConditionTrue, "Ready")
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())
						markPromiseWorkflowAsRunning(fakeK8sClient, promise)
						_, err := t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())

						condition, err := getCondition(promise, string(resourceutil.ReconciledCondition))
						Expect(err).ToNot(HaveOccurred())
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("Unknown"))
						Expect(condition.Reason).To(Equal("WorkflowPending"))
						Expect(condition.Message).To(ContainSubstring("Pending"))
					})
				})

				When("workflows are waiting for a pipeline's output to be written", func() {
					It("sets the condition to unknown and says the Works are pending", func() {
						createAndUpdateWork(work, metav1.ConditionTrue, "Ready")
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())
						markPromiseWorkflowAsWaitingForPipelineOutput(fakeK8sClient, promise)
						_, err := t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())

						condition, err := getCondition(promise, string(resourceutil.ReconciledCondition))
						Expect(err).ToNot(HaveOccurred())
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("Unknown"))
						Expect(condition.Reason).To(Equal("WorksPending"))
						Expect(condition.Message).To(ContainSubstring("Pending"))
					})
				})

				When("workflows have failed", func() {
					It("sets condition to false", func() {
						createAndUpdateWork(work, metav1.ConditionTrue, "Ready")
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())
						markPromiseWorkflowAsFailed(fakeK8sClient, promise)
						_, err := t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())

						condition, err := getCondition(promise, string(resourceutil.ReconciledCondition))
						Expect(err).ToNot(HaveOccurred())
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("False"))
						Expect(condition.Reason).To(Equal("ConfigureWorkflowFailed"))
						Expect(condition.Message).To(ContainSubstring("Failing"))
					})

				})

				When("works are failing", func() {
					It("sets condition to false", func() {
						createAndUpdateWork(work, metav1.ConditionFalse, "Failing")
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())
						markPromiseWorkflowAsCompleted(fakeK8sClient, promise)

						_, err := t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())

						condition, err := getCondition(promise, string(resourceutil.ReconciledCondition))
						Expect(err).ToNot(HaveOccurred())
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("False"))
						Expect(condition.Reason).To(Equal("WorksFailing"))
						Expect(condition.Message).To(ContainSubstring("Failing"))
					})
				})

				When("works are pending", func() {
					It("sets condition to unknown with message 'Pending'", func() {
						createAndUpdateWork(work, metav1.ConditionFalse, "Pending")
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())
						markPromiseWorkflowAsCompleted(fakeK8sClient, promise)

						_, err := t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(fakeK8sClient.Get(ctx, promiseResourcesName, promise)).To(Succeed())

						condition, err := getCondition(promise, string(resourceutil.ReconciledCondition))
						Expect(err).ToNot(HaveOccurred())
						Expect(condition).NotTo(BeNil())
						Expect(string(condition.Status)).To(Equal("Unknown"))
						Expect(condition.Reason).To(Equal("WorksPending"))
						Expect(condition.Message).To(ContainSubstring("Pending"))
					})
				})
			})
		})

		When("the promise is being deleted", func() {
			When("the Promise has no delete workflow", func() {
				BeforeEach(func() {
					promise = promiseFromFile(promiseWithWorkflowPath)
					promiseName = types.NamespacedName{
						Name:      promise.GetName(),
						Namespace: promise.GetNamespace(),
					}
					promiseCommonLabels = map[string]string{
						"kratix.io/promise-name": promise.GetName(),
					}

					Expect(fakeK8sClient.Create(ctx, promise)).To(Succeed())
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					promise.UID = "1234abcd"
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

					setReconcileConfigureWorkflowToReturnFinished()
					markPromiseWorkflowAsCompleted(fakeK8sClient, promise)
					result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{
							autoMarkCRDAsEstablished,
						},
					})

					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
				})

				It("sets the finalizers on the Promise", func() {
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					Expect(promise.Finalizers).To(ConsistOf(
						"kratix.io/dynamic-controller-dependant-resources-cleanup",
						"kratix.io/dependencies-cleanup",
						"kratix.io/resource-request-cleanup",
						"kratix.io/api-crd-cleanup",
						"kratix.io/workflows-cleanup",
						"kratix.io/revision-cleanup",
					))
				})

				It("deletes all resources for the promise workflow and dynamic controller", func() {
					//check resources all exist before deletion
					crds, err := fakeApiExtensionsClient.CustomResourceDefinitions().List(ctx, metav1.ListOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(crds.Items).To(HaveLen(1))

					clusterRoles := &rbacv1.ClusterRoleList{}
					clusterRoleBindings := &rbacv1.ClusterRoleBindingList{}
					jobs := &batchv1.JobList{}
					works := &v1alpha1.WorkList{}
					configMaps := &v1.ConfigMapList{}
					serviceAccounts := &v1.ServiceAccountList{}
					Expect(fakeK8sClient.List(ctx, clusterRoles)).To(Succeed())
					Expect(fakeK8sClient.List(ctx, clusterRoleBindings)).To(Succeed())
					Expect(fakeK8sClient.List(ctx, works)).To(Succeed())
					Expect(fakeK8sClient.List(ctx, jobs)).To(Succeed())
					Expect(fakeK8sClient.List(ctx, serviceAccounts)).To(Succeed())
					Expect(clusterRoles.Items).To(HaveLen(1))
					Expect(clusterRoleBindings.Items).To(HaveLen(1))
					Expect(works.Items).To(BeEmpty())
					Expect(jobs.Items).To(BeEmpty())
					Expect(serviceAccounts.Items).To(BeEmpty())

					//Delete
					Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
					result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{errorBudget: 5})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))
					Expect(reconciler.StartedDynamicControllers[promise.GetDynamicControllerName(logr.Logger{})].WatchStopped).To(BeTrue())

					//Check they are all gone
					Expect(fakeK8sClient.List(ctx, jobs)).To(Succeed())
					Expect(jobs.Items).To(BeEmpty())

					crds, err = fakeApiExtensionsClient.CustomResourceDefinitions().List(ctx, metav1.ListOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(crds.Items).To(BeEmpty())
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(MatchError(ContainSubstring("not found")))
					Expect(fakeK8sClient.List(ctx, clusterRoles)).To(Succeed())
					Expect(fakeK8sClient.List(ctx, clusterRoleBindings)).To(Succeed())
					Expect(fakeK8sClient.List(ctx, works)).To(Succeed())
					Expect(fakeK8sClient.List(ctx, configMaps)).To(Succeed())
					Expect(fakeK8sClient.List(ctx, serviceAccounts)).To(Succeed())
					Expect(clusterRoles.Items).To(BeEmpty())
					Expect(clusterRoleBindings.Items).To(BeEmpty())
					Expect(works.Items).To(BeEmpty())
					Expect(configMaps.Items).To(BeEmpty())
					Expect(serviceAccounts.Items).To(BeEmpty())
				})

				When("a resource request exists", func() {
					It("deletes them", func() {
						yamlFile, err := os.ReadFile(resourceRequestPath)
						Expect(err).ToNot(HaveOccurred())

						requestedResource := &unstructured.Unstructured{}
						Expect(yaml.Unmarshal(yamlFile, requestedResource)).To(Succeed())
						Expect(fakeK8sClient.Create(ctx, requestedResource)).To(Succeed())
						resNameNamespacedName := types.NamespacedName{
							Name:      requestedResource.GetName(),
							Namespace: requestedResource.GetNamespace(),
						}
						Expect(fakeK8sClient.Get(ctx, resNameNamespacedName, requestedResource)).To(Succeed())

						Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
						result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{errorBudget: 5})
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{}))
						Expect(reconciler.StartedDynamicControllers[promise.GetDynamicControllerName(logr.Logger{})].WatchStopped).To(BeTrue())
						Expect(fakeK8sClient.Get(ctx, resNameNamespacedName, requestedResource)).To(MatchError(ContainSubstring("not found")))
					})
				})

				It("reuses a stopped dynamic controller when the Promise is reinstalled", func() {
					controllerName := promise.GetDynamicControllerName(logr.Logger{})
					existingController := reconciler.StartedDynamicControllers[controllerName]
					Expect(existingController).NotTo(BeNil())

					rrGVK, _, err := promise.GetAPI()
					Expect(err).NotTo(HaveOccurred())

					informerObject := &unstructured.Unstructured{}
					informerObject.SetGroupVersionKind(*rrGVK)
					_, err = dynamicControllerCache.GetInformer(ctx, informerObject)
					Expect(err).NotTo(HaveOccurred())
					Expect(dynamicControllerCache.InformersByGVK).To(HaveKey(*rrGVK))

					Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
					result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{errorBudget: 5})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))
					Expect(existingController.WatchStopped).To(BeTrue())
					Expect(dynamicControllerCache.InformersByGVK).NotTo(HaveKey(*rrGVK))

					reinstalledPromise := promiseFromFile(promiseWithWorkflowPath)
					promiseName = client.ObjectKeyFromObject(reinstalledPromise)
					promiseCommonLabels = map[string]string{
						"kratix.io/promise-name": reinstalledPromise.GetName(),
					}
					reinstalledPromise.UID = "5678efgh"
					Expect(fakeK8sClient.Create(ctx, reinstalledPromise)).To(Succeed())

					_, err = t.reconcileUntilCompletion(reconciler, reinstalledPromise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())

					reusedController := reconciler.StartedDynamicControllers[controllerName]
					Expect(reusedController).To(BeIdenticalTo(existingController))
					Expect(reusedController.WatchStopped).To(BeFalse())
					Expect(reusedController.UID).To(Equal(string(reinstalledPromise.GetUID())[:5]))
					Expect(reconciler.StartedDynamicControllers).To(HaveLen(1))
				})
			})

			When("the Promise has a delete workflow", func() {
				var err error

				BeforeEach(func() {
					promise = promiseFromFile(promiseWithDeleteWorkflowPath)
					promiseName = types.NamespacedName{
						Name:      promise.GetName(),
						Namespace: promise.GetNamespace(),
					}
					promiseCommonLabels = map[string]string{
						"kratix.io/promise-name": promise.GetName(),
					}

					promise.UID = "1234abcd"
					Expect(fakeK8sClient.Create(ctx, promise)).To(Succeed())

					setReconcileConfigureWorkflowToReturnFinished()
					result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{
							autoMarkCRDAsEstablished,
						},
					})

					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
				})

				It("sets the delete-workflows finalizer", func() {
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					Expect(promise.Finalizers).To(ConsistOf(
						"kratix.io/dynamic-controller-dependant-resources-cleanup",
						"kratix.io/dependencies-cleanup",
						"kratix.io/resource-request-cleanup",
						"kratix.io/api-crd-cleanup",
						"kratix.io/workflows-cleanup",
						"kratix.io/delete-workflows",
						"kratix.io/revision-cleanup",
					))
				})

				It("requeues forever until the delete job finishes", func() {
					Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
					controller.SetReconcileDeleteWorkflow(func(w workflow.Opts) (bool, error) {
						reconcileDeleteOptsArg = w
						return true, nil
					})
					_, err = t.reconcileUntilCompletion(reconciler, promise)

					Expect(err).To(MatchError("reconcile loop detected"))
				})

				It("finishes the deletion once the job is finished", func() {
					Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
					_, err = t.reconcileUntilCompletion(reconciler, promise)
					controller.SetReconcileDeleteWorkflow(func(w workflow.Opts) (bool, error) {
						reconcileDeleteOptsArg = w
						return false, nil
					})

					setReconcileDeleteWorkflowToReturnFinished(promise)
					result, err := t.reconcileUntilCompletion(reconciler, promise)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))
				})

				Describe("delete workflow namespace", func() {
					deleteJobNamespace := func() string {
						GinkgoHelper()
						Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
						_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
							funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
						})
						Expect(err).NotTo(HaveOccurred())

						Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
						setReconcileDeleteWorkflowToReturnFinished(promise)
						_, err = t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(reconcileDeleteOptsArg.Resources).NotTo(BeEmpty())
						jobNamespace := reconcileDeleteOptsArg.Resources[0].Job.GetNamespace()
						Expect(reconcileDeleteOptsArg.Namespace()).To(Equal(jobNamespace), "the delete Job is looked up where it runs")
						return jobNamespace
					}

					BeforeEach(func() {
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					})

					It("runs in the Promise pipelineNamespace when it is set", func() {
						promise.Spec.Workflows.Config.PipelineNamespace = "shared-ns"
						promise.Spec.Workflows.Config.Promise = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: "promise-ns"}
						Expect(deleteJobNamespace()).To(Equal("promise-ns"))
					})

					It("runs in the system namespace when only the resource pipelineNamespace is set", func() {
						promise.Spec.Workflows.Config.Resource = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: "resource-ns"}
						Expect(deleteJobNamespace()).To(Equal(v1alpha1.SystemNamespace))
					})
				})

				When("a resource configure job is still running", func() {
					var resourceJob *batchv1.Job

					BeforeEach(func() {
						resourceJob = &batchv1.Job{
							ObjectMeta: metav1.ObjectMeta{
								Name:      "resource-configure-job",
								Namespace: "kratix-platform-system",
								Labels: map[string]string{
									v1alpha1.WorkflowTypeLabel:   string(v1alpha1.WorkflowTypeResource),
									v1alpha1.WorkflowActionLabel: string(v1alpha1.WorkflowActionConfigure),
									v1alpha1.PromiseNameLabel:    promise.GetName(),
								},
							},
						}
						Expect(fakeK8sClient.Create(ctx, resourceJob)).To(Succeed())
						Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
					})

					It("waits for the resource configure job to complete before running delete workflows", func() {
						deleteWorkflowCalled := false
						controller.SetReconcileDeleteWorkflow(func(w workflow.Opts) (bool, error) {
							deleteWorkflowCalled = true
							return false, nil
						})

						result, err := t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).To(MatchError("reconcile loop detected"))
						Expect(result).To(Equal(ctrl.Result{RequeueAfter: 15 * time.Second}))
						Expect(deleteWorkflowCalled).To(BeFalse())
					})

					It("runs the delete workflow once the resource configure job completes", func() {
						resourceJob.Status.Conditions = []batchv1.JobCondition{
							{Type: batchv1.JobComplete, Status: v1.ConditionTrue},
						}
						resourceJob.Status.Succeeded = 1
						Expect(fakeK8sClient.Status().Update(ctx, resourceJob)).To(Succeed())

						setReconcileDeleteWorkflowToReturnFinished(promise)
						result, err := t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{}))
					})
				})

				When("the delete pipeline fails", func() {
					BeforeEach(func() {
						setReconcileDeleteWorkflowToReturnError(promise)
						Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
						result, err := t.reconcileUntilCompletion(reconciler, promise)
						Expect(result).To(Equal(ctrl.Result{}))
						Expect(err).NotTo(HaveOccurred())
					})

					It("stops reconciling instead of requeuing the failed delete workflow", func() {
						result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{}))
					})

					It("sets the DeleteWorkflowCompleted condition to Failed", func() {
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						condition := apimeta.FindStatusCondition(promise.Status.Conditions, string(resourceutil.DeleteWorkflowCompletedCondition))
						Expect(condition).NotTo(BeNil())
						Expect(condition.Status).To(Equal(metav1.ConditionFalse))
						Expect(condition.Reason).To(Equal(resourceutil.DeleteWorkflowCompletedFailedReason))
						Expect(condition.Message).To(ContainSubstring("The Delete Pipeline has failed"))
					})

					It("records an event on the promise", func() {
						Eventually(func() string {
							var event string
							for len(eventRecorder.Events) > 0 {
								event = <-eventRecorder.Events
								if strings.Contains(event, "Warning Failed Pipeline The Delete Pipeline has failed") {
									return event
								}
							}
							return ""
						}).Should(ContainSubstring("Warning Failed Pipeline The Delete Pipeline has failed"))
					})
				})

				When("the delete pipeline fails after the workflow wrote the Promise's status", func() {
					BeforeEach(func() {
						controller.SetReconcileDeleteWorkflow(func(w workflow.Opts) (bool, error) {
							reconcileDeleteOptsArg = w
							obj := w.ParentObject()
							resourceutil.MarkDeleteWorkflowAsRunning(GinkgoLogr, obj)
							Expect(fakeK8sClient.Status().Update(ctx, obj)).To(Succeed())
							return false, workflow.ErrDeletePipelineFailed
						})
						Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
					})

					It("sets the DeleteWorkflowCompleted condition to Failed in the same reconcile", func() {
						_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
						Expect(err).NotTo(HaveOccurred())

						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						condition := apimeta.FindStatusCondition(promise.Status.Conditions, string(resourceutil.DeleteWorkflowCompletedCondition))
						Expect(condition).NotTo(BeNil())
						Expect(condition.Status).To(Equal(metav1.ConditionFalse))
						Expect(condition.Reason).To(Equal(resourceutil.DeleteWorkflowCompletedFailedReason))
					})
				})

				When("the delete pipeline is actively suspended", func() {
					BeforeEach(func() {
						Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

						labels := promise.GetLabels()
						if labels == nil {
							labels = map[string]string{}
						}
						labels[v1alpha1.WorkflowSuspendedLabel] = "true"
						promise.SetLabels(labels)
						Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

						promise.Status.Kratix.Workflows = v1alpha1.WorkflowStatuses{"delete": {Pipelines: []v1alpha1.WorkflowPipelineStatus{
							{Name: "delete", Phase: v1alpha1.WorkflowPhaseSuspended, Message: "waiting for approval before deleting"},
						}}}
						Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())

						controller.SetReconcileDeleteWorkflow(func(w workflow.Opts) (bool, error) {
							return true, nil
						})
					})

					It("sets the DeleteWorkflowCompleted condition to make clear the wait is on delete", func() {
						_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
						Expect(err).NotTo(HaveOccurred())

						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						condition := apimeta.FindStatusCondition(promise.Status.Conditions, string(resourceutil.DeleteWorkflowCompletedCondition))
						Expect(condition).NotTo(BeNil())
						Expect(condition.Status).To(Equal(metav1.ConditionFalse))
						Expect(condition.Reason).To(Equal(resourceutil.DeleteWorkflowSuspendedReason))
					})

					It("does not remove the delete finalizer while suspended", func() {
						_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
						Expect(err).NotTo(HaveOccurred())

						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						Expect(promise.Finalizers).To(ContainElement("kratix.io/delete-workflows"))
					})
				})

				When("the configure pipeline was suspended when the delete was requested", func() {
					var deleteWorkflowCalled bool

					BeforeEach(func() {
						Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

						labels := promise.GetLabels()
						if labels == nil {
							labels = map[string]string{}
						}
						labels[v1alpha1.WorkflowSuspendedLabel] = "true"
						promise.SetLabels(labels)
						Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

						promise.Status.Kratix.Workflows = v1alpha1.WorkflowStatuses{"configure": {
							SuspendedGeneration: 1,
							Pipelines: []v1alpha1.WorkflowPipelineStatus{{
								Name:        "configure",
								Phase:       v1alpha1.WorkflowPhaseSuspended,
								NextRetryAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
							}},
						}}
						Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())

						deleteWorkflowCalled = false
						controller.SetReconcileDeleteWorkflow(func(w workflow.Opts) (bool, error) {
							deleteWorkflowCalled = true
							return true, nil
						})
					})

					It("removes the workflow-suspended label and runs the delete workflow", func() {
						_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
						Expect(err).NotTo(HaveOccurred())

						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						Expect(promise.GetLabels()).NotTo(HaveKey(v1alpha1.WorkflowSuspendedLabel))

						_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
						Expect(err).NotTo(HaveOccurred())
						Expect(deleteWorkflowCalled).To(BeTrue())
					})
				})

				When("the delete pipeline is suspended with a retryAfter interval", func() {
					BeforeEach(func() {
						Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

						labels := promise.GetLabels()
						if labels == nil {
							labels = map[string]string{}
						}
						labels[v1alpha1.WorkflowSuspendedLabel] = "true"
						promise.SetLabels(labels)
						Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

						promise.Status.Kratix.Workflows = v1alpha1.WorkflowStatuses{"delete": {Pipelines: []v1alpha1.WorkflowPipelineStatus{
							{
								Name:        "delete",
								Phase:       v1alpha1.WorkflowPhaseSuspended,
								Message:     "waiting for gate configmap",
								NextRetryAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
							},
						}}}
						Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())

						controller.SetReconcileDeleteWorkflow(func(w workflow.Opts) (bool, error) {
							return true, nil
						})
					})

					It("sets the DeleteWorkflowCompleted condition", func() {
						_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
						Expect(err).NotTo(HaveOccurred())

						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						condition := apimeta.FindStatusCondition(promise.Status.Conditions, string(resourceutil.DeleteWorkflowCompletedCondition))
						Expect(condition).NotTo(BeNil())
						Expect(condition.Status).To(Equal(metav1.ConditionFalse))
						Expect(condition.Reason).To(Equal(resourceutil.DeleteWorkflowSuspendedReason))
					})

					It("sets the workflow-suspended label", func() {
						_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
						Expect(err).NotTo(HaveOccurred())

						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						Expect(promise.GetLabels()).To(HaveKeyWithValue(v1alpha1.WorkflowSuspendedLabel, "true"))
					})
				})

				When("the delete pipeline is suspended with a retryAfter interval that has elapsed", func() {
					BeforeEach(func() {
						Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

						labels := promise.GetLabels()
						if labels == nil {
							labels = map[string]string{}
						}
						labels[v1alpha1.WorkflowSuspendedLabel] = "true"
						promise.SetLabels(labels)
						Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

						promise.Status.Kratix.Workflows = v1alpha1.WorkflowStatuses{"delete": {Pipelines: []v1alpha1.WorkflowPipelineStatus{
							{
								Name:        "delete",
								Phase:       v1alpha1.WorkflowPhaseSuspended,
								NextRetryAt: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
							},
						}}}
						Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())

						controller.SetReconcileDeleteWorkflow(func(w workflow.Opts) (bool, error) {
							return true, nil
						})
					})

					It("removes the workflow-suspended label so the delete pipeline can be re-triggered", func() {
						_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
						Expect(err).NotTo(HaveOccurred())

						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						Expect(promise.GetLabels()).NotTo(HaveKey(v1alpha1.WorkflowSuspendedLabel))
					})
				})

				When("the Promise is updated to no longer have a delete workflow", func() {
					BeforeEach(func() {
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						promise.Spec.Workflows.Promise.Delete = nil
						Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

						setReconcileDeleteWorkflowToReturnFinished(promise)
						result, err := t.reconcileUntilCompletion(reconciler, promise)
						Expect(err).NotTo(HaveOccurred())
						Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
					})

					It("removes the delete-workflows finalizer", func() {
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						Expect(promise.Finalizers).To(ConsistOf(
							"kratix.io/dynamic-controller-dependant-resources-cleanup",
							"kratix.io/dependencies-cleanup",
							"kratix.io/resource-request-cleanup",
							"kratix.io/api-crd-cleanup",
							"kratix.io/workflows-cleanup",
							"kratix.io/revision-cleanup",
						))
					})
				})
			})

			//TODO
			// - test https://github.com/syntasso/kratix/blob/dev/controllers/promise_controller_test.go#L65
		})

		When("the promise is being updated", func() {
			BeforeEach(func() {
				promise = promiseFromFile(promiseWithOnlyDepsPath)
				promiseName = types.NamespacedName{
					Name:      promise.GetName(),
					Namespace: promise.GetNamespace(),
				}
				promiseCommonLabels = map[string]string{
					"kratix.io/promise-name": promise.GetName(),
				}
				promiseResourcesName = types.NamespacedName{
					Name:      promise.GetName() + "-promise-pipeline",
					Namespace: "kratix-platform-system",
				}

				Expect(fakeK8sClient.Create(ctx, promise)).To(Succeed())
				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				promise.UID = "1234abcd"
				Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

				setReconcileConfigureWorkflowToReturnFinished()
				result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
			})

			When("it contains static dependencies", func() {
				It("does not update the work when the dependencies are unchanged", func() {
					works := &v1alpha1.WorkList{}
					Expect(fakeK8sClient.List(ctx, works)).To(Succeed())
					Expect(works.Items).To(HaveLen(1))
					resourceVersion := works.Items[0].GetResourceVersion()

					setReconcileConfigureWorkflowToReturnFinished()
					result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

					updatedWorks := &v1alpha1.WorkList{}
					Expect(fakeK8sClient.List(ctx, updatedWorks)).To(Succeed())
					Expect(updatedWorks.Items).To(HaveLen(1))
					Expect(updatedWorks.Items[0].GetResourceVersion()).To(Equal(resourceVersion))
				})

				It("re-reconciles until completion", func() {
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					updatedPromise := promiseFromFile(promiseWithOnlyDepsUpdatedPath)
					promise.Spec = updatedPromise.Spec
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

					setReconcileConfigureWorkflowToReturnFinished()
					result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

					By("updating the work", func() {
						works := &v1alpha1.WorkList{}
						Expect(fakeK8sClient.List(ctx, works)).To(Succeed())
						Expect(works.Items).To(HaveLen(1))
						Expect(works.Items[0].Spec.WorkloadGroups[0].Workloads).To(HaveLen(1))
						Expect(inCompressedContents(works.Items[0].Spec.WorkloadGroups[0].Workloads[0].Content, []byte("postgresoperator"))).To(BeTrue())
						Expect(works.Items[0].Spec.WorkloadGroups[0].DestinationSelectors).To(HaveLen(1))
						Expect(works.Items[0].Spec.WorkloadGroups[0].DestinationSelectors[0]).To(Equal(
							v1alpha1.WorkloadGroupScheduling{
								MatchLabels: map[string]string{
									"environment": "prod",
								},
								Source: "promise",
							},
						))
					})
				})
			})

			When("the static dependencies are removed", func() {
				It("re-reconciles until completion", func() {
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					promise.Spec.Dependencies = nil
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

					setReconcileConfigureWorkflowToReturnFinished()
					result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

					By("deleting the work", func() {
						works := &v1alpha1.WorkList{}
						Expect(fakeK8sClient.List(ctx, works)).To(Succeed())
						Expect(works.Items).To(BeEmpty())
					})
				})
			})
		})

		When("the reconciliation interval is reached", func() {
			BeforeEach(func() {
				promise = createPromise(promiseWithWorkflowPath)
				setReconcileConfigureWorkflowToReturnFinished()

				result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})

				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, types.NamespacedName{Name: promise.GetName()}, promise)).To(Succeed())

				uPromise, err := promise.ToUnstructured()
				Expect(err).NotTo(HaveOccurred())

				resourceutil.SetCondition(uPromise, &metav1.Condition{
					Type:               resourceutil.ConfigureWorkflowCompletedCondition,
					Status:             metav1.ConditionTrue,
					Message:            "Pipelines completed",
					Reason:             "PipelinesExecutedSuccessfully",
					LastTransitionTime: metav1.NewTime(time.Now().Add(-reconciler.ReconciliationInterval).Add(-time.Minute)),
				})
				Expect(fakeK8sClient.Status().Update(ctx, uPromise)).To(Succeed())
			})

			It("re-runs the promise.configure workflow and sets the next reconciliation timestamp", func() {
				result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: promise.GetName(), Namespace: promise.GetNamespace()}})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

				By("keeping promise as 'Available'", func() {

					Expect(promise.Status.Status).To(Equal(v1alpha1.PromiseStatusAvailable))
					Expect(promise.Status.Kratix.Status).To(Equal(v1alpha1.PromiseStatusAvailable))
					cond, condErr := getCondition(promise, v1alpha1.PromiseAvailableConditionType)
					Expect(condErr).NotTo(HaveOccurred())
					assertPromiseAvailableCondition(cond)
				})

				By("adding the manual reconciliation label", func() {
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					Expect(promise.Labels[resourceutil.ManualReconciliationLabel]).To(Equal("true"))
				})

				By("running the pipelines", func() {
					Expect(fakeK8sClient.Get(ctx, types.NamespacedName{Name: promise.GetName()}, promise)).To(Succeed())

					uPromise, err := promise.ToUnstructured()
					Expect(err).NotTo(HaveOccurred())

					resourceutil.MarkConfigureWorkflowAsRunning(logr.Logger{}, uPromise)
					Expect(fakeK8sClient.Status().Update(ctx, uPromise)).To(Succeed())

					result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: promise.GetName(), Namespace: promise.GetNamespace()}})
					Expect(err).ToNot(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))
				})

				By("completing the pipelines", func() {
					Expect(fakeK8sClient.Get(ctx, types.NamespacedName{Name: promise.GetName()}, promise)).To(Succeed())

					uPromise, err := promise.ToUnstructured()
					Expect(err).NotTo(HaveOccurred())

					resourceutil.SetCondition(uPromise, &metav1.Condition{
						Type:               resourceutil.ConfigureWorkflowCompletedCondition,
						Status:             metav1.ConditionTrue,
						Message:            "Pipeline completed",
						Reason:             "PipelineExecutedSuccessfully",
						LastTransitionTime: metav1.NewTime(time.Now()),
					})

					markWorkflowAsCompleted(uPromise)
					Expect(fakeK8sClient.Status().Update(ctx, uPromise)).To(Succeed())

					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

					Expect(promise.Status.Status).To(Equal(v1alpha1.PromiseStatusAvailable))
					Expect(promise.Status.Kratix.Status).To(Equal(v1alpha1.PromiseStatusAvailable))
					cond, condErr := getCondition(promise, v1alpha1.PromiseAvailableConditionType)
					Expect(condErr).NotTo(HaveOccurred())
					assertPromiseAvailableCondition(cond)
				})

				By("firing an event to indicate the promise is available", func() {
					Eventually(eventRecorder.Events).Should(Receive(ContainSubstring(
						"Normal Available Promise is available")))
				})

				By("setting up the next reconciliation loop", func() {
					result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})

					Expect(fakeK8sClient.Get(ctx, types.NamespacedName{Name: promise.GetName()}, promise)).To(Succeed())

					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
				})
			})
		})

		When("the previous promise.configure workflow failed", func() {
			BeforeEach(func() {
				promise = createPromise(promiseWithWorkflowPath)
				setReconcileConfigureWorkflowToReturnFinished()

				result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, types.NamespacedName{Name: promise.GetName()}, promise)).To(Succeed())

				uPromise, err := promise.ToUnstructured()
				Expect(err).NotTo(HaveOccurred())
				resourceutil.SetCondition(uPromise, &metav1.Condition{
					Type:               resourceutil.ConfigureWorkflowCompletedCondition,
					Status:             metav1.ConditionFalse,
					Message:            "the pipeline failed",
					Reason:             resourceutil.ConfigureWorkflowCompletedFailedReason,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-reconciler.ReconciliationInterval).Add(-time.Minute)),
				})
				Expect(fakeK8sClient.Status().Update(ctx, uPromise)).To(Succeed())
				reconcileOnceToUpdateReadinessConditions(reconciler)
			})

			When("reconcileAfterFailure is true (default)", func() {
				BeforeEach(func() {
					reconciler.ReconcileAfterFailure = true
				})

				It("re-runs the promise.configure workflow and schedules the next reconciliation", func() {
					result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: promise.GetName(), Namespace: promise.GetNamespace()}})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					Expect(promise.Labels[resourceutil.ManualReconciliationLabel]).To(Equal("true"))
				})
			})

			When("reconcileAfterFailure is false", func() {
				BeforeEach(func() {
					reconciler.ReconcileAfterFailure = false
				})

				It("does not re-run the promise.configure workflow or schedule a periodic reconciliation", func() {
					result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))

					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					Expect(promise.Labels[resourceutil.ManualReconciliationLabel]).NotTo(Equal("true"))
				})
			})
		})

		When("promise labelled with ReconcileResources label", func() {
			var resReq *unstructured.Unstructured

			BeforeEach(func() {
				promise = createPromise(promiseWithWorkflowPath)
				setReconcileConfigureWorkflowToReturnFinished()
				_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})
				Expect(err).NotTo(HaveOccurred())

				resReqBytes, err := os.ReadFile(resourceRequestPath)
				Expect(err).ToNot(HaveOccurred())

				resReq = &unstructured.Unstructured{}
				Expect(yaml.Unmarshal(resReqBytes, resReq)).To(Succeed())
				Expect(fakeK8sClient.Create(ctx, resReq)).To(Succeed())

				Expect(fakeK8sClient.Get(ctx, types.NamespacedName{
					Name:      resReq.GetName(),
					Namespace: resReq.GetNamespace(),
				}, resReq)).To(Succeed())
			})

			It("re runs all resource configure workflows", func() {
				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				promise.Labels[resourceutil.ReconcileResourcesLabel] = "true"
				Expect(fakeK8sClient.Update(context.TODO(), promise)).To(Succeed())

				_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})
				Expect(err).NotTo(HaveOccurred())

				By("labelling run-from-start on resources", func() {
					updatedRR := &unstructured.Unstructured{}
					updatedRR.SetGroupVersionKind(schema.GroupVersionKind{
						Group:   "marketplace.kratix.io",
						Version: "v1alpha1",
						Kind:    "redis",
					})
					Expect(fakeK8sClient.Get(ctx, types.NamespacedName{
						Name:      resReq.GetName(),
						Namespace: resReq.GetNamespace(),
					}, updatedRR)).To(Succeed())
					Expect(updatedRR.GetLabels()).To(HaveKeyWithValue(resourceutil.WorkflowRunFromStartLabel, "true"))
				})

				By("removing ReconcileResources label from promise", func() {
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					Expect(promise.Labels).NotTo(HaveKey(resourceutil.ReconcileResourcesLabel))
				})

				By("firing an event to indicate the resources are being reconciled", func() {
					Eventually(eventRecorder.Events).Should(Receive(ContainSubstring(
						"Normal ReconcilingResources Reconciling all resource requests")))
				})
			})

			It("re runs resources pinned to any version", func() {
				pinned := createRedisRequest("pinned-to-another-version")
				createResourceBinding(fakeK8sClient, promise, pinned, "v1.0.0")

				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				promise.Labels[resourceutil.ReconcileResourcesLabel] = "true"
				Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

				_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})
				Expect(err).NotTo(HaveOccurred())

				Expect(redisRequestLabels(pinned)).To(HaveKeyWithValue(resourceutil.WorkflowRunFromStartLabel, "true"))
			})
		})

		When("the promise spec changes", func() {
			var unbound, unboundOnOtherVersion, boundToLatest, pinnedToCurrent, pinnedToOther *unstructured.Unstructured

			BeforeEach(func() {
				promise = createPromise(promiseWithWorkflowPath)
				setReconcileConfigureWorkflowToReturnFinished()
				_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})
				Expect(err).NotTo(HaveOccurred())

				unbound = createRedisRequest("unbound")
				unboundOnOtherVersion = createRedisRequest("unbound-on-other-version")
				Expect(unstructured.SetNestedField(unboundOnOtherVersion.Object, "v1.0.0", "status", "promiseVersion")).To(Succeed())
				Expect(fakeK8sClient.Status().Update(ctx, unboundOnOtherVersion)).To(Succeed())
				boundToLatest = createRedisRequest("bound-to-latest")
				createResourceBinding(fakeK8sClient, promise, boundToLatest, "latest")
				pinnedToCurrent = createRedisRequest("pinned-to-current")
				createResourceBinding(fakeK8sClient, promise, pinnedToCurrent, "v1.1.0")
				pinnedToOther = createRedisRequest("pinned-to-other")
				createResourceBinding(fakeK8sClient, promise, pinnedToOther, "v1.0.0")
			})

			updatePromiseSpec := func(version string, beforeEachReconcile ...func(client.Object) error) {
				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				promise.Labels[v1alpha1.PromiseVersionLabel] = version
				promise.Spec.DestinationSelectors = []v1alpha1.PromiseScheduling{
					{MatchLabels: map[string]string{"environment": "dev"}},
				}
				// The fake client does not bump generation; the controller ignores generation 1.
				promise.SetGeneration(promise.Status.ObservedGeneration + 2)
				Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

				_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: append([]func(client.Object) error{autoMarkCRDAsEstablished}, beforeEachReconcile...),
				})
				Expect(err).NotTo(HaveOccurred())
			}

			It("stays available while it re runs its resources", func() {
				var availableStatuses []string
				recordAvailableStatus := func(obj client.Object) error {
					conditions, _, _ := unstructured.NestedSlice(obj.(*unstructured.Unstructured).Object, "status", "conditions")
					for _, condition := range conditions {
						if c, ok := condition.(map[string]any); ok && c["type"] == v1alpha1.PromiseAvailableConditionType {
							availableStatuses = append(availableStatuses, c["status"].(string))
						}
					}
					return nil
				}

				updatePromiseSpec("v1.1.0", recordAvailableStatus)

				Expect(redisRequestLabels(boundToLatest)).To(HaveKeyWithValue(resourceutil.WorkflowRunFromStartLabel, "true"))
				Expect(availableStatuses).NotTo(BeEmpty())
				Expect(availableStatuses).To(HaveEach(string(metav1.ConditionTrue)))
			})

			When("the version stays the same", func() {
				BeforeEach(func() {
					updatePromiseSpec("v1.1.0")
				})

				It("re runs resources that resolve to the updated revision", func() {
					Expect(redisRequestLabels(unbound)).To(HaveKeyWithValue(resourceutil.WorkflowRunFromStartLabel, "true"))
					Expect(redisRequestLabels(boundToLatest)).To(HaveKeyWithValue(resourceutil.WorkflowRunFromStartLabel, "true"))
					Expect(redisRequestLabels(pinnedToCurrent)).To(HaveKeyWithValue(resourceutil.WorkflowRunFromStartLabel, "true"))
				})

				It("does not re run resources pinned to another version", func() {
					Expect(redisRequestLabels(pinnedToOther)).NotTo(HaveKey(resourceutil.WorkflowRunFromStartLabel))
					Expect(redisRequestLabels(unboundOnOtherVersion)).NotTo(HaveKey(resourceutil.WorkflowRunFromStartLabel))
				})

				It("re runs resources only once for the new generation", func() {
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					Expect(promise.Status.Kratix.ResourcesLastReconciledAtGeneration).To(Equal(promise.GetGeneration()))

					Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(unbound), unbound)).To(Succeed())
					labels := unbound.GetLabels()
					delete(labels, resourceutil.WorkflowRunFromStartLabel)
					unbound.SetLabels(labels)
					Expect(fakeK8sClient.Update(ctx, unbound)).To(Succeed())

					_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())

					Expect(redisRequestLabels(unbound)).NotTo(HaveKey(resourceutil.WorkflowRunFromStartLabel))
				})
			})

			When("Kratix is upgraded and the Promise has not recorded which generation its resources were reconciled for", func() {
				BeforeEach(func() {
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					promise.SetGeneration(3)
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					promise.Status.ObservedGeneration = 3
					promise.Status.Kratix.ResourcesLastReconciledAtGeneration = 0
					Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())

					_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())
				})

				It("does not re run resources", func() {
					Expect(redisRequestLabels(unbound)).NotTo(HaveKey(resourceutil.WorkflowRunFromStartLabel))
					Expect(redisRequestLabels(boundToLatest)).NotTo(HaveKey(resourceutil.WorkflowRunFromStartLabel))
				})

				It("records the observed generation as the generation its resources were reconciled for", func() {
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					Expect(promise.Status.Kratix.ResourcesLastReconciledAtGeneration).To(Equal(int64(3)))
				})
			})

			When("the version changes", func() {
				BeforeEach(func() {
					updatePromiseSpec("v1.2.0")
				})

				It("re runs only resources that follow the latest version", func() {
					Expect(redisRequestLabels(unbound)).To(HaveKeyWithValue(resourceutil.WorkflowRunFromStartLabel, "true"))
					Expect(redisRequestLabels(boundToLatest)).To(HaveKeyWithValue(resourceutil.WorkflowRunFromStartLabel, "true"))
					Expect(redisRequestLabels(pinnedToCurrent)).NotTo(HaveKey(resourceutil.WorkflowRunFromStartLabel))
					Expect(redisRequestLabels(pinnedToOther)).NotTo(HaveKey(resourceutil.WorkflowRunFromStartLabel))
				})
			})
		})

		When("the promise is being paused", func() {
			When("promise has dependencies", func() {
				BeforeEach(func() {
					promise = createPromise(promiseWithOnlyDepsPath)
					_, err := t.reconcileUntilCompletion(reconciler, promise)
					Expect(err).NotTo(HaveOccurred())
				})

				It("not updating promise dependencies", func() {
					work := getWork("kratix-platform-system", promise.GetName(), "", "")
					originalworkTimestamp, ok := work.GetAnnotations()["kratix.io/last-updated-at"]
					Expect(ok).To(BeTrue(), "work should always have a last-updated-at annotation")

					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					updatedPromise := promiseFromFile(promiseWithOnlyDepsUpdatedPath)
					promise.Spec = updatedPromise.Spec
					promise.Labels = map[string]string{
						"kratix.io/paused": "true",
					}
					Expect(fakeK8sClient.Update(context.TODO(), promise)).To(Succeed())
					result, err := t.reconcileUntilCompletion(reconciler, promise)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedWork := getWork("kratix-platform-system", promise.GetName(), "", "")
					currentWorkTimestamp, ok := updatedWork.GetAnnotations()["kratix.io/last-updated-at"]
					Expect(ok).To(BeTrue(), "work should always have a last-updated-at annotation")
					Expect(currentWorkTimestamp).To(Equal(originalworkTimestamp))
				})
			})

			When("promise has configure workflow", func() {
				It("does not run the promise configure pipelines", func() {
					promise = createPromise(promiseWithWorkflowPath)
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					promise.Labels = map[string]string{
						"kratix.io/paused": "true",
					}
					Expect(fakeK8sClient.Update(context.TODO(), promise)).To(Succeed())
					result, err := t.reconcileUntilCompletion(reconciler, promise)
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))
				})
			})

			It("pauses reconciliation", func() {
				promise = createPromise(promisePath)
				promise.Labels["kratix.io/paused"] = "true"
				Expect(fakeK8sClient.Update(context.TODO(), promise)).To(Succeed())

				result, err := t.reconcileUntilCompletion(reconciler, promise)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				By("publishes a warning event")
				Expect(aggregateEvents(eventRecorder.Events)).To(ContainSubstring(
					"Warning PausedReconciliation 'kratix.io/paused' label set to 'true' for promise; pausing reconciliation"))

				By("setting the promise to 'unavailable' and 'paused' for the reconciled status.condition")
				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

				Expect(promise.Status.Status).To(Equal("Unavailable"))
				Expect(promise.Status.Kratix.Status).To(Equal("Unavailable"))
				availableCond := apimeta.FindStatusCondition(promise.Status.Conditions, "Available")
				Expect(availableCond).NotTo(BeNil())
				Expect(string(availableCond.Status)).To(Equal("False"))
				Expect(availableCond.Reason).To(Equal("PausedReconciliation"))

				reconcileCond := apimeta.FindStatusCondition(promise.Status.Conditions, "Reconciled")
				Expect(reconcileCond).NotTo(BeNil())
				Expect(string(reconcileCond.Status)).To(Equal("Unknown"))
				Expect(reconcileCond.Reason).To(Equal("PausedReconciliation"))
				Expect(reconcileCond.Message).To(Equal("Paused"))

				By("accepting new resource requests")
				yamlFile, err := os.ReadFile(resourceRequestPath)
				Expect(err).ToNot(HaveOccurred())

				requestedResource := &unstructured.Unstructured{}
				Expect(yaml.Unmarshal(yamlFile, requestedResource)).To(Succeed())
				Expect(fakeK8sClient.Create(ctx, requestedResource)).To(Succeed())
				resNameNamespacedName := types.NamespacedName{
					Name:      requestedResource.GetName(),
					Namespace: requestedResource.GetNamespace(),
				}
				Expect(fakeK8sClient.Get(ctx, resNameNamespacedName, requestedResource)).To(Succeed())
			})
		})

		When("promise workflow is suspended", func() {
			BeforeEach(func() {
				promise = createPromise(promiseWithWorkflowPath)
				setReconcileConfigureWorkflowToReturnFinished()

				result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				promise.Labels[v1alpha1.WorkflowSuspendedLabel] = "true"
				Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
			})

			It("stops reconciliation and set status correctly", func() {
				result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				By("publishes a warning event")
				Expect(aggregateEvents(eventRecorder.Events)).To(ContainSubstring(
					"Warning WorkflowSuspended 'kratix.io/workflow-suspended' label set to 'true' for promise; skipping reconciliation"))

				By("setting the promise to 'unavailable' and 'suspended' for the reconciled status.condition")
				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

				Expect(promise.Status.Status).To(Equal("Unavailable"))
				Expect(promise.Status.Kratix.Status).To(Equal("Unavailable"))
				availableCond := apimeta.FindStatusCondition(promise.Status.Conditions, "Available")
				Expect(availableCond).NotTo(BeNil())
				Expect(string(availableCond.Status)).To(Equal("False"))
				Expect(availableCond.Reason).To(Equal("WorkflowSuspended"))

				reconcileCond := apimeta.FindStatusCondition(promise.Status.Conditions, "Reconciled")
				Expect(reconcileCond).NotTo(BeNil())
				Expect(string(reconcileCond.Status)).To(Equal("Unknown"))
				Expect(reconcileCond.Reason).To(Equal("WorkflowSuspended"))
				Expect(reconcileCond.Message).To(Equal("Suspended"))
			})

			It("resumes the suspended workflow when the reconciliation interval elapses", func() {
				uPromise, err := promise.ToUnstructured()
				Expect(err).NotTo(HaveOccurred())

				resourceutil.SetCondition(uPromise, &metav1.Condition{
					Type:               resourceutil.ConfigureWorkflowCompletedCondition,
					Status:             metav1.ConditionTrue,
					Message:            "Pipelines completed",
					Reason:             "PipelinesExecutedSuccessfully",
					LastTransitionTime: metav1.NewTime(time.Now().Add(-reconciler.ReconciliationInterval).Add(-time.Minute)),
				})
				Expect(fakeK8sClient.Status().Update(ctx, uPromise)).To(Succeed())

				result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: promise.GetName(), Namespace: promise.GetNamespace()}})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				Expect(promise.GetLabels()[resourceutil.ManualReconciliationLabel]).To(Equal("true"))
				Expect(promise.Labels[v1alpha1.WorkflowSuspendedLabel]).To(Equal("true"))

				result, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: promise.GetName(), Namespace: promise.GetNamespace()}})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				Expect(promise.Labels[v1alpha1.WorkflowSuspendedLabel]).To(BeEmpty())
				Expect(promise.Labels[resourceutil.WorkflowRunFromStartLabel]).To(Equal("true"))
			})

			It("still resumes the suspended workflow when an operator sets the manual-reconciliation label directly", func() {
				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				promise.Labels[resourceutil.ManualReconciliationLabel] = "true"
				Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

				result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				Expect(promise.Labels[v1alpha1.WorkflowSuspendedLabel]).To(BeEmpty())
				Expect(promise.Labels[resourceutil.WorkflowRunFromStartLabel]).To(Equal("true"))
				Expect(promise.Status.Kratix.Workflows["configure"].Pipelines[0].Phase).To(Equal(v1alpha1.WorkflowPhasePending))
				Expect(promise.Status.Kratix.Workflows["configure"].Pipelines[1].Phase).To(Equal(v1alpha1.WorkflowPhasePending))
			})

			It("removes the suspend label when the promise spec has changed", func() {
				promise.SetGeneration(2)
				Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				configure := promise.Status.Kratix.Workflows["configure"]
				configure.SuspendedGeneration = 1
				promise.Status.Kratix.Workflows["configure"] = configure
				promise.Status.Kratix.ResourcesLastReconciledAtGeneration = 1
				Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())
				reconcileOnceToUpdateReadinessConditions(reconciler)

				result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				Expect(promise.Labels[v1alpha1.WorkflowSuspendedLabel]).To(BeEmpty())
				Expect(promise.Labels[resourceutil.WorkflowRunFromStartLabel]).To(Equal("true"))
				Expect(promise.Status.Kratix.Workflows["configure"].Pipelines[0].Phase).To(Equal(v1alpha1.WorkflowPhasePending))
				Expect(promise.Status.Kratix.Workflows["configure"].Pipelines[1].Phase).To(Equal(v1alpha1.WorkflowPhasePending))
			})

			When("the promise is unpaused while suspended", func() {
				BeforeEach(func() {
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					promise.Status.Conditions = append(promise.Status.Conditions, metav1.Condition{
						Type:               "Reconciled",
						Status:             metav1.ConditionUnknown,
						Reason:             "PausedReconciliation",
						Message:            "Paused",
						LastTransitionTime: metav1.Now(),
					})
					Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())
					reconcileOnceToUpdateReadinessConditions(reconciler)
				})

				It("clears the suspended label, sets workflow restart and reconcile all resources label, and updates condition to pending", func() {
					result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))

					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

					By("removing the workflow-suspended label")
					Expect(promise.Labels).ToNot(HaveKey(v1alpha1.WorkflowSuspendedLabel))

					By("setting the workflow-run-from-start label")
					Expect(promise.Labels).To(HaveKeyWithValue(resourceutil.WorkflowRunFromStartLabel, "true"))

					By("setting the reconcile-resources label")
					Expect(promise.Labels).To(HaveKeyWithValue(resourceutil.ReconcileResourcesLabel, "true"))

					By("updating the reconciled condition to pending")
					reconcileCond := apimeta.FindStatusCondition(promise.Status.Conditions, "Reconciled")
					Expect(reconcileCond).NotTo(BeNil())
					Expect(string(reconcileCond.Status)).To(Equal("Unknown"))
					Expect(reconcileCond.Reason).To(Equal("Unpaused"))
				})
			})

			When("the workflow is being retried", func() {
				It("schedules a reconciliation after the retryAt in the promise status", func() {
					By("setting the 'retryAt' in a workflow")
					_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: promise.GetName(), Namespace: promise.GetNamespace()}})
					Expect(err).NotTo(HaveOccurred())
					reconcileOnceToUpdateReadinessConditions(reconciler)

					retryAtTime := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)

					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

					promise.Status.Kratix.Workflows["configure"].Pipelines[0].Phase = v1alpha1.WorkflowPhaseSuspended
					promise.Status.Kratix.Workflows["configure"].Pipelines[0].NextRetryAt = retryAtTime
					Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())

					result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: promise.GetName(), Namespace: promise.GetNamespace()}})
					Expect(err).NotTo(HaveOccurred())
					Expect(result.RequeueAfter).ToNot(BeZero())
				})

				It("removes the workflow suspended label when the retryAt time is reached", func() {
					retryAtTime := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

					promise.Status.Kratix.Workflows["configure"].Pipelines[0].Phase = v1alpha1.WorkflowPhaseSuspended
					promise.Status.Kratix.Workflows["configure"].Pipelines[0].NextRetryAt = retryAtTime
					Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())

					result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: promise.GetName(), Namespace: promise.GetNamespace()}})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))

					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					Expect(promise.Labels).ToNot(HaveKey(v1alpha1.WorkflowSuspendedLabel))
				})
			})
		})
	})

	Describe("Reconciliation interval resolution", func() {
		BeforeEach(func() {
			promise = createPromise(promiseWithOnlyDepsPath)
			result, err := t.reconcileUntilCompletion(reconciler, promise)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
		})

		It("requeues after the global default when no interval is declared anywhere", func() {
			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
		})

		When("the promise's latest revision declares a reconciliation interval", func() {
			var declaredInterval time.Duration

			BeforeEach(func() {
				declaredInterval = 3 * time.Minute
				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				promise.Spec.Workflows.Config.ReconciliationInterval = &metav1.Duration{Duration: declaredInterval}
				Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
				markLatestRevision(promise)
			})

			It("requeues after the declared interval, not the global default", func() {
				result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{RequeueAfter: declaredInterval}))
			})
		})

		When("the promise declares a reconciliation interval but no revision is marked latest", func() {
			var declaredInterval time.Duration

			BeforeEach(func() {
				declaredInterval = 7 * time.Minute
				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				promise.Spec.Workflows.Config.ReconciliationInterval = &metav1.Duration{Duration: declaredInterval}
				Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
			})

			It("requeues after the declared interval, not the global default", func() {
				result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{RequeueAfter: declaredInterval}))
			})
		})
	})

	Describe("Force-run gate uses the resolved reconciliation interval", func() {
		BeforeEach(func() {
			promise = createPromise(promiseWithWorkflowPath)
			setReconcileConfigureWorkflowToReturnFinished()

			result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
				funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			Expect(fakeK8sClient.Get(ctx, types.NamespacedName{Name: promise.GetName()}, promise)).To(Succeed())

			uPromise, err := promise.ToUnstructured()
			Expect(err).NotTo(HaveOccurred())
			resourceutil.SetCondition(uPromise, &metav1.Condition{
				Type:               resourceutil.ConfigureWorkflowCompletedCondition,
				Status:             metav1.ConditionTrue,
				Message:            "Pipelines completed",
				Reason:             "PipelinesExecutedSuccessfully",
				LastTransitionTime: metav1.NewTime(time.Now().Add(-4 * time.Minute)),
			})
			Expect(fakeK8sClient.Status().Update(ctx, uPromise)).To(Succeed())
		})

		declareInterval := func(interval time.Duration) {
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			promise.Spec.Workflows.Config.ReconciliationInterval = &metav1.Duration{Duration: interval}
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
			markLatestRevision(promise)
		}

		When("the completed workflow is older than a short declared interval", func() {
			BeforeEach(func() {
				declareInterval(time.Minute)
			})

			It("forces a re-run", func() {
				result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				Expect(promise.Labels[resourceutil.ManualReconciliationLabel]).To(Equal("true"))
			})
		})

		When("the same elapsed time is within a long declared interval", func() {
			BeforeEach(func() {
				declareInterval(time.Hour)
			})

			It("does not force a re-run", func() {
				result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				Expect(promise.Labels[resourceutil.ManualReconciliationLabel]).NotTo(Equal("true"))
			})
		})
	})

	Describe("Ready, Reconciling and Stalled conditions", func() {
		setPromiseGenerationToOne := func() {
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			promise.SetGeneration(1)
			Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
		}

		setPromiseCondition := func(condition metav1.Condition) {
			Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			apimeta.SetStatusCondition(&promise.Status.Conditions, condition)
			Expect(fakeK8sClient.Status().Update(ctx, promise)).To(Succeed())
		}

		When("the workflow has completed and the requirements are fulfilled", func() {
			BeforeEach(func() {
				installRequiredPromise("kafka", "v1.2.0", "Available")
				promise = createPromise(promiseWithWorkflowPath)
				promise.Spec.RequiredPromises = []v1alpha1.RequiredPromise{{Name: "kafka", Version: "v1.2.0"}}
				promise.SetGeneration(1)
				Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

				setReconcileConfigureWorkflowToReturnFinished()
				setPromiseCondition(metav1.Condition{
					Type:    string(resourceutil.ConfigureWorkflowCompletedCondition),
					Status:  metav1.ConditionTrue,
					Reason:  "PipelinesExecutedSuccessfully",
					Message: "Pipelines completed",
				})

				_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished, markAllWorksAsReady},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			})

			It("is Ready at the current generation", func() {
				Expect(promise.Status.ObservedGeneration).To(Equal(int64(1)))

				ready := apimeta.FindStatusCondition(promise.Status.Conditions, "Ready")
				Expect(ready).NotTo(BeNil())
				Expect(ready.Status).To(Equal(metav1.ConditionTrue))
				Expect(ready.ObservedGeneration).To(Equal(int64(1)))

				reconciling := apimeta.FindStatusCondition(promise.Status.Conditions, "Reconciling")
				Expect(reconciling).NotTo(BeNil())
				Expect(reconciling.Status).To(Equal(metav1.ConditionFalse))

				stalled := apimeta.FindStatusCondition(promise.Status.Conditions, "Stalled")
				Expect(stalled).NotTo(BeNil())
				Expect(stalled.Status).To(Equal(metav1.ConditionFalse))
			})
		})

		When("a required Promise is not installed", func() {
			BeforeEach(func() {
				promiseResourceName = "namespaces"
				expectedCRDName = promiseResourceName + "." + promiseGroup
				promise = createPromise(promiseWithRequirements)
				setPromiseGenerationToOne()

				_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs:           []func(client.Object) error{autoMarkCRDAsEstablished},
					requeueExpected: true,
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			})

			It("is Stalled and not Ready", func() {
				Expect(promise.Status.ObservedGeneration).To(Equal(int64(1)))

				stalled := apimeta.FindStatusCondition(promise.Status.Conditions, "Stalled")
				Expect(stalled).NotTo(BeNil())
				Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
				Expect(stalled.Reason).To(Equal("RequirementsNotInstalled"))

				ready := apimeta.FindStatusCondition(promise.Status.Conditions, "Ready")
				Expect(ready).NotTo(BeNil())
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			})
		})

		When("the Promise workflow has failed", func() {
			BeforeEach(func() {
				promise = createPromise(promiseWithWorkflowPath)
				setPromiseGenerationToOne()
				setReconcileConfigureWorkflowToReturnFinished()

				_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})
				Expect(err).NotTo(HaveOccurred())

				setPromiseCondition(metav1.Condition{
					Type:    string(resourceutil.ConfigureWorkflowCompletedCondition),
					Status:  metav1.ConditionFalse,
					Reason:  resourceutil.ConfigureWorkflowCompletedFailedReason,
					Message: "A Configure Pipeline has failed: promise-configure",
				})

				_, err = t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			})

			It("is Stalled and not Ready", func() {
				stalled := apimeta.FindStatusCondition(promise.Status.Conditions, "Stalled")
				Expect(stalled).NotTo(BeNil())
				Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
				Expect(stalled.Reason).To(Equal("ConfigureWorkflowFailed"))
				Expect(stalled.Message).To(ContainSubstring("promise-configure"))

				ready := apimeta.FindStatusCondition(promise.Status.Conditions, "Ready")
				Expect(ready).NotTo(BeNil())
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			})
		})

		When("the Promise is paused", func() {
			BeforeEach(func() {
				promise = createPromise(promisePath)
				setPromiseGenerationToOne()

				_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished, markAllWorksAsReady},
				})
				Expect(err).NotTo(HaveOccurred())

				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				promise.Labels["kratix.io/paused"] = "true"
				Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

				_, err = t.reconcileUntilCompletion(reconciler, promise)
				Expect(err).NotTo(HaveOccurred())
				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			})

			It("is Reconciling and not Ready", func() {
				reconciling := apimeta.FindStatusCondition(promise.Status.Conditions, "Reconciling")
				Expect(reconciling).NotTo(BeNil())
				Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
				Expect(reconciling.Reason).To(Equal("Paused"))

				ready := apimeta.FindStatusCondition(promise.Status.Conditions, "Ready")
				Expect(ready).NotTo(BeNil())
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			})

			It("is Ready again once unpaused", func() {
				delete(promise.Labels, "kratix.io/paused")
				Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

				_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished, markAllWorksAsReady},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

				ready := apimeta.FindStatusCondition(promise.Status.Conditions, "Ready")
				Expect(ready).NotTo(BeNil())
				Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			})
		})
	})

	Describe(".status", func() {
		Describe(".kratix.workflows.configure.pipelines", func() {
			BeforeEach(func() {
				// create promise with multiple workflows
				promise = createPromise(promiseWithWorkflowPath)
				promise.Status.Kratix.Workflows = v1alpha1.WorkflowStatuses{"configure": {Pipelines: []v1alpha1.WorkflowPipelineStatus{
					{
						Name:  "first-pipeline",
						Phase: "Running",
					},
					{
						Name:  "second-pipeline",
						Phase: "Pending",
					},
				}}}
			})

			When("promise used to have configure pipelines but no longer does 😭", func() {
				BeforeEach(func() {
					promise.Spec.Workflows.Promise.Configure = nil
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
				})

				It("removes .kratix.workflows.configure.pipelines", func() {
					_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished}})
					Expect(err).NotTo(HaveOccurred())

					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					Expect(promise.Status.Kratix.Workflows["configure"].Pipelines).To(BeEmpty())
				})
			})

			When("promise has no configure workflow", func() {
				BeforeEach(func() {
					promise.Spec.Workflows.Promise.Configure = nil
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
				})

				When("manual reconciliation label is added", func() {
					It("removes the label", func() {
						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						promise.Labels[resourceutil.ManualReconciliationLabel] = "true"
						Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

						_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
							funcs: []func(client.Object) error{autoMarkCRDAsEstablished}})
						Expect(err).NotTo(HaveOccurred())

						Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
						Expect(promise.GetLabels()).NotTo(HaveKey(resourceutil.ManualReconciliationLabel))
					})
				})
			})

			When("A pipeline name has changed", func() {
				BeforeEach(func() {
					promise.Spec.Workflows.Promise.Configure[0].SetName("new-pipeline-name")
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
				})

				It("resets the status", func() {
					_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished}})
					Expect(err).NotTo(HaveOccurred())

					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					Expect(promise.Status.Kratix.Workflows["configure"].Pipelines).To(HaveLen(2))
					Expect(promise.Status.Kratix.Workflows["configure"].Pipelines[0].Name).To(Equal("new-pipeline-name"))
					Expect(promise.Status.Kratix.Workflows["configure"].Pipelines[0].Phase).To(Equal("Pending"))
					Expect(promise.Status.Kratix.Workflows["configure"].Pipelines[0].LastTransitionTime).NotTo(BeNil())
					Expect(promise.Status.Kratix.Workflows["configure"].Pipelines[1].Name).To(Equal("second-pipeline"))
					Expect(promise.Status.Kratix.Workflows["configure"].Pipelines[1].Phase).To(Equal("Pending"))
					Expect(promise.Status.Kratix.Workflows["configure"].Pipelines[1].LastTransitionTime).NotTo(BeNil())
				})
			})

			When("the number of pipelines has changed", func() {
				BeforeEach(func() {
					promise.Spec.Workflows.Promise.Configure = promise.Spec.Workflows.Promise.Configure[:1]
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
				})

				It("resets the status", func() {
					_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished}})
					Expect(err).NotTo(HaveOccurred())

					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					Expect(promise.Status.Kratix.Workflows["configure"].Pipelines).To(HaveLen(1))
					Expect(promise.Status.Kratix.Workflows["configure"].Pipelines[0].Name).To(Equal("first-pipeline"))
					Expect(promise.Status.Kratix.Workflows["configure"].Pipelines[0].Phase).To(Equal("Pending"))
					Expect(promise.Status.Kratix.Workflows["configure"].Pipelines[0].LastTransitionTime).NotTo(BeNil())
				})
			})

		})

		When("a promise workflow has written custom status fields", func() {
			childResources := []any{map[string]any{"kind": "Database", "name": "db-1"}}

			BeforeEach(func() {
				promise = createPromise(promiseWithWorkflowPath)
				promise.Spec.Workflows.Promise.Configure = promise.Spec.Workflows.Promise.Configure[:1]
				Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

				written := &unstructured.Unstructured{}
				written.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("Promise"))
				Expect(fakeK8sClient.Get(ctx, promiseName, written)).To(Succeed())
				Expect(unstructured.SetNestedSlice(written.Object, childResources, "status", "childResources")).To(Succeed())
				Expect(fakeK8sClient.Status().Update(ctx, written)).To(Succeed())
			})

			It("keeps them when Kratix updates the status", func() {
				_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished}})
				Expect(err).NotTo(HaveOccurred())

				updated := &unstructured.Unstructured{}
				updated.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("Promise"))
				Expect(fakeK8sClient.Get(ctx, promiseName, updated)).To(Succeed())

				pipelines, _, _ := unstructured.NestedSlice(updated.Object,
					"status", "kratix", "workflows", "configure", "pipelines")
				Expect(pipelines).To(HaveLen(1))
				Expect(updated.Object["status"]).To(HaveKeyWithValue("childResources", childResources))
			})
		})
	})

	Describe("Promise API", func() {
		When("the crd does not define additional printer columns", func() {
			It("uses the default printer columns", func() {
				promise = createPromise(promisePath)

				result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

				crd, err := fakeApiExtensionsClient.CustomResourceDefinitions().Get(ctx, expectedCRDName, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(crd.Spec.Versions).To(HaveLen(1))

				Expect(crd.Spec.Versions[0].AdditionalPrinterColumns).To(HaveLen(2))
				Expect(crd.Spec.Versions[0].AdditionalPrinterColumns[0].Name).To(Equal("message"))
				Expect(crd.Spec.Versions[0].AdditionalPrinterColumns[0].Type).To(Equal("string"))
				Expect(crd.Spec.Versions[0].AdditionalPrinterColumns[0].JSONPath).To(Equal(".status.message"))
				Expect(crd.Spec.Versions[0].AdditionalPrinterColumns[1].Name).To(Equal("Ready"))
				Expect(crd.Spec.Versions[0].AdditionalPrinterColumns[1].Type).To(Equal("string"))
				Expect(crd.Spec.Versions[0].AdditionalPrinterColumns[1].JSONPath).To(Equal(".status.conditions[?(@.type==\"Ready\")].status"))
			})
		})

		When("the crd defines additional printer columns", func() {
			It("uses the additional printer columns as defined", func() {
				promise = createPromise(promisePath)

				_, promiseCrd, err := promise.GetAPI()
				Expect(err).NotTo(HaveOccurred())
				promiseCrd.Spec.Versions[0].AdditionalPrinterColumns = []apiextensionsv1.CustomResourceColumnDefinition{
					{
						Name:     "MyField",
						Type:     "string",
						JSONPath: ".status.myfield",
					},
				}
				b, err := json.Marshal(promiseCrd)
				Expect(err).NotTo(HaveOccurred())
				rawCrd := &runtime.RawExtension{Raw: b}
				promise.Spec.API = rawCrd
				Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

				result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})

				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

				crd, err := fakeApiExtensionsClient.CustomResourceDefinitions().Get(ctx, expectedCRDName, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())

				Expect(crd.Spec.Versions[0].AdditionalPrinterColumns).To(HaveLen(1))
				Expect(crd.Spec.Versions[0].AdditionalPrinterColumns[0].Name).To(Equal("MyField"))
				Expect(crd.Spec.Versions[0].AdditionalPrinterColumns[0].Type).To(Equal("string"))
				Expect(crd.Spec.Versions[0].AdditionalPrinterColumns[0].JSONPath).To(Equal(".status.myfield"))
			})
		})
	})

	Describe("Promise Revisions", func() {
		When("the Promise has a version label", func() {
			var revision *v1alpha1.PromiseRevision
			var revisionRef types.NamespacedName

			BeforeEach(func() {
				promise = createPromise(promisePath)
				version := "v1.0.0"

				revisionName := objectutil.GenerateDeterministicObjectName(promise.GetName(), version)

				promise.Labels[v1alpha1.PromiseVersionLabel] = version
				Expect(fakeK8sClient.Update(context.TODO(), promise)).To(Succeed())

				result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
				revision = &v1alpha1.PromiseRevision{}
				revisionRef = types.NamespacedName{Name: revisionName}

				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
			})

			It("sets the revision finalizer on the promise", func() {
				Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
				Expect(promise.Finalizers).To(ConsistOf(
					"kratix.io/dynamic-controller-dependant-resources-cleanup",
					"kratix.io/dependencies-cleanup",
					"kratix.io/resource-request-cleanup",
					"kratix.io/api-crd-cleanup",
					"kratix.io/revision-cleanup",
					"kratix.io/workflows-cleanup",
				))
			})

			It("creates a revision with the correct spec on install", func() {
				Expect(fakeK8sClient.Get(ctx, revisionRef, revision)).To(Succeed())
				Expect(revision.Spec.Version).To(Equal("v1.0.0"))
				Expect(revision.Spec.PromiseSpec).To(Equal(promise.Spec))
				Expect(revision.Spec.PromiseRef.Name).To(Equal(promise.GetName()))
				Expect(revision.HasLatestRevisionLabel()).To(BeTrue())
			})

			It("emits an event", func() {
				Eventually(eventRecorder.Events).Should(Receive(ContainSubstring(
					"Revision %s created", revisionRef.Name,
				)))
			})

			It("updates the existing revision on updates", func() {
				promise.Spec.DestinationSelectors = []v1alpha1.PromiseScheduling{{
					MatchLabels: map[string]string{"label-new": "label-value"},
				}}
				Expect(fakeK8sClient.Update(context.TODO(), promise)).To(Succeed())

				result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

				Expect(fakeK8sClient.Get(ctx, revisionRef, revision)).To(Succeed())
				Expect(revision.Spec.PromiseSpec.DestinationSelectors).To(Equal(promise.Spec.DestinationSelectors))
			})

			It("deletes the revision on uninstall", func() {
				Expect(fakeK8sClient.Delete(ctx, promise)).To(Succeed())
				result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(fakeK8sClient.Get(ctx, revisionRef, revision)).To(MatchError(ContainSubstring("not found")))
			})

			When("the Promise version changes", func() {
				It("creates a new revision", func() {
					promise.Labels[v1alpha1.PromiseVersionLabel] = "v1.0.1"
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

					result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

					revisionList := &v1alpha1.PromiseRevisionList{}
					Expect(fakeK8sClient.List(ctx, revisionList, &client.ListOptions{
						LabelSelector: labels.SelectorFromSet(promise.GenerateSharedLabels()),
					})).To(Succeed())
					Expect(revisionList.Items).To(HaveLen(2))
					Expect(revisionList.Items[0].Spec.Version).To(Equal("v1.0.0"))
					Expect(revisionList.Items[1].Spec.Version).To(Equal("v1.0.1"))
					Expect(revisionList.Items[1].HasLatestRevisionLabel()).To(BeTrue())
				})
			})

			When("the Promise carries the reconciliation-interval annotation", func() {
				It("mirrors the annotation onto the revision for the current version", func() {
					promise.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "5m"})
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

					result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

					Expect(fakeK8sClient.Get(ctx, revisionRef, revision)).To(Succeed())
					Expect(revision.GetAnnotations()).To(HaveKeyWithValue(v1alpha1.ReconciliationIntervalAnnotation, "5m"))
				})

				It("removes the annotation from the revision once removed from the Promise", func() {
					promise.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "5m"})
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

					_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())
					Expect(fakeK8sClient.Get(ctx, revisionRef, revision)).To(Succeed())
					Expect(revision.GetAnnotations()).To(HaveKeyWithValue(v1alpha1.ReconciliationIntervalAnnotation, "5m"))

					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					delete(promise.Annotations, v1alpha1.ReconciliationIntervalAnnotation)
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

					_, err = t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())

					Expect(fakeK8sClient.Get(ctx, revisionRef, revision)).To(Succeed())
					Expect(revision.GetAnnotations()).NotTo(HaveKey(v1alpha1.ReconciliationIntervalAnnotation))
				})

				It("leaves an unrelated annotation on the revision untouched by either arm", func() {
					Expect(fakeK8sClient.Get(ctx, revisionRef, revision)).To(Succeed())
					revision.SetAnnotations(map[string]string{"example.com/unrelated": "keep-me"})
					Expect(fakeK8sClient.Update(ctx, revision)).To(Succeed())

					promise.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "5m"})
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

					_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())

					Expect(fakeK8sClient.Get(ctx, revisionRef, revision)).To(Succeed())
					Expect(revision.GetAnnotations()).To(HaveKeyWithValue("example.com/unrelated", "keep-me"))
					Expect(revision.GetAnnotations()).To(HaveKeyWithValue(v1alpha1.ReconciliationIntervalAnnotation, "5m"))

					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					delete(promise.Annotations, v1alpha1.ReconciliationIntervalAnnotation)
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

					_, err = t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())

					Expect(fakeK8sClient.Get(ctx, revisionRef, revision)).To(Succeed())
					Expect(revision.GetAnnotations()).NotTo(HaveKey(v1alpha1.ReconciliationIntervalAnnotation))
					Expect(revision.GetAnnotations()).To(HaveKeyWithValue("example.com/unrelated", "keep-me"))
				})

				It("declines to mirror an out-of-policy value onto the revision, and still reconciles", func() {
					promise.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "30s"})
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

					result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

					Expect(fakeK8sClient.Get(ctx, revisionRef, revision)).To(Succeed())
					Expect(revision.GetAnnotations()).NotTo(HaveKey(v1alpha1.ReconciliationIntervalAnnotation))
				})

				It("does not modify the revision for an older Promise version", func() {
					oldRevisionRef := revisionRef

					promise.Labels[v1alpha1.PromiseVersionLabel] = "v1.0.1"
					promise.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "5m"})
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

					result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

					newRevisionName := objectutil.GenerateDeterministicObjectName(promise.GetName(), "v1.0.1")
					newRevision := &v1alpha1.PromiseRevision{}
					Expect(fakeK8sClient.Get(ctx, types.NamespacedName{Name: newRevisionName}, newRevision)).To(Succeed())
					Expect(newRevision.GetAnnotations()).To(HaveKeyWithValue(v1alpha1.ReconciliationIntervalAnnotation, "5m"))

					oldRevision := &v1alpha1.PromiseRevision{}
					Expect(fakeK8sClient.Get(ctx, oldRevisionRef, oldRevision)).To(Succeed())
					Expect(oldRevision.GetAnnotations()).NotTo(HaveKey(v1alpha1.ReconciliationIntervalAnnotation))
				})
			})

			When("the Promise is managed by a PromiseRelease", func() {
				BeforeEach(func() {
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					promise.Labels["kratix.io/promise-release-name"] = "redis"
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
				})

				It("does not mirror the Promise's reconciliation-interval annotation onto the revision", func() {
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					promise.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "5m"})
					Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())

					_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())

					Expect(fakeK8sClient.Get(ctx, revisionRef, revision)).To(Succeed())
					Expect(revision.GetAnnotations()).NotTo(HaveKey(v1alpha1.ReconciliationIntervalAnnotation))
				})

				It("leaves a hand-set annotation on the latest revision untouched by a reconcile", func() {
					Expect(fakeK8sClient.Get(ctx, revisionRef, revision)).To(Succeed())
					revision.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "10m"})
					Expect(fakeK8sClient.Update(ctx, revision)).To(Succeed())

					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
					_, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())

					Expect(fakeK8sClient.Get(ctx, revisionRef, revision)).To(Succeed())
					Expect(revision.GetAnnotations()).To(HaveKeyWithValue(v1alpha1.ReconciliationIntervalAnnotation, "10m"))
				})
			})

			When("the Promise Version is not a valid Object Name", func() {
				BeforeEach(func() {
					promise.Labels[v1alpha1.PromiseVersionLabel] = "v1.ALLCAPS"
					Expect(fakeK8sClient.Update(context.TODO(), promise)).To(Succeed())
					Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())

					result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
						funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
					})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))
				})

				It("generates a valid Revision anyways", func() {
					revisionList := &v1alpha1.PromiseRevisionList{}
					Expect(fakeK8sClient.List(ctx, revisionList, &client.ListOptions{
						LabelSelector: labels.SelectorFromSet(map[string]string{
							"kratix.io/promise-name": promise.GetName(),
						}),
					})).To(Succeed())
					Expect(revisionList.Items).To(HaveLen(2))
					var revision v1alpha1.PromiseRevision
					found := false
					for _, r := range revisionList.Items {
						if r.Spec.Version == "v1.ALLCAPS" {
							revision = r
							found = true
							break
						}
					}
					Expect(found).To(BeTrue(), "expected to find revision with version v1.ALLCAPS")
					Expect(revision.GetName()).To(HavePrefix(promise.GetName()))
					Expect(revision.Spec.Version).To(Equal("v1.ALLCAPS"))
					Expect(revision.Spec.PromiseSpec).To(Equal(promise.Spec))
					Expect(revision.Spec.PromiseRef.Name).To(Equal(promise.GetName()))
				})
			})
		})

		When("the Promise does not have a version label", func() {
			It("creates a versionless revision", func() {
				promise = createPromise(promisePath)
				delete(promise.Labels, v1alpha1.PromiseVersionLabel)
				Expect(fakeK8sClient.Update(context.TODO(), promise)).To(Succeed())

				result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

				revisionList := &v1alpha1.PromiseRevisionList{}
				Expect(fakeK8sClient.List(ctx, revisionList, &client.ListOptions{
					LabelSelector: labels.SelectorFromSet(promise.GenerateSharedLabels()),
				})).To(Succeed())
				Expect(revisionList.Items).To(HaveLen(1))
				Expect(revisionList.Items[0].Spec.Version).To(Equal("not-set"))
				Expect(revisionList.Items[0].HasLatestRevisionLabel()).To(BeTrue())
			})
		})

		When("the revision exists but it is not the latest", func() {
			It("applies the latest label when the promise is reapplied", func() {
				promise = createPromise(promisePath)
				Expect(fakeK8sClient.Update(context.TODO(), promise)).To(Succeed())

				promiseVersion := promise.GetLabels()[v1alpha1.PromiseVersionLabel]

				revision := v1alpha1.NewPromiseRevision(promise, promiseVersion)
				Expect(fakeK8sClient.Create(ctx, revision)).To(Succeed())

				result, err := t.reconcileUntilCompletion(reconciler, promise, &opts{
					funcs: []func(client.Object) error{autoMarkCRDAsEstablished},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{RequeueAfter: reconciler.ReconciliationInterval}))

				revisionList := &v1alpha1.PromiseRevisionList{}
				Expect(fakeK8sClient.List(ctx, revisionList, &client.ListOptions{
					LabelSelector: labels.SelectorFromSet(promise.GenerateSharedLabels()),
				})).To(Succeed())
				Expect(revisionList.Items).To(HaveLen(1))
				Expect(revisionList.Items[0].Spec.Version).To(Equal(promiseVersion))
				Expect(revisionList.Items[0].HasLatestRevisionLabel()).To(BeTrue())
			})
		})
	})

	Describe("Reconciling dependent Promises when a PromiseRevision changes", func() {
		var revision *v1alpha1.PromiseRevision

		BeforeEach(func() {
			required := &v1alpha1.Promise{ObjectMeta: metav1.ObjectMeta{Name: "kafka"}}
			Expect(fakeK8sClient.Create(ctx, required)).To(Succeed())
			Expect(fakeK8sClient.Get(ctx, types.NamespacedName{Name: "kafka"}, required)).To(Succeed())
			required.Status.RequiredBy = []v1alpha1.RequiredBy{
				{Promise: v1alpha1.PromiseSummary{Name: "app-one"}, RequiredVersion: "v1.0.0"},
				{Promise: v1alpha1.PromiseSummary{Name: "app-two"}, RequiredVersion: "v2.0.0"},
			}
			Expect(fakeK8sClient.Status().Update(ctx, required)).To(Succeed())

			revision = v1alpha1.NewPromiseRevision(required, "v1.0.0")
		})

		It("enqueues every Promise that requires the revision's Promise", func() {
			Expect(reconciler.PromisesRequiringRevision(ctx, revision)).To(ConsistOf(
				reconcile.Request{NamespacedName: types.NamespacedName{Name: "app-one"}},
				reconcile.Request{NamespacedName: types.NamespacedName{Name: "app-two"}},
			))
		})

		It("enqueues nothing when the revision has no promise name label", func() {
			revision.SetLabels(nil)
			Expect(reconciler.PromisesRequiringRevision(ctx, revision)).To(BeEmpty())
		})

		It("enqueues nothing when the revision's Promise is gone", func() {
			revision.SetLabels(map[string]string{v1alpha1.PromiseNameLabel: "does-not-exist"})
			Expect(reconciler.PromisesRequiringRevision(ctx, revision)).To(BeEmpty())
		})
	})

	Describe("Reconciling a Promise when its own PromiseRevision's reconciliation-interval annotation changes", func() {
		var revision *v1alpha1.PromiseRevision

		BeforeEach(func() {
			promise = &v1alpha1.Promise{ObjectMeta: metav1.ObjectMeta{Name: "redis"}}
			revision = v1alpha1.NewPromiseRevision(promise, "v1.0.0")
		})

		It("maps a PromiseRevision to its own Promise", func() {
			Expect(controller.PromiseForRevision(ctx, revision)).To(ConsistOf(
				reconcile.Request{NamespacedName: types.NamespacedName{Name: "redis"}},
			))
		})

		It("enqueues nothing when the revision has no promise name", func() {
			revision.Spec.PromiseRef.Name = ""
			Expect(controller.PromiseForRevision(ctx, revision)).To(BeEmpty())
		})

		It("does not fire when the annotation is unchanged", func() {
			oldRevision := revision.DeepCopy()
			oldRevision.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "5m"})
			newRevision := revision.DeepCopy()
			newRevision.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "5m"})

			predicate := controller.PromiseRevisionAnnotationChangedPredicate()
			Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldRevision, ObjectNew: newRevision})).To(BeFalse())
		})

		It("fires when the annotation value changes", func() {
			oldRevision := revision.DeepCopy()
			oldRevision.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "5m"})
			newRevision := revision.DeepCopy()
			newRevision.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "10m"})

			predicate := controller.PromiseRevisionAnnotationChangedPredicate()
			Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldRevision, ObjectNew: newRevision})).To(BeTrue())
		})

		It("does not fire when a rewrite only reformats the same duration", func() {
			oldRevision := revision.DeepCopy()
			oldRevision.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "1m"})
			newRevision := revision.DeepCopy()
			newRevision.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "60s"})

			predicate := controller.PromiseRevisionAnnotationChangedPredicate()
			Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldRevision, ObjectNew: newRevision})).To(BeFalse())
		})

		It("fires when the duration actually changes", func() {
			oldRevision := revision.DeepCopy()
			oldRevision.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "1m"})
			newRevision := revision.DeepCopy()
			newRevision.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "5m"})

			predicate := controller.PromiseRevisionAnnotationChangedPredicate()
			Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldRevision, ObjectNew: newRevision})).To(BeTrue())
		})

		It("does not fire when both values fail to parse", func() {
			oldRevision := revision.DeepCopy()
			oldRevision.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "soon"})
			newRevision := revision.DeepCopy()
			newRevision.SetAnnotations(map[string]string{v1alpha1.ReconciliationIntervalAnnotation: "later"})

			predicate := controller.PromiseRevisionAnnotationChangedPredicate()
			Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldRevision, ObjectNew: newRevision})).To(BeFalse())
		})
	})
})

func autoMarkCRDAsEstablished(obj client.Object) error {
	crd, err := fakeApiExtensionsClient.CustomResourceDefinitions().Get(context.Background(), expectedCRDName, metav1.GetOptions{})

	if err != nil {
		return err
	}
	crd.Status.Conditions = append(crd.Status.Conditions, apiextensionsv1.CustomResourceDefinitionCondition{
		Type:               apiextensionsv1.Established,
		Status:             apiextensionsv1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
	})
	_, err = fakeApiExtensionsClient.CustomResourceDefinitions().Update(context.Background(), crd, metav1.UpdateOptions{})
	if err != nil {
		return err
	}
	return nil
}

func getWork(namespace, promiseName, resourceName, pipelineName string) v1alpha1.Work {
	ExpectWithOffset(1, fakeK8sClient).NotTo(BeNil())
	works := v1alpha1.WorkList{}

	l := map[string]string{}
	l[v1alpha1.PromiseNameLabel] = promiseName
	l[v1alpha1.WorkTypeLabel] = v1alpha1.WorkTypeStaticDependency

	if pipelineName != "" {
		l[v1alpha1.PipelineNameLabel] = pipelineName
		l[v1alpha1.WorkTypeLabel] = v1alpha1.WorkTypePromise
	}

	if resourceName != "" {
		l[v1alpha1.ResourceNameLabel] = resourceName
		l[v1alpha1.WorkTypeLabel] = v1alpha1.WorkTypeResource
	}

	workSelectorLabel := labels.FormatLabels(l)
	selector, err := labels.Parse(workSelectorLabel)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())

	err = fakeK8sClient.List(context.Background(), &works, &client.ListOptions{
		LabelSelector: selector,
		Namespace:     namespace,
	})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	ExpectWithOffset(1, works.Items).To(HaveLen(1))

	return works.Items[0]
}

func createRedisRequest(name string) *unstructured.Unstructured {
	GinkgoHelper()
	resReqBytes, err := os.ReadFile(resourceRequestPath)
	Expect(err).ToNot(HaveOccurred())

	rr := &unstructured.Unstructured{}
	Expect(yaml.Unmarshal(resReqBytes, rr)).To(Succeed())
	rr.SetName(name)
	Expect(fakeK8sClient.Create(ctx, rr)).To(Succeed())
	return rr
}

func redisRequestLabels(rr *unstructured.Unstructured) map[string]string {
	GinkgoHelper()
	updated := &unstructured.Unstructured{}
	updated.SetGroupVersionKind(rr.GroupVersionKind())
	Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(rr), updated)).To(Succeed())
	return updated.GetLabels()
}

func createPromise(promisePath string) *v1alpha1.Promise {
	promise := promiseFromFile(promisePath)
	promiseName = client.ObjectKeyFromObject(promise)

	promiseCommonLabels = map[string]string{
		"kratix.io/promise-name": promise.GetName(),
	}

	Expect(fakeK8sClient.Create(ctx, promise)).To(Succeed())
	Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
	promise.UID = "1234abcd"
	Expect(fakeK8sClient.Update(ctx, promise)).To(Succeed())
	Expect(fakeK8sClient.Get(ctx, promiseName, promise)).To(Succeed())
	return promise
}

// markLatestRevision marks promise's sole PromiseRevision as latest, so reconciliation resolves
// against its (already promise-synced) spec snapshot instead of falling back to the live Promise.
func markLatestRevision(promise *v1alpha1.Promise) {
	GinkgoHelper()

	revisionList := v1alpha1.PromiseRevisionList{}
	Expect(fakeK8sClient.List(ctx, &revisionList, &client.ListOptions{
		LabelSelector: labels.SelectorFromSet(promise.GenerateSharedLabels()),
	})).To(Succeed())
	Expect(revisionList.Items).To(HaveLen(1))

	revision := &revisionList.Items[0]
	revision.Status.Latest = true
	Expect(fakeK8sClient.Status().Update(ctx, revision)).To(Succeed())
}

func inCompressedContents(compressedContent string, content []byte) bool {
	decompressedContent, err := compression.DecompressContent([]byte(compressedContent))
	Expect(err).ToNot(HaveOccurred())
	return bytes.Contains(decompressedContent, content)
}

func markWorkflowAsCompleted(obj *unstructured.Unstructured) {
	resourceutil.SetCondition(obj, &metav1.Condition{
		Type:               resourceutil.ConfigureWorkflowCompletedCondition,
		Status:             metav1.ConditionTrue,
		Message:            "Pipelines completed",
		Reason:             "PipelinesExecutedSuccessfully",
		LastTransitionTime: metav1.NewTime(time.Now()),
	})
}

func markPromiseWorkflowAsCompleted(client client.Client, p *v1alpha1.Promise) {
	p.Status.Conditions = []metav1.Condition{
		{
			Type:               string(resourceutil.ConfigureWorkflowCompletedCondition),
			Status:             metav1.ConditionTrue,
			Message:            "Pipelines completed",
			Reason:             "PipelinesExecutedSuccessfully",
			LastTransitionTime: metav1.NewTime(time.Now()),
		},
	}
	Expect(client.Status().Update(ctx, p)).To(Succeed())
}

func markPromiseWorkflowAsRunning(client client.Client, p *v1alpha1.Promise) {
	p.Status.Conditions = []metav1.Condition{
		{
			Type:               string(resourceutil.ConfigureWorkflowCompletedCondition),
			Status:             metav1.ConditionFalse,
			Message:            "Pipelines are still in progress",
			Reason:             resourceutil.PipelinesInProgressReason,
			LastTransitionTime: metav1.NewTime(time.Now()),
		},
	}
	Expect(client.Status().Update(ctx, p)).To(Succeed())
}

func markPromiseWorkflowAsWaitingForPipelineOutput(client client.Client, p *v1alpha1.Promise) {
	p.Status.Conditions = []metav1.Condition{
		{
			Type:               string(resourceutil.ConfigureWorkflowCompletedCondition),
			Status:             metav1.ConditionFalse,
			Message:            "Waiting for the output of pipeline \"first\" to be written to its Destinations",
			Reason:             resourceutil.WaitingForPipelineOutputReason,
			LastTransitionTime: metav1.NewTime(time.Now()),
		},
	}
	Expect(client.Status().Update(ctx, p)).To(Succeed())
}

func markPromiseWorkflowAsFailed(client client.Client, p *v1alpha1.Promise) {
	p.Status.Conditions = []metav1.Condition{
		{
			Type:               string(resourceutil.ConfigureWorkflowCompletedCondition),
			Status:             metav1.ConditionFalse,
			Message:            "Pipelines failed",
			Reason:             "Pipeline",
			LastTransitionTime: metav1.NewTime(time.Now()),
		},
	}
	Expect(client.Status().Update(ctx, p)).To(Succeed())
}

func reconcileOnceToUpdateReadinessConditions(reconciler *controller.PromiseReconciler) {
	GinkgoHelper()
	result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: promiseName})
	Expect(err).NotTo(HaveOccurred())
	Expect(result).To(Equal(ctrl.Result{}))
}

func getCondition(p *v1alpha1.Promise, condType string) (*metav1.Condition, error) {
	for _, cond := range p.Status.Conditions {
		if cond.Type == condType {
			return &cond, nil
		}
	}
	return nil, fmt.Errorf("cannot find condition of type %s", condType)
}

func assertPromiseAvailableCondition(cond *metav1.Condition) {
	ExpectWithOffset(1, cond.Type).To(Equal(v1alpha1.PromiseAvailableConditionType))
	ExpectWithOffset(1, cond.Status).To(Equal(metav1.ConditionTrue))
	ExpectWithOffset(1, cond.Message).To(Equal("Ready to fulfil resource requests"))
	ExpectWithOffset(1, cond.Reason).To(Equal(v1alpha1.PromiseAvailableConditionTrueReason))
	ExpectWithOffset(1, cond.LastTransitionTime).ToNot(BeNil())
}

func assertPromiseUnavailableCondition(cond *metav1.Condition) {
	ExpectWithOffset(1, cond.Type).To(Equal(v1alpha1.PromiseAvailableConditionType))
	ExpectWithOffset(1, cond.Status).To(Equal(metav1.ConditionFalse))
	ExpectWithOffset(1, cond.Message).To(Equal("Cannot fulfil resource requests"))
	ExpectWithOffset(1, cond.Reason).To(Equal(v1alpha1.PromiseAvailableConditionFalseReason))
	ExpectWithOffset(1, cond.LastTransitionTime).ToNot(BeNil())
}

// installRequiredPromise creates a required Promise sitting at the given live version and
// status, along with the PromiseRevision the Promise controller would have created for that
// version. Use installPromiseRevision to add revisions the promise has since upgraded past.
func installRequiredPromise(name, version, status string) {
	requiredPromise := &v1alpha1.Promise{}
	requiredPromiseName := types.NamespacedName{
		Name: name,
	}
	err := fakeK8sClient.Create(ctx, &v1alpha1.Promise{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
	})

	Expect(err).ToNot(HaveOccurred())
	Expect(fakeK8sClient.Get(ctx, requiredPromiseName, requiredPromise)).To(Succeed())
	requiredPromise.Status.Status = status
	requiredPromise.Status.Version = version

	requiredPromise.Status.Kratix.Status = status
	requiredPromise.Status.Kratix.Version = version
	Expect(fakeK8sClient.Status().Update(ctx, requiredPromise)).To(Succeed())

	installPromiseRevision(name, version)
}

// installPromiseRevision creates the PromiseRevision the Promise controller would have left
// behind for a version of a promise, without moving the promise's live version. The Promise
// itself need not exist yet, so revisions can be declared in whichever order reads best.
func installPromiseRevision(promiseName, version string) {
	revision := v1alpha1.NewPromiseRevision(
		&v1alpha1.Promise{ObjectMeta: metav1.ObjectMeta{Name: promiseName}}, version)
	Expect(fakeK8sClient.Create(ctx, revision)).To(Succeed())
}

// markAllWorksAsReady stands in for the Work reconciler, which does not run in these tests.
// It ignores the object it is handed; reconcileUntilCompletion calls it once per pass, which
// is enough to catch Works the Promise controller has only just created.
func markAllWorksAsReady(client.Object) error {
	works := &v1alpha1.WorkList{}
	if err := fakeK8sClient.List(ctx, works); err != nil {
		return err
	}
	for i := range works.Items {
		work := &works.Items[i]
		apimeta.SetStatusCondition(&work.Status.Conditions, metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionTrue,
			Reason:  "Ready",
			Message: "Ready",
		})
		if err := fakeK8sClient.Status().Update(ctx, work); err != nil {
			return err
		}
	}
	return nil
}

func createAndUpdateWork(work *v1alpha1.Work, status metav1.ConditionStatus, message string) {
	work.Status = v1alpha1.WorkStatus{
		Conditions: []metav1.Condition{
			{
				Type:    "Ready",
				Status:  status,
				Message: message,
			},
		},
	}

	Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
	Expect(fakeK8sClient.Status().Update(ctx, work)).To(Succeed())
}

// aggregate events from the event recorder channel
// increase event limits if we are sending more than 50
func aggregateEvents(events <-chan string) string {
	allEvents := []string{}
	deadline := time.After(1 * time.Second)

	for len(allEvents) < 50 {
		select {
		case e := <-events:
			allEvents = append(allEvents, e)
		case <-deadline:
			return strings.Join(allEvents, "\n")
		default:
			time.Sleep(50 * time.Millisecond)
		}
	}

	return strings.Join(allEvents, "\n")
}
