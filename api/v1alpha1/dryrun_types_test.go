package v1alpha1_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

var _ = Describe("DryRun schema", Ordered, ContinueOnFailure, func() {
	var previews dynamic.ResourceInterface

	BeforeAll(func() {
		environment := &envtest.Environment{CRDDirectoryPaths: []string{"../../config/crd/bases/platform.kratix.io_dryruns.yaml"}}
		cfg, err := environment.Start()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(environment.Stop)
		client, err := dynamic.NewForConfig(cfg)
		Expect(err).NotTo(HaveOccurred())
		previews = client.Resource(schema.GroupVersionResource{Group: "platform.kratix.io", Version: "v1alpha1", Resource: "dryruns"}).Namespace("default")
	})

	preview := func(resource map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "platform.kratix.io/v1alpha1", "kind": "DryRun",
			"metadata": map[string]any{"generateName": "preview-"},
			"spec": map[string]any{
				"promiseRef":         map[string]any{"name": "redis"},
				"resourceRequestRef": map[string]any{"name": "my-redis"},
				"resource":           resource,
			},
		}}
	}

	DescribeTable("rejects invalid proposals even without client validation", func(ctx SpecContext, resource map[string]any) {
		_, err := previews.Create(ctx, preview(resource), metav1.CreateOptions{FieldValidation: "Ignore"})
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

	It("preserves the proposed request and rejects unsupported metadata on update", func(ctx SpecContext) {
		resource := map[string]any{
			"spec": map[string]any{"settings": map[string]any{"size": "small"}},
			"metadata": map[string]any{
				"labels":      map[string]any{"team": "data"},
				"annotations": map[string]any{"ci.example.com/pr": "42"},
			},
		}
		created, err := previews.Create(ctx, preview(resource), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(created.Object["spec"]).To(HaveKeyWithValue("resource", resource))
		for _, invalid := range []map[string]any{
			{"extra": map[string]any{}},
			{"labels": nil},
			{"annotations": map[string]any{"pr": nil}},
		} {
			Expect(unstructured.SetNestedField(created.Object, invalid, "spec", "resource", "metadata")).To(Succeed())
			_, err = previews.Update(ctx, created, metav1.UpdateOptions{FieldValidation: "Ignore"})
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid for %v, got %v", invalid, err)
		}
	})
})
