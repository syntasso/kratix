package v1alpha1_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

var _ = Describe("DryRun schema", Ordered, ContinueOnFailure, func() {
	var dryRuns dynamic.ResourceInterface

	BeforeAll(func() {
		environment := &envtest.Environment{CRDDirectoryPaths: []string{"../../config/crd/bases/platform.kratix.io_dryruns.yaml"}}
		cfg, err := environment.Start()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(environment.Stop)
		client, err := dynamic.NewForConfig(cfg)
		Expect(err).NotTo(HaveOccurred())
		dryRuns = client.Resource(schema.GroupVersionResource{Group: "platform.kratix.io", Version: "v1alpha1", Resource: "dryruns"}).Namespace("default")
	})

	newDryRun := func(resource map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "platform.kratix.io/v1alpha1", "kind": "DryRun",
			"metadata": map[string]any{"generateName": "dry-run-"},
			"spec": map[string]any{
				"promiseRef":         map[string]any{"name": "redis"},
				"resourceRequestRef": map[string]any{"name": "my-redis"},
				"resource":           resource,
			},
		}}
	}

	DescribeTable("rejects invalid proposals even without client validation", func(ctx SpecContext, resource map[string]any) {
		_, err := dryRuns.Create(ctx, newDryRun(resource), metav1.CreateOptions{FieldValidation: "Ignore"})
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid, got %v", err)
	},
		Entry("unknown metadata map", map[string]any{"spec": map[string]any{}, "metadata": map[string]any{"other": map[string]any{}}}),
		Entry("identity", map[string]any{"spec": map[string]any{}, "metadata": map[string]any{"name": "another"}}),
		Entry("unknown null metadata", map[string]any{"spec": map[string]any{}, "metadata": map[string]any{"other": nil}}),
		Entry("null annotations", map[string]any{"spec": map[string]any{}, "metadata": map[string]any{"annotations": nil}}),
		Entry("null label value", map[string]any{"spec": map[string]any{}, "metadata": map[string]any{"labels": map[string]any{"team": nil}}}),
		Entry("flat spec", map[string]any{"size": "small"}),
		Entry("non-string label", map[string]any{"spec": map[string]any{}, "metadata": map[string]any{"labels": map[string]any{"count": true}}}),
	)

	It("allows the controller to add a finalizer to a DryRun with empty metadata", func(ctx SpecContext) {
		created, err := dryRuns.Create(ctx, newDryRun(map[string]any{"spec": map[string]any{}, "metadata": map[string]any{}}), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		var typed v1alpha1.DryRun
		Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(created.Object, &typed)).To(Succeed())
		typed.Finalizers = []string{"kratix.io/dry-run-cleanup"}
		created.Object, err = runtime.DefaultUnstructuredConverter.ToUnstructured(&typed)
		Expect(err).NotTo(HaveOccurred())
		_, err = dryRuns.Update(ctx, created, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
	})

	DescribeTable("rejects changes to spec.resource.metadata on an existing DryRun", func(ctx SpecContext, before, after map[string]any) {
		resource := map[string]any{"spec": map[string]any{}}
		if before != nil {
			resource["metadata"] = before
		}
		created, err := dryRuns.Create(ctx, newDryRun(resource), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		if after == nil {
			unstructured.RemoveNestedField(created.Object, "spec", "resource", "metadata")
		} else {
			Expect(unstructured.SetNestedField(created.Object, after, "spec", "resource", "metadata")).To(Succeed())
		}
		_, err = dryRuns.Update(ctx, created, metav1.UpdateOptions{})
		Expect(err).To(MatchError(ContainSubstring("resource.metadata is immutable")))
	},
		Entry("add", nil, map[string]any{"labels": map[string]any{"team": "data"}}),
		Entry("remove", map[string]any{"annotations": map[string]any{"pr": "42"}}, nil),
		Entry("replace", map[string]any{"labels": map[string]any{"team": "data"}}, map[string]any{"labels": map[string]any{"team": "ops"}}),
	)

	It("preserves nested spec fields, labels and annotations", func(ctx SpecContext) {
		resource := map[string]any{
			"spec": map[string]any{"settings": map[string]any{"size": "small"}},
			"metadata": map[string]any{
				"labels":      map[string]any{"team": "data"},
				"annotations": map[string]any{"ci.example.com/pr": "42"},
			},
		}
		created, err := dryRuns.Create(ctx, newDryRun(resource), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(created.Object["spec"]).To(HaveKeyWithValue("resource", resource))
	})
})
