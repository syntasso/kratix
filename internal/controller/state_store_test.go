package controller_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/controller"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

var _ = Describe("which state store changes reconcile it", func() {
	var oldStore *v1alpha1.GitStateStore

	shouldReconcile := func(newStore *v1alpha1.GitStateStore) bool {
		return controller.StateStoreChangedPredicate().Update(event.UpdateEvent{
			ObjectOld: oldStore,
			ObjectNew: newStore,
		})
	}

	BeforeEach(func() {
		oldStore = &v1alpha1.GitStateStore{ObjectMeta: metav1.ObjectMeta{
			Generation: 1,
			Finalizers: []string{"kratix.io/wait-for-destinations"},
		}}
	})

	It("reconciles when the generation changes", func() {
		newStore := oldStore.DeepCopy()
		newStore.SetGeneration(2)

		Expect(shouldReconcile(newStore)).To(BeTrue())
	})

	It("reconciles when the finalizers change", func() {
		newStore := oldStore.DeepCopy()
		newStore.SetFinalizers(nil)

		Expect(shouldReconcile(newStore)).To(BeTrue())
	})

	It("does not reconcile when only the status changes", func() {
		newStore := oldStore.DeepCopy()
		newStore.Status.Status = "Ready"

		Expect(shouldReconcile(newStore)).To(BeFalse())
	})
})
