package controller_test

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/controller"
	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/lib/objectutil"
	"github.com/syntasso/kratix/lib/resourceutil"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("DryRun", func() {
	Context("Promise version", func() {
		var (
			promise *v1alpha1.Promise
			dryRun  *v1alpha1.DryRun
		)

		BeforeEach(func() {
			promise = createPromise(promisePath)
			promise.Spec.Workflows.Config.DryRun = &v1alpha1.DryRunWorkflowConfig{Supported: true}
			createPromiseRevision(fakeK8sClient, promise, "v1.0.0")
			createPromiseRevision(fakeK8sClient, promise, "v2.0.0")

			dryRun = &v1alpha1.DryRun{
				ObjectMeta: metav1.ObjectMeta{Name: "preview", Namespace: "default"},
				Spec: v1alpha1.DryRunSpec{
					PromiseRef: v1alpha1.DryRunPromiseRef{Name: promise.Name},
					ResourceRequestRef: v1alpha1.DryRunResourceRequestRef{
						Name: "existing-request",
					},
					Resource: v1alpha1.DryRunResource{
						Spec: runtime.RawExtension{Raw: []byte(`{"size":"large"}`)},
					},
				},
			}
		})

		DescribeTable("pins the request to the selected revision",
			func(requestedVersion, expectedVersion string) {
				dryRun.Spec.PromiseRef.Version = requestedVersion
				Expect(fakeK8sClient.Create(ctx, dryRun)).To(Succeed())

				reconciler := &controller.DryRunReconciler{
					Client:    fakeK8sClient,
					APIReader: fakeK8sClient,
					Scheme:    scheme.Scheme,
					Log:       ctrl.Log.WithName("DryRun"),
				}
				_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dryRun)})
				Expect(err).NotTo(HaveOccurred())
				_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dryRun)})
				Expect(err).NotTo(HaveOccurred())

				bindings := &v1alpha1.ResourceBindingList{}
				Expect(fakeK8sClient.List(ctx, bindings, client.InNamespace(dryRun.Namespace))).To(Succeed())
				Expect(bindings.Items).To(HaveLen(1))
				Expect(bindings.Items[0].Spec.Version).To(Equal(expectedVersion))
				bindings.Items[0].Labels["controller-added"] = "preserved"
				Expect(fakeK8sClient.Update(ctx, &bindings.Items[0])).To(Succeed())

				rrName := objectutil.GenerateDeterministicObjectName("kratix-dry-run-" + dryRun.Name)
				gvk, _, err := promise.GetAPI()
				Expect(err).NotTo(HaveOccurred())
				request := &unstructured.Unstructured{}
				request.SetGroupVersionKind(*gvk)
				Expect(fakeK8sClient.Get(ctx, client.ObjectKey{Name: rrName, Namespace: dryRun.Namespace}, request)).NotTo(Succeed())

				Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(dryRun), dryRun)).To(Succeed())
				Expect(dryRun.Status.PromiseVersion).To(Equal(expectedVersion))

				createPromiseRevision(fakeK8sClient, promise, "v3.0.0")
				_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dryRun)})
				Expect(err).NotTo(HaveOccurred())
				Expect(fakeK8sClient.Get(ctx, client.ObjectKey{Name: rrName, Namespace: dryRun.Namespace}, request)).To(Succeed())
				Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(&bindings.Items[0]), &bindings.Items[0])).To(Succeed())
				Expect(bindings.Items[0].Labels).To(HaveKeyWithValue("controller-added", "preserved"))
				Expect(bindings.Items[0].Spec.Version).To(Equal(expectedVersion))
				Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(dryRun), dryRun)).To(Succeed())
				Expect(dryRun.Status.PromiseVersion).To(Equal(expectedVersion))
				Expect(bindings.Items[0].Spec.ResourceRef).To(Equal(v1alpha1.ResourceRef{
					Name:      rrName,
					Namespace: dryRun.Namespace,
				}))
			},
			Entry("when version is omitted", "", "v2.0.0"),
			Entry("when version is latest", "latest", "v2.0.0"),
			Entry("when an exact version is requested", "v1.0.0", "v1.0.0"),
		)

		It("waits when the created binding is not visible yet", func() {
			dryRun.Spec.PromiseRef.Version = "v1.0.0"
			Expect(fakeK8sClient.Create(ctx, dryRun)).To(Succeed())

			reconciler := &controller.DryRunReconciler{
				Client:    fakeK8sClient,
				APIReader: fakeK8sClient,
				Scheme:    scheme.Scheme,
				Log:       ctrl.Log.WithName("DryRun"),
			}
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dryRun)}
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			reconciler.Client = &staleResourceBindingClient{Client: fakeK8sClient, hideBindingOnce: true}
			result, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		})

		It("does not create dry run resources when the Promise revision does not support dry runs", func() {
			dryRun.Spec.PromiseRef.Version = "v1.0.0"
			Expect(fakeK8sClient.Create(ctx, dryRun)).To(Succeed())

			revisions := &v1alpha1.PromiseRevisionList{}
			Expect(fakeK8sClient.List(ctx, revisions, client.MatchingLabels{
				v1alpha1.PromiseNameLabel: promise.Name,
			})).To(Succeed())
			for i := range revisions.Items {
				if revisions.Items[i].Spec.Version == "v1.0.0" {
					revisions.Items[i].Spec.PromiseSpec.Workflows.Config.DryRun = nil
					Expect(fakeK8sClient.Update(ctx, &revisions.Items[i])).To(Succeed())
				}
			}

			reconciler := &controller.DryRunReconciler{
				Client:    fakeK8sClient,
				APIReader: fakeK8sClient,
				Scheme:    scheme.Scheme,
				Log:       ctrl.Log.WithName("DryRun"),
			}
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dryRun)}
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			bindings := &v1alpha1.ResourceBindingList{}
			Expect(fakeK8sClient.List(ctx, bindings, client.InNamespace(dryRun.Namespace))).To(Succeed())
			Expect(bindings.Items).To(BeEmpty())

			gvk, _, err := promise.GetAPI()
			Expect(err).NotTo(HaveOccurred())
			resourceRequest := &unstructured.Unstructured{}
			resourceRequest.SetGroupVersionKind(*gvk)
			requestName := objectutil.GenerateDeterministicObjectName("kratix-dry-run-" + dryRun.Name)
			err = fakeK8sClient.Get(ctx, client.ObjectKey{Name: requestName, Namespace: dryRun.Namespace}, resourceRequest)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())

			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(dryRun), dryRun)).To(Succeed())
			Expect(dryRun.Status.PromiseVersion).To(Equal("v1.0.0"))
			Expect(dryRun.Status.Conditions).To(ContainElement(SatisfyAll(
				HaveField("Type", "Completed"),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Message", ContainSubstring("does not support dry runs")),
			)))
		})

		Describe("compound components", func() {
			createComponentOutput := func() string {
				gvk, _, err := promise.GetAPI()
				Expect(err).NotTo(HaveOccurred())
				manifest := []byte(fmt.Sprintf(`apiVersion: %s
kind: %s
metadata:
  name: component
  namespace: default
  labels:
    %s: preview
spec:
  size: small
`, gvk.GroupVersion().String(), gvk.Kind, v1alpha1.ParentResourceNameLabel))
				compressed, err := compression.CompressContent(manifest)
				Expect(err).NotTo(HaveOccurred())
				requestName := objectutil.GenerateDeterministicObjectName("kratix-dry-run-" + dryRun.Name)
				work := &v1alpha1.Work{
					ObjectMeta: metav1.ObjectMeta{Name: "component-output", Namespace: dryRun.Namespace, Labels: map[string]string{
						v1alpha1.PromiseNameLabel:  promise.Name,
						v1alpha1.ResourceNameLabel: requestName,
						v1alpha1.WorkTypeLabel:     v1alpha1.WorkTypeResource,
						v1alpha1.DryRunLabel:       "true",
					}},
					Spec: v1alpha1.WorkSpec{WorkloadGroups: []v1alpha1.WorkloadGroup{{
						Workloads: []v1alpha1.Workload{{Filepath: "component.yaml", Content: string(compressed)}},
					}}},
				}
				Expect(fakeK8sClient.Create(ctx, work)).To(Succeed())
				return requestName
			}

			It("creates a supported component DryRun pinned to the checked revision", func() {
				requestName := createComponentOutput()
				reconciler := &controller.DryRunReconciler{Client: fakeK8sClient, APIReader: fakeK8sClient, Scheme: scheme.Scheme}
				ensured, unsupported, err := controller.EnsureComponentDryRuns(
					ctx, reconciler, dryRun, promise, requestName, dryRun.Namespace)
				Expect(err).NotTo(HaveOccurred())
				Expect(ensured).To(HaveLen(1))
				Expect(unsupported).To(BeEmpty())

				child := &v1alpha1.DryRun{}
				Expect(fakeK8sClient.Get(ctx, client.ObjectKey{Name: ensured[0], Namespace: dryRun.Namespace}, child)).To(Succeed())
				Expect(child.Spec.PromiseRef).To(Equal(v1alpha1.DryRunPromiseRef{Name: promise.Name, Version: "v2.0.0"}))

				createPromiseRevision(fakeK8sClient, promise, "v3.0.0")
				_, _, err = controller.EnsureComponentDryRuns(
					ctx, reconciler, dryRun, promise, requestName, dryRun.Namespace)
				Expect(err).NotTo(HaveOccurred())
				Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(child), child)).To(Succeed())
				Expect(child.Spec.PromiseRef.Version).To(Equal("v2.0.0"))
			})

			It("reports an unsupported component without creating a child DryRun", func() {
				revisions := &v1alpha1.PromiseRevisionList{}
				Expect(fakeK8sClient.List(ctx, revisions, client.MatchingLabels{
					v1alpha1.PromiseNameLabel: promise.Name,
				})).To(Succeed())
				for i := range revisions.Items {
					if revisions.Items[i].Spec.Version == "v2.0.0" {
						revisions.Items[i].Spec.PromiseSpec.Workflows.Config.DryRun = nil
						Expect(fakeK8sClient.Update(ctx, &revisions.Items[i])).To(Succeed())
					}
				}

				requestName := createComponentOutput()
				reconciler := &controller.DryRunReconciler{Client: fakeK8sClient, APIReader: fakeK8sClient, Scheme: scheme.Scheme}
				ensured, unsupported, err := controller.EnsureComponentDryRuns(
					ctx, reconciler, dryRun, promise, requestName, dryRun.Namespace)
				Expect(err).NotTo(HaveOccurred())
				Expect(ensured).To(BeEmpty())
				Expect(unsupported).To(ConsistOf(SatisfyAll(
					HaveField("Promise", promise.Name),
					HaveField("Request", "component"),
					HaveField("Phase", v1alpha1.DryRunComponentFailed),
					HaveField("Message", ContainSubstring("does not support dry runs")),
				)))
				children := &v1alpha1.DryRunList{}
				Expect(fakeK8sClient.List(ctx, children, client.InNamespace(dryRun.Namespace))).To(Succeed())
				Expect(children.Items).To(BeEmpty())
			})
		})

		Describe("where the dry run runs", func() {
			var reconciler *controller.DryRunReconciler

			// writeWork writes a resource Work the way a pipeline would. resourceNamespace is
			// the request-namespace label, empty when the pipeline ran in the request's namespace.
			writeWork := func(name, namespace, resourceName, resourceNamespace string, dryRunWork bool, files map[string]string) {
				GinkgoHelper()
				workLabels := resourceutil.GetWorkLabels(
					promise.Name, resourceName, resourceNamespace, "configure", v1alpha1.WorkTypeResource)
				if dryRunWork {
					workLabels[v1alpha1.DryRunLabel] = "true"
				}
				var workloads []v1alpha1.Workload
				for path, content := range files {
					compressed, err := compression.CompressContent([]byte(content))
					Expect(err).NotTo(HaveOccurred())
					workloads = append(workloads, v1alpha1.Workload{Filepath: path, Content: string(compressed)})
				}
				Expect(fakeK8sClient.Create(ctx, &v1alpha1.Work{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: workLabels},
					Spec:       v1alpha1.WorkSpec{WorkloadGroups: []v1alpha1.WorkloadGroup{{Workloads: workloads}}},
				})).To(Succeed())
			}

			componentOutput := func(spec string) map[string]string {
				GinkgoHelper()
				gvk, _, err := promise.GetAPI()
				Expect(err).NotTo(HaveOccurred())
				return map[string]string{"component.yaml": fmt.Sprintf(`apiVersion: %s
kind: %s
metadata:
  name: component
  namespace: default
  labels:
    kratix.io/parent-resource-name: preview
    team: payments
%s`, gvk.GroupVersion().String(), gvk.Kind, spec)}
			}

			summary := func() string {
				GinkgoHelper()
				summaryWork := &v1alpha1.Work{}
				Expect(fakeK8sClient.Get(ctx, client.ObjectKey{
					Name:      objectutil.GenerateDeterministicObjectName(promise.Name + "-" + dryRun.Name + "-dry-run-summary"),
					Namespace: dryRun.Namespace,
				}, summaryWork)).To(Succeed())
				content, err := compression.DecompressContent(
					[]byte(summaryWork.Spec.WorkloadGroups[0].Workloads[0].Content))
				Expect(err).NotTo(HaveOccurred())
				return string(content)
			}

			// reconcileUntilRequestExists drives a DryRun until its throwaway request exists,
			// then marks the request's Works as succeeded so the next reconcile reads the Works.
			reconcileUntilRequestExists := func(dr *v1alpha1.DryRun, requestName, requestNamespace string) *unstructured.Unstructured {
				GinkgoHelper()
				gvk, _, err := promise.GetAPI()
				Expect(err).NotTo(HaveOccurred())
				rr := &unstructured.Unstructured{}
				rr.SetGroupVersionKind(*gvk)
				Eventually(func() error {
					if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dr)}); err != nil {
						return err
					}
					return fakeK8sClient.Get(ctx, client.ObjectKey{Name: requestName, Namespace: requestNamespace}, rr)
				}).WithTimeout(time.Second).Should(Succeed())
				resourceutil.SetCondition(rr, &metav1.Condition{
					Type:               resourceutil.WorksSucceededCondition,
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Now(),
				})
				Expect(fakeK8sClient.Status().Update(ctx, rr)).To(Succeed())
				return rr
			}

			reconcileOnce := func(dr *v1alpha1.DryRun) ctrl.Result {
				GinkgoHelper()
				result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dr)})
				Expect(err).NotTo(HaveOccurred())
				return result
			}

			bindingsIn := func(namespace string) []v1alpha1.ResourceBinding {
				GinkgoHelper()
				bindings := &v1alpha1.ResourceBindingList{}
				Expect(fakeK8sClient.List(ctx, bindings, client.InNamespace(namespace))).To(Succeed())
				return bindings.Items
			}

			BeforeEach(func() {
				reconciler = &controller.DryRunReconciler{
					Client:    fakeK8sClient,
					APIReader: fakeK8sClient,
					Scheme:    scheme.Scheme,
					Log:       ctrl.Log.WithName("DryRun"),
				}
			})

			It("skips DryRuns with the old spec format but still finalises them on deletion", func() {
				legacy := &v1alpha1.DryRun{ObjectMeta: dryRun.ObjectMeta}
				legacy.Spec.PromiseRef = dryRun.Spec.PromiseRef
				legacy.Spec.ResourceRequestRef = dryRun.Spec.ResourceRequestRef
				legacy.Finalizers = []string{"kratix.io/dry-run-cleanup"}
				Expect(json.Unmarshal([]byte(`{"size":"large"}`), &legacy.Spec.Resource)).To(Succeed())
				Expect(fakeK8sClient.Create(ctx, legacy)).To(Succeed())

				reconcileOnce(legacy)
				reconcileOnce(legacy)
				Expect(bindingsIn(legacy.Namespace)).To(BeEmpty())

				Expect(fakeK8sClient.Delete(ctx, legacy)).To(Succeed())
				reconcileOnce(legacy)
				err := fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(legacy), &v1alpha1.DryRun{})
				Expect(apierrors.IsNotFound(err)).To(BeTrue())
			})

			It("fails the parent DryRun if component metadata changes during the dry run", func() {
				dryRun.CreationTimestamp = metav1.Now()
				Expect(fakeK8sClient.Create(ctx, dryRun)).To(Succeed())
				requestName := objectutil.GenerateDeterministicObjectName("kratix-dry-run-" + dryRun.Name)
				reconcileUntilRequestExists(dryRun, requestName, dryRun.Namespace)
				writeWork("component-output", dryRun.Namespace, requestName, "", true, componentOutput("  annotations: {commit: abc}"))
				Expect(reconcileOnce(dryRun).RequeueAfter).To(BeNumerically(">", 0))

				work := &v1alpha1.Work{}
				Expect(fakeK8sClient.Get(ctx, client.ObjectKey{Name: "component-output", Namespace: dryRun.Namespace}, work)).To(Succeed())
				updated, err := compression.CompressContent([]byte(componentOutput("  annotations: {commit: def}")["component.yaml"]))
				Expect(err).NotTo(HaveOccurred())
				work.Spec.WorkloadGroups[0].Workloads[0].Content = string(updated)
				Expect(fakeK8sClient.Update(ctx, work)).To(Succeed())

				reconcileOnce(dryRun)
				Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(dryRun), dryRun)).To(Succeed())
				Expect(dryRun.Status.Conditions).To(ContainElement(SatisfyAll(
					HaveField("Type", "Completed"), HaveField("Status", metav1.ConditionFalse),
					HaveField("Message", "metadata changed for component default/component; create a new DryRun"),
				)))
			})

			It("removes stale lookup annotations without losing unrelated annotations", func() {
				Expect(fakeK8sClient.Create(ctx, dryRun)).To(Succeed())
				requestName := objectutil.GenerateDeterministicObjectName("kratix-dry-run-" + dryRun.Name)
				rr := reconcileUntilRequestExists(dryRun, requestName, dryRun.Namespace)
				annotations := rr.GetAnnotations()
				Expect(annotations).To(HaveKeyWithValue("kratix.io/dry-run-resource-name", "existing-request"))
				annotations["preserve"] = "yes"
				rr.SetAnnotations(annotations)
				Expect(fakeK8sClient.Update(ctx, rr)).To(Succeed())

				Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(dryRun), dryRun)).To(Succeed())
				dryRun.Spec.ResourceRequestRef.Name = ""
				Expect(fakeK8sClient.Update(ctx, dryRun)).To(Succeed())
				reconcileOnce(dryRun)

				Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(rr), rr)).To(Succeed())
				Expect(rr.GetAnnotations()).To(Equal(map[string]string{"preserve": "yes"}))
			})

			It("stores native request metadata without overriding Kratix controls", func() {
				dryRun.Labels = map[string]string{"outer": "ignored"}
				dryRun.Annotations = map[string]string{"outer": "ignored"}
				dryRun.Spec.ResourceRequestRef.Namespace = "team-a"
				dryRun.Spec.Resource.Metadata = v1alpha1.DryRunResourceMetadata{
					"labels": {
						"team": "payments", "kratix.io/dry-run": "false", "kratix.io/promise-name": "other",
						"kratix.io/dry-run-owner": "other", "kratix.io/dry-run-owner-namespace": "other",
						"kratix.io/paused": "true", "kratix.io/manual-reconciliation": "true",
						"kratix.io/workflow-suspended": "true", "internal.workflows.kratix.io/run-from-start": "true",
					},
					"annotations": {
						"commit": "abc<123>", "kratix.io/dry-run-resource-name": "wrong",
						"kratix.io/dry-run-resource-namespace": "wrong", "kratix.io/trace-parent": "wrong",
					},
				}
				Expect(fakeK8sClient.Create(ctx, dryRun)).To(Succeed())

				requestName := objectutil.GenerateDeterministicObjectName("kratix-dry-run-" + dryRun.Name)
				rr := reconcileUntilRequestExists(dryRun, requestName, dryRun.Namespace)
				Expect(rr.Object["spec"]).To(Equal(map[string]any{"size": "large"}))
				Expect(rr.GetLabels()).To(Equal(map[string]string{
					"team":                              "payments",
					"kratix.io/promise-name":            promise.Name,
					"kratix.io/dry-run":                 "true",
					"kratix.io/dry-run-owner":           "preview",
					"kratix.io/dry-run-owner-namespace": "default",
				}))
				Expect(rr.GetAnnotations()).To(Equal(map[string]string{
					"commit":                               "abc<123>",
					"kratix.io/dry-run-resource-name":      "existing-request",
					"kratix.io/dry-run-resource-namespace": "team-a",
				}))
			})

			for _, field := range resourcePipelineNamespaceFields {
				When("the DryRun's Promise revision runs live resource workflows in a pipeline namespace via "+field.name, func() {
					const pipelineNamespace = "pipelines"
					var requestName string

					BeforeEach(func() {
						revisionPromise := promise.DeepCopy()
						field.set(revisionPromise, pipelineNamespace)
						createPromiseRevision(fakeK8sClient, revisionPromise, "v3.0.0")
						dryRun.Spec.PromiseRef.Version = "v3.0.0"
						Expect(fakeK8sClient.Create(ctx, dryRun)).To(Succeed())
						requestName = objectutil.GenerateDeterministicObjectName("kratix-dry-run-" + dryRun.Name)
					})

					It("creates the throwaway request and its binding in the DryRun's namespace", func() {
						reconcileUntilRequestExists(dryRun, requestName, dryRun.Namespace)

						bindings := bindingsIn(dryRun.Namespace)
						Expect(bindings).To(HaveLen(1))
						Expect(bindings[0].Spec.ResourceRef).To(Equal(v1alpha1.ResourceRef{Name: requestName, Namespace: dryRun.Namespace}))
						Expect(bindingsIn(pipelineNamespace)).To(BeEmpty())
					})

					It("writes the summary from the dry-run Works in the request's namespace, diffed against the live Works", func() {
						gvk, _, err := promise.GetAPI()
						Expect(err).NotTo(HaveOccurred())
						liveRequest := &unstructured.Unstructured{}
						liveRequest.SetGroupVersionKind(*gvk)
						liveRequest.SetName("existing-request")
						liveRequest.SetNamespace(dryRun.Namespace)
						Expect(fakeK8sClient.Create(ctx, liveRequest)).To(Succeed())
						createResourceBinding(fakeK8sClient, promise, liveRequest, "v3.0.0")

						reconcileUntilRequestExists(dryRun, requestName, dryRun.Namespace)
						writeWork("dry-run", dryRun.Namespace, requestName, "", true, map[string]string{"app.yaml": "size: large\n"})
						writeWork("live", pipelineNamespace, "existing-request", dryRun.Namespace, false, map[string]string{"app.yaml": "size: large\n"})
						writeWork("z-other-live", pipelineNamespace, "existing-request", "team-b", false, map[string]string{"app.yaml": "size: small\n"})

						reconcileOnce(dryRun)

						Expect(summary()).To(ContainSubstring("No changes."))
					})

					It("diffs against the live Works the live request's bound revision wrote", func() {
						gvk, _, err := promise.GetAPI()
						Expect(err).NotTo(HaveOccurred())
						liveRequest := &unstructured.Unstructured{}
						liveRequest.SetGroupVersionKind(*gvk)
						liveRequest.SetName("existing-request")
						liveRequest.SetNamespace(dryRun.Namespace)
						Expect(fakeK8sClient.Create(ctx, liveRequest)).To(Succeed())
						createResourceBinding(fakeK8sClient, promise, liveRequest, "v3.0.0")

						createPromiseRevision(fakeK8sClient, promise, "v4.0.0")
						dryRun.Spec.PromiseRef.Version = "v4.0.0"
						Expect(fakeK8sClient.Update(ctx, dryRun)).To(Succeed())

						reconcileUntilRequestExists(dryRun, requestName, dryRun.Namespace)
						writeWork("dry-run", dryRun.Namespace, requestName, "", true, map[string]string{"app.yaml": "size: large\n"})
						writeWork("live", pipelineNamespace, "existing-request", dryRun.Namespace, false, map[string]string{"app.yaml": "size: large\n"})

						reconcileOnce(dryRun)

						Expect(summary()).To(ContainSubstring("No changes."))
					})

					It("raises component DryRuns from the dry-run Works in the request's namespace", func() {
						reconcileUntilRequestExists(dryRun, requestName, dryRun.Namespace)
						writeWork("component-output", dryRun.Namespace, requestName, "", true, componentOutput("  annotations: {commit: abc}\nspec: {size: small}"))

						reconcileOnce(dryRun)

						children := &v1alpha1.DryRunList{}
						Expect(fakeK8sClient.List(ctx, children, client.InNamespace(dryRun.Namespace))).To(Succeed())
						var child v1alpha1.DryRun
						Expect(children.Items).To(ContainElement(HaveField("Spec.ResourceRequestRef.Name", "component"), &child))
						Expect(child.Spec.Resource.Spec.Raw).To(MatchJSON(`{"size":"small"}`))
						Expect(child.Spec.Resource.Metadata).To(Equal(v1alpha1.DryRunResourceMetadata{
							"labels":      {"kratix.io/parent-resource-name": "preview", "team": "payments"},
							"annotations": {"commit": "abc"},
						}))
					})
				})
			}

			Describe("the live Works the summary diffs against", func() {
				var requestName string

				BeforeEach(func() {
					dryRun.Spec.PromiseRef.Version = "v2.0.0"
					Expect(fakeK8sClient.Create(ctx, dryRun)).To(Succeed())
					requestName = objectutil.GenerateDeterministicObjectName("kratix-dry-run-" + dryRun.Name)
				})

				DescribeTable("diffs against only the live request's own Works",
					func(platformNamespace, liveNamespace, liveLabel, otherNamespace, otherLabel string) {
						v1alpha1.DefaultResourcePipelineNamespace = platformNamespace
						DeferCleanup(func() { v1alpha1.DefaultResourcePipelineNamespace = "" })

						gvk, _, err := promise.GetAPI()
						Expect(err).NotTo(HaveOccurred())
						liveRequest := &unstructured.Unstructured{}
						liveRequest.SetGroupVersionKind(*gvk)
						liveRequest.SetName("existing-request")
						liveRequest.SetNamespace(dryRun.Namespace)
						Expect(fakeK8sClient.Create(ctx, liveRequest)).To(Succeed())
						createResourceBinding(fakeK8sClient, promise, liveRequest, "v2.0.0")

						reconcileUntilRequestExists(dryRun, requestName, dryRun.Namespace)
						writeWork("dry-run", dryRun.Namespace, requestName, "", true, map[string]string{"app.yaml": "size: large\n"})
						writeWork("live", liveNamespace, "existing-request", liveLabel, false, map[string]string{"app.yaml": "size: large\n"})
						// Listed last, so it would replace the live Work if the lookup matched it.
						writeWork("z-other-live", otherNamespace, "existing-request", otherLabel, false, map[string]string{"app.yaml": "size: small\n"})

						reconcileOnce(dryRun)

						Expect(summary()).To(ContainSubstring("No changes."))
					},
					Entry("when no pipeline namespace is configured", "", "default", "", "team-b", ""),
					Entry("when only the platform-wide pipeline namespace is set",
						"kratix-workflows", "kratix-workflows", "default", "kratix-workflows", "team-b"),
				)

				It("shows every dry-run file as added when the live request doesn't exist", func() {
					reconcileUntilRequestExists(dryRun, requestName, dryRun.Namespace)
					writeWork("dry-run", dryRun.Namespace, requestName, "", true, map[string]string{"app.yaml": "size: large\n"})
					writeWork("leftover", dryRun.Namespace, "existing-request", "", false, map[string]string{"app.yaml": "size: large\n"})

					reconcileOnce(dryRun)

					Expect(summary()).To(ContainSubstring("1 added · 0 modified · 0 removed"))
				})

				It("fails without writing a summary when the live request's bound revision doesn't exist", func() {
					gvk, _, err := promise.GetAPI()
					Expect(err).NotTo(HaveOccurred())
					liveRequest := &unstructured.Unstructured{}
					liveRequest.SetGroupVersionKind(*gvk)
					liveRequest.SetName("existing-request")
					liveRequest.SetNamespace(dryRun.Namespace)
					Expect(fakeK8sClient.Create(ctx, liveRequest)).To(Succeed())
					createResourceBinding(fakeK8sClient, promise, liveRequest, "v9.0.0")

					reconcileUntilRequestExists(dryRun, requestName, dryRun.Namespace)
					writeWork("dry-run", dryRun.Namespace, requestName, "", true, map[string]string{"app.yaml": "size: large\n"})

					_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dryRun)})
					Expect(err).To(MatchError(ContainSubstring("v9.0.0")))

					summaryWorks := &v1alpha1.WorkList{}
					Expect(fakeK8sClient.List(ctx, summaryWorks, client.MatchingLabels{v1alpha1.DryRunSummaryLabel: "true"})).To(Succeed())
					Expect(summaryWorks.Items).To(BeEmpty())
				})
			})

			When("the DryRun's Promise revision sets a dry-run pipeline namespace", func() {
				const dryRunNamespace = "dry-runs"
				var requestName string

				BeforeEach(func() {
					revisionPromise := promise.DeepCopy()
					revisionPromise.Spec.Workflows.Config.DryRun = &v1alpha1.DryRunWorkflowConfig{
						Supported: true, PipelineNamespace: dryRunNamespace,
					}
					createPromiseRevision(fakeK8sClient, revisionPromise, "v3.0.0")
					dryRun.Spec.PromiseRef.Version = "v3.0.0"
					Expect(fakeK8sClient.Create(ctx, dryRun)).To(Succeed())
					requestName = controller.DryRunRequestName(dryRun, dryRunNamespace)
				})

				ownedBy := func(dr *v1alpha1.DryRun) client.MatchingLabels {
					return client.MatchingLabels{
						v1alpha1.DryRunOwnerLabel:          dr.Name,
						v1alpha1.DryRunOwnerNamespaceLabel: dr.Namespace,
					}
				}

				rolesFor := func(dr *v1alpha1.DryRun, opts ...client.ListOption) []rbacv1.Role {
					GinkgoHelper()
					roles := &rbacv1.RoleList{}
					Expect(fakeK8sClient.List(ctx, roles, append(opts, ownedBy(dr))...)).To(Succeed())
					return roles.Items
				}

				roleBindingsFor := func(dr *v1alpha1.DryRun, opts ...client.ListOption) []rbacv1.RoleBinding {
					GinkgoHelper()
					bindings := &rbacv1.RoleBindingList{}
					Expect(fakeK8sClient.List(ctx, bindings, append(opts, ownedBy(dr))...)).To(Succeed())
					return bindings.Items
				}

				pointLiveRequestAt := func(dr *v1alpha1.DryRun, name, namespace string) {
					GinkgoHelper()
					Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(dr), dr)).To(Succeed())
					dr.Spec.ResourceRequestRef = v1alpha1.DryRunResourceRequestRef{Name: name, Namespace: namespace}
					Expect(fakeK8sClient.Update(ctx, dr)).To(Succeed())
				}

				versionedServiceAccount := func(pipeline, version string) string {
					id := promise.Name + "-resource-configure-" + pipeline
					return objectutil.GenerateDeterministicObjectName(id, id, version)
				}

				versionedDeleteServiceAccount := func(pipeline, version string) string {
					id := promise.Name + "-resource-delete-" + pipeline
					return objectutil.GenerateDeterministicObjectName(id, id, version)
				}

				Describe("read access to the live request", func() {
					var group, plural string

					BeforeEach(func() {
						gvk, crd, err := promise.GetAPI()
						Expect(err).NotTo(HaveOccurred())
						group, plural = gvk.Group, crd.Spec.Names.Plural
					})

					It("lets the dry-run pipelines get only the live request, in the live request's namespace", func() {
						reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)

						roles := rolesFor(dryRun, client.InNamespace(dryRun.Namespace))
						Expect(roles).To(HaveLen(1))
						Expect(roles[0].Rules).To(Equal([]rbacv1.PolicyRule{{
							APIGroups:     []string{group},
							Resources:     []string{plural},
							Verbs:         []string{"get"},
							ResourceNames: []string{"existing-request"},
						}}))

						bindings := roleBindingsFor(dryRun, client.InNamespace(dryRun.Namespace))
						Expect(bindings).To(HaveLen(1))
						Expect(bindings[0].RoleRef).To(Equal(rbacv1.RoleRef{
							APIGroup: rbacv1.GroupName, Kind: "Role", Name: roles[0].Name,
						}))
						Expect(bindings[0].Subjects).To(ConsistOf(rbacv1.Subject{
							Kind:      rbacv1.ServiceAccountKind,
							Name:      versionedServiceAccount("first-pipeline", "v3.0.0"),
							Namespace: dryRunNamespace,
						}))
					})

					It("uses the namespace the live request reference names", func() {
						pointLiveRequestAt(dryRun, "existing-request", "team-a")

						reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)

						Expect(rolesFor(dryRun, client.InNamespace("team-a"))).To(HaveLen(1))
						Expect(roleBindingsFor(dryRun, client.InNamespace("team-a"))).To(HaveLen(1))
						Expect(rolesFor(dryRun, client.InNamespace(dryRun.Namespace))).To(BeEmpty())
					})

					It("binds every configure and delete pipeline's service account once, including ones pipelines name themselves", func() {
						revisionPromise := promise.DeepCopy()
						revisionPromise.Spec.Workflows.Config.DryRun = &v1alpha1.DryRunWorkflowConfig{
							Supported: true, PipelineNamespace: dryRunNamespace,
						}
						pipelineNamed := func(name, serviceAccount string) unstructured.Unstructured {
							pipeline := promise.Spec.Workflows.Resource.Configure[0].DeepCopy()
							pipeline.SetName(name)
							if serviceAccount != "" {
								Expect(unstructured.SetNestedField(pipeline.Object, serviceAccount, "spec", "rbac", "serviceAccount")).To(Succeed())
							}
							return *pipeline
						}
						revisionPromise.Spec.Workflows.Resource.Configure = append(revisionPromise.Spec.Workflows.Resource.Configure,
							pipelineNamed("second-pipeline", "custom-sa"))
						revisionPromise.Spec.Workflows.Resource.Delete = []unstructured.Unstructured{
							pipelineNamed("cleanup", ""),
							pipelineNamed("cleanup-own", "delete-sa"),
							pipelineNamed("cleanup-shared", "custom-sa"),
						}
						createPromiseRevision(fakeK8sClient, revisionPromise, "v4.0.0")
						Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(dryRun), dryRun)).To(Succeed())
						dryRun.Spec.PromiseRef.Version = "v4.0.0"
						Expect(fakeK8sClient.Update(ctx, dryRun)).To(Succeed())

						reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)

						bindings := roleBindingsFor(dryRun, client.InNamespace(dryRun.Namespace))
						Expect(bindings).To(HaveLen(1))
						Expect(bindings[0].Subjects).To(ConsistOf(
							rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: versionedServiceAccount("first-pipeline", "v4.0.0"), Namespace: dryRunNamespace},
							rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "custom-sa", Namespace: dryRunNamespace},
							rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: versionedDeleteServiceAccount("cleanup", "v4.0.0"), Namespace: dryRunNamespace},
							rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "delete-sa", Namespace: dryRunNamespace},
						))
					})

					It("grants nothing and still completes when the live request's namespace doesn't exist", func() {
						pointLiveRequestAt(dryRun, "existing-request", "missing-team")
						reconciler.Client = &missingNamespaceClient{Client: fakeK8sClient, namespace: "missing-team"}

						reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)
						reconcileOnce(dryRun)

						Expect(rolesFor(dryRun)).To(BeEmpty())
						Expect(roleBindingsFor(dryRun)).To(BeEmpty())
						Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(dryRun), dryRun)).To(Succeed())
						Expect(dryRun.Status.Conditions).To(ContainElement(SatisfyAll(
							HaveField("Type", "Completed"), HaveField("Status", metav1.ConditionTrue))))
					})

					It("moves the access when the live request reference changes namespace", func() {
						pointLiveRequestAt(dryRun, "existing-request", "team-a")
						reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)
						Expect(rolesFor(dryRun, client.InNamespace("team-a"))).To(HaveLen(1))

						pointLiveRequestAt(dryRun, "existing-request", "team-c")
						reconcileOnce(dryRun)

						Expect(rolesFor(dryRun)).To(ConsistOf(HaveField("Namespace", "team-c")))
						Expect(roleBindingsFor(dryRun)).To(ConsistOf(HaveField("Namespace", "team-c")))
					})

					It("removes the access when the DryRun stops pointing at a live request", func() {
						pointLiveRequestAt(dryRun, "existing-request", "team-a")
						reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)

						pointLiveRequestAt(dryRun, "", "")
						reconcileOnce(dryRun)

						Expect(rolesFor(dryRun)).To(BeEmpty())
						Expect(roleBindingsFor(dryRun)).To(BeEmpty())
					})

					It("grants nothing when the live request is in the dry-run pipeline namespace", func() {
						pointLiveRequestAt(dryRun, "existing-request", dryRunNamespace)

						reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)

						Expect(rolesFor(dryRun)).To(BeEmpty())
						Expect(roleBindingsFor(dryRun)).To(BeEmpty())
					})

					It("grants nothing when there is no live request", func() {
						pointLiveRequestAt(dryRun, "", "")

						reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)

						Expect(rolesFor(dryRun)).To(BeEmpty())
						Expect(roleBindingsFor(dryRun)).To(BeEmpty())
					})

					It("gives a same-named DryRun in another namespace its own Role and RoleBinding", func() {
						pointLiveRequestAt(dryRun, "existing-request", "team-a")
						other := dryRun.DeepCopy()
						other.ResourceVersion = ""
						other.Namespace = "team-b"
						Expect(fakeK8sClient.Create(ctx, other)).To(Succeed())

						reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)
						reconcileUntilRequestExists(other, controller.DryRunRequestName(other, dryRunNamespace), dryRunNamespace)

						Expect(rolesFor(dryRun, client.InNamespace("team-a"))).To(HaveLen(1))
						Expect(rolesFor(other, client.InNamespace("team-a"))).To(HaveLen(1))
						Expect(rolesFor(dryRun)[0].Name).NotTo(Equal(rolesFor(other)[0].Name))
						Expect(roleBindingsFor(dryRun)[0].Name).NotTo(Equal(roleBindingsFor(other)[0].Name))
					})
				})

				It("creates the throwaway request and its binding in the dry-run pipeline namespace", func() {
					rr := reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)
					Expect(rr.GetLabels()).To(HaveKeyWithValue(v1alpha1.DryRunLabel, "true"))
					Expect(rr.GetLabels()).To(HaveKeyWithValue(v1alpha1.DryRunOwnerLabel, dryRun.Name))

					bindings := bindingsIn(dryRunNamespace)
					Expect(bindings).To(HaveLen(1))
					Expect(bindings[0].Spec.Version).To(Equal("v3.0.0"))
					Expect(bindings[0].Spec.ResourceRef).To(Equal(v1alpha1.ResourceRef{Name: requestName, Namespace: dryRunNamespace}))
					Expect(bindingsIn(dryRun.Namespace)).To(BeEmpty())
				})

				It("writes the summary in the DryRun's namespace from the dry-run Works in the dry-run pipeline namespace", func() {
					reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)
					writeWork("dry-run", dryRunNamespace, requestName, dryRunNamespace, true, map[string]string{"app.yaml": "size: large\n"})

					reconcileOnce(dryRun)

					Expect(summary()).To(ContainSubstring("1 added · 0 modified · 0 removed"))
				})

				It("raises component DryRuns in the DryRun's namespace", func() {
					reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)
					writeWork("component-output", dryRunNamespace, requestName, dryRunNamespace, true, componentOutput(""))

					reconcileOnce(dryRun)

					children := &v1alpha1.DryRunList{}
					Expect(fakeK8sClient.List(ctx, children, client.InNamespace(dryRun.Namespace))).To(Succeed())
					var child v1alpha1.DryRun
					Expect(children.Items).To(ContainElement(SatisfyAll(
						HaveField("Spec.ResourceRequestRef.Name", "component"),
						HaveField("Spec.ResourceRequestRef.Namespace", "default"),
					), &child))
					Expect(child.Spec.Resource.Spec.Raw).To(MatchJSON(`{}`))
					Expect(child.Spec.Resource.Metadata).NotTo(HaveKey("annotations"))
				})

				It("gives a same-named DryRun in another namespace its own throwaway request", func() {
					other := dryRun.DeepCopy()
					other.ResourceVersion = ""
					other.Namespace = "team-b"
					Expect(fakeK8sClient.Create(ctx, other)).To(Succeed())
					otherRequestName := controller.DryRunRequestName(other, dryRunNamespace)
					Expect(otherRequestName).NotTo(Equal(requestName))

					reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)
					reconcileUntilRequestExists(other, otherRequestName, dryRunNamespace)

					Expect(bindingsIn(dryRunNamespace)).To(HaveLen(2))
				})

				Describe("deleting the DryRun", func() {
					var gvk *schema.GroupVersionKind

					createSummaryWork := func(dr *v1alpha1.DryRun) {
						GinkgoHelper()
						Expect(fakeK8sClient.Create(ctx, &v1alpha1.Work{
							ObjectMeta: metav1.ObjectMeta{
								Name:      "summary-" + dr.Name,
								Namespace: dr.Namespace,
								Labels: map[string]string{
									v1alpha1.DryRunLabel:        "true",
									v1alpha1.DryRunSummaryLabel: "true",
									v1alpha1.DryRunOwnerLabel:   dr.Name,
								},
							},
						})).To(Succeed())
					}

					getRequest := func(name string) error {
						rr := &unstructured.Unstructured{}
						rr.SetGroupVersionKind(*gvk)
						return fakeK8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: dryRunNamespace}, rr)
					}

					summaryWorksIn := func(namespace string) []v1alpha1.Work {
						GinkgoHelper()
						works := &v1alpha1.WorkList{}
						Expect(fakeK8sClient.List(ctx, works, client.InNamespace(namespace),
							client.MatchingLabels{v1alpha1.DryRunSummaryLabel: "true"})).To(Succeed())
						return works.Items
					}

					deleteDryRun := func(dr *v1alpha1.DryRun) {
						GinkgoHelper()
						Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(dr), dr)).To(Succeed())
						Expect(fakeK8sClient.Delete(ctx, dr)).To(Succeed())
					}

					reconcileUntilGone := func(dr *v1alpha1.DryRun) {
						GinkgoHelper()
						Eventually(func() bool {
							if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dr)}); err != nil {
								return false
							}
							err := fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(dr), &v1alpha1.DryRun{})
							return apierrors.IsNotFound(err)
						}).WithTimeout(time.Second).Should(BeTrue())
					}

					BeforeEach(func() {
						var err error
						gvk, _, err = promise.GetAPI()
						Expect(err).NotTo(HaveOccurred())
					})

					It("adds the finalizer", func() {
						reconcileOnce(dryRun)

						Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(dryRun), dryRun)).To(Succeed())
						Expect(dryRun.Finalizers).To(ContainElement(controller.DryRunFinalizer))
					})

					It("adds the finalizer to a DryRun that has already completed", func() {
						dryRun.Status.Conditions = []metav1.Condition{{
							Type: "Completed", Status: metav1.ConditionTrue, Reason: "SummaryWritten", LastTransitionTime: metav1.Now(),
						}}
						Expect(fakeK8sClient.Status().Update(ctx, dryRun)).To(Succeed())

						reconcileOnce(dryRun)

						Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(dryRun), dryRun)).To(Succeed())
						Expect(dryRun.Finalizers).To(ContainElement(controller.DryRunFinalizer))
						Expect(bindingsIn(dryRunNamespace)).To(BeEmpty())
					})

					It("removes the throwaway request, its binding and its summary Work, then lets the DryRun go", func() {
						reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)
						createSummaryWork(dryRun)

						deleteDryRun(dryRun)
						reconcileUntilGone(dryRun)

						Expect(apierrors.IsNotFound(getRequest(requestName))).To(BeTrue())
						Expect(bindingsIn(dryRunNamespace)).To(BeEmpty())
						Expect(summaryWorksIn(dryRun.Namespace)).To(BeEmpty())
						Expect(rolesFor(dryRun)).To(BeEmpty())
						Expect(roleBindingsFor(dryRun)).To(BeEmpty())
					})

					It("removes access granted for an earlier live request namespace", func() {
						pointLiveRequestAt(dryRun, "existing-request", "team-a")
						reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)
						pointLiveRequestAt(dryRun, "existing-request", "team-c")

						deleteDryRun(dryRun)
						reconcileUntilGone(dryRun)

						Expect(rolesFor(dryRun)).To(BeEmpty())
						Expect(roleBindingsFor(dryRun)).To(BeEmpty())
					})

					It("deletes and waits on what an uncached read shows, not what the cache shows", func() {
						reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)
						reconciler.APIReader = fakeK8sClient
						reconciler.Client = &hidingClient{Client: fakeK8sClient, hide: func(obj client.Object) bool {
							_, isBinding := obj.(*v1alpha1.ResourceBinding)
							_, isRequest := obj.(*unstructured.Unstructured)
							return isBinding || isRequest
						}}

						deleteDryRun(dryRun)
						reconcileUntilGone(dryRun)

						Expect(apierrors.IsNotFound(getRequest(requestName))).To(BeTrue())
						Expect(bindingsIn(dryRunNamespace)).To(BeEmpty())
					})

					It("leaves an object it doesn't own at the throwaway request's name, and that object's binding", func() {
						foreign := &unstructured.Unstructured{}
						foreign.SetGroupVersionKind(*gvk)
						foreign.SetName(requestName)
						foreign.SetNamespace(dryRunNamespace)
						foreign.SetLabels(map[string]string{v1alpha1.DryRunOwnerLabel: "someone-else"})
						Expect(fakeK8sClient.Create(ctx, foreign)).To(Succeed())
						for range 3 {
							_, _ = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dryRun)})
						}
						Expect(bindingsIn(dryRunNamespace)).To(HaveLen(1))
						createSummaryWork(dryRun)

						deleteDryRun(dryRun)
						reconcileUntilGone(dryRun)

						Expect(getRequest(requestName)).To(Succeed())
						Expect(bindingsIn(dryRunNamespace)).To(HaveLen(1))
						Expect(summaryWorksIn(dryRun.Namespace)).To(BeEmpty())
						Expect(rolesFor(dryRun)).To(BeEmpty())
						Expect(roleBindingsFor(dryRun)).To(BeEmpty())
					})

					It("logs what it is waiting for and how to get it unstuck", func() {
						rr := reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)
						Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(rr), rr)).To(Succeed())
						rr.SetFinalizers([]string{"test.kratix.io/hold"})
						Expect(fakeK8sClient.Update(ctx, rr)).To(Succeed())
						var logs []string
						reconciler.Log = funcr.New(func(_, args string) { logs = append(logs, args) }, funcr.Options{})

						deleteDryRun(dryRun)
						reconcileOnce(dryRun)

						Expect(logs).To(ContainElement(SatisfyAll(
							ContainSubstring(dryRunNamespace+"/"+requestName),
							ContainSubstring("delete pipeline"),
							ContainSubstring("remove the request's finalizers"),
						)))
					})

					It("keeps its finalizer while the throwaway request is still being deleted", func() {
						rr := reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)
						Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(rr), rr)).To(Succeed())
						rr.SetFinalizers([]string{"test.kratix.io/hold"})
						Expect(fakeK8sClient.Update(ctx, rr)).To(Succeed())

						deleteDryRun(dryRun)
						for range 3 {
							Expect(reconcileOnce(dryRun).RequeueAfter).To(BeNumerically(">", 0))
						}

						Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(dryRun), dryRun)).To(Succeed())
						Expect(dryRun.Finalizers).To(ContainElement(controller.DryRunFinalizer))
						Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(rr), rr)).To(Succeed())
						Expect(rr.GetDeletionTimestamp()).NotTo(BeNil())
						Expect(bindingsIn(dryRunNamespace)).To(HaveLen(1))

						rr.SetFinalizers(nil)
						Expect(fakeK8sClient.Update(ctx, rr)).To(Succeed())
						reconcileUntilGone(dryRun)
						Expect(bindingsIn(dryRunNamespace)).To(BeEmpty())
					})

					It("leaves the objects of a same-named DryRun in another namespace", func() {
						pointLiveRequestAt(dryRun, "existing-request", "team-a")
						other := dryRun.DeepCopy()
						other.ResourceVersion = ""
						other.Namespace = "team-b"
						Expect(fakeK8sClient.Create(ctx, other)).To(Succeed())
						otherRequestName := controller.DryRunRequestName(other, dryRunNamespace)

						reconcileUntilRequestExists(dryRun, requestName, dryRunNamespace)
						reconcileUntilRequestExists(other, otherRequestName, dryRunNamespace)
						createSummaryWork(dryRun)
						createSummaryWork(other)

						deleteDryRun(dryRun)
						reconcileUntilGone(dryRun)

						Expect(getRequest(otherRequestName)).To(Succeed())
						Expect(bindingsIn(dryRunNamespace)).To(ConsistOf(
							HaveField("Spec.ResourceRef.Name", otherRequestName)))
						Expect(summaryWorksIn(other.Namespace)).To(HaveLen(1))
						Expect(rolesFor(dryRun)).To(BeEmpty())
						Expect(rolesFor(other, client.InNamespace("team-a"))).To(HaveLen(1))
						Expect(roleBindingsFor(other, client.InNamespace("team-a"))).To(HaveLen(1))
					})
				})
			})
		})
	})

	Describe("works failure", func() {
		var (
			now             time.Time
			worksFailing    *metav1.Condition
			pipelineRunning *metav1.Condition
		)

		pipelineCompleted := func(ago time.Duration) *metav1.Condition {
			return &metav1.Condition{
				Type:               resourceutil.ConfigureWorkflowCompletedCondition,
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.NewTime(now.Add(-ago)),
			}
		}

		BeforeEach(func() {
			now = time.Now()
			worksFailing = &metav1.Condition{
				Type:    resourceutil.WorksSucceededCondition,
				Status:  metav1.ConditionFalse,
				Message: "Some works associated with this resource failed: [work-a]",
			}
			pipelineRunning = &metav1.Condition{
				Type:   resourceutil.ConfigureWorkflowCompletedCondition,
				Status: metav1.ConditionFalse,
				Reason: resourceutil.PipelinesInProgressReason,
			}
		})

		It("does not fail while the pipeline is still running", func() {
			Expect(controller.DryRunWorksFailure(pipelineRunning, worksFailing, now)).To(BeEmpty())
		})

		It("does not fail when works fail soon after the pipeline completed", func() {
			completed := pipelineCompleted(controller.DryRunWorksTimeout - time.Second)
			Expect(controller.DryRunWorksFailure(completed, worksFailing, now)).To(BeEmpty())
		})

		It("fails with the works message when works are still failing after the timeout", func() {
			completed := pipelineCompleted(controller.DryRunWorksTimeout + time.Second)
			Expect(controller.DryRunWorksFailure(completed, worksFailing, now)).To(Equal(
				"works not ready 2m0s after the pipeline completed: Some works associated with this resource failed: [work-a]"))
		})

		It("fails when works have reported nothing after the timeout", func() {
			completed := pipelineCompleted(controller.DryRunWorksTimeout + time.Second)
			Expect(controller.DryRunWorksFailure(completed, nil, now)).To(Equal(
				"works not ready 2m0s after the pipeline completed"))
		})
	})
})

type staleResourceBindingClient struct {
	client.Client
	hideBindingOnce bool
}

func (c *staleResourceBindingClient) Get(
	ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
) error {
	if _, isBinding := obj.(*v1alpha1.ResourceBinding); isBinding && c.hideBindingOnce {
		c.hideBindingOnce = false
		return apierrors.NewNotFound(schema.GroupResource{
			Group:    v1alpha1.GroupVersion.Group,
			Resource: "resourcebindings",
		}, key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

type hidingClient struct {
	client.Client
	hide func(client.Object) bool
}

func (c *hidingClient) Get(
	ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
) error {
	if c.hide(obj) {
		return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// missingNamespaceClient fails creates in one namespace the way the API server does when the
// namespace doesn't exist.
type missingNamespaceClient struct {
	client.Client
	namespace string
}

func (c *missingNamespaceClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if obj.GetNamespace() == c.namespace {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, c.namespace)
	}
	return c.Client.Create(ctx, obj, opts...)
}
