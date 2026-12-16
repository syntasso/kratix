package apply_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/syntasso/kratix/lib/apply"
)

var _ = Describe("Status", func() {
	var (
		ctx   context.Context
		thing *unstructured.Unstructured
	)

	setKratixField := func(obj *unstructured.Unstructured) (bool, error) {
		return true, unstructured.SetNestedField(obj.Object, "from-kratix", "status", "kratix", "field")
	}

	latest := func() *unstructured.Unstructured {
		obj := newThing(thing.GetName())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(thing), obj)).To(Succeed())
		return obj
	}

	BeforeEach(func() {
		ctx = context.Background()
		thing = newThing("thing-" + rand.String(6))
		Expect(k8sClient.Create(ctx, thing)).To(Succeed())
	})

	It("writes Kratix's fields", func() {
		written, err := apply.Status(ctx, k8sClient, thing, setKratixField)

		Expect(err).NotTo(HaveOccurred())
		Expect(written).To(BeTrue())
		Expect(latest().Object["status"]).To(HaveKeyWithValue("kratix", HaveKeyWithValue("field", "from-kratix")))
	})

	It("keeps a field another writer set after Kratix read the object", func() {
		readByKratix := latest()

		pipelineWrite := latest()
		Expect(unstructured.SetNestedField(pipelineWrite.Object, "from-pipeline", "status", "pipelineField")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, pipelineWrite)).To(Succeed())

		written, err := apply.Status(ctx, k8sClient, readByKratix, setKratixField)

		Expect(err).NotTo(HaveOccurred())
		Expect(written).To(BeTrue())
		Expect(latest().Object["status"]).To(SatisfyAll(
			HaveKeyWithValue("pipelineField", "from-pipeline"),
			HaveKeyWithValue("kratix", HaveKeyWithValue("field", "from-kratix")),
		))
	})

	It("writes nothing when Kratix's fields haven't changed", func() {
		before := latest()

		written, err := apply.Status(ctx, k8sClient, before, func(*unstructured.Unstructured) (bool, error) {
			return false, nil
		})

		Expect(err).NotTo(HaveOccurred())
		Expect(written).To(BeFalse())
		Expect(latest().GetResourceVersion()).To(Equal(before.GetResourceVersion()))
	})
})
