package apply_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/apply"
)

var _ = Describe("Objects", func() {
	var (
		ctx       context.Context
		namespace string
	)

	BeforeEach(func() {
		ctx = context.Background()
		namespace = "apply-" + rand.String(6)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
	})

	configMap := func(name string, data map[string]string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Data:       data,
		}
	}

	get := func(name string) (*corev1.ConfigMap, error) {
		cm := &corev1.ConfigMap{}
		err := k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, cm)
		return cm, err
	}

	It("creates the objects that don't exist", func() {
		Expect(apply.Objects(ctx, k8sClient, []client.Object{
			configMap("first", map[string]string{"a": "1"}),
			&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: namespace}},
		})).To(Succeed())

		cm, err := get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(cm.Data).To(Equal(map[string]string{"a": "1"}))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "second"}, &corev1.ServiceAccount{})).To(Succeed())
	})

	It("leaves an object that already exists as it was", func() {
		serviceAccount := func(kept string) *corev1.ServiceAccount {
			return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
				Name: "existing", Namespace: namespace, Labels: map[string]string{"kept": kept},
			}}
		}
		Expect(k8sClient.Create(ctx, serviceAccount("yes"))).To(Succeed())
		before := &corev1.ServiceAccount{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "existing"}, before)).To(Succeed())

		Expect(apply.Objects(ctx, k8sClient, []client.Object{
			serviceAccount("no"),
			configMap("new", nil),
		})).To(Succeed())

		after := &corev1.ServiceAccount{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "existing"}, after)).To(Succeed())
		Expect(after.Labels).To(HaveKeyWithValue("kept", "yes"))
		Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
		_, err := get("new")
		Expect(err).NotTo(HaveOccurred())
	})

	It("updates the data of a ConfigMap that already exists", func() {
		Expect(k8sClient.Create(ctx, configMap("existing", map[string]string{"destinations": "dev"}))).To(Succeed())

		Expect(apply.Objects(ctx, k8sClient, []client.Object{
			configMap("existing", map[string]string{"destinations": "prod"}),
		})).To(Succeed())

		after, err := get("existing")
		Expect(err).NotTo(HaveOccurred())
		Expect(after.Data).To(Equal(map[string]string{"destinations": "prod"}))
	})

	It("does not write a ConfigMap whose data has not changed", func() {
		Expect(k8sClient.Create(ctx, configMap("existing", map[string]string{"destinations": "dev"}))).To(Succeed())
		before, err := get("existing")
		Expect(err).NotTo(HaveOccurred())

		Expect(apply.Objects(ctx, k8sClient, []client.Object{
			configMap("existing", map[string]string{"destinations": "dev"}),
		})).To(Succeed())

		after, err := get("existing")
		Expect(err).NotTo(HaveOccurred())
		Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
	})

	Describe("a Work that already exists", func() {
		work := func(content string) *platformv1alpha1.Work {
			return &platformv1alpha1.Work{
				ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: namespace, Labels: map[string]string{"step": "manifests"}},
				Spec: platformv1alpha1.WorkSpec{
					PromiseName: "redis",
					WorkloadGroups: []platformv1alpha1.WorkloadGroup{{
						ID:        "group",
						Workloads: []platformv1alpha1.Workload{{Filepath: "app.yaml", Content: content}},
					}},
				},
			}
		}

		getWork := func() *platformv1alpha1.Work {
			w := &platformv1alpha1.Work{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "existing"}, w)).To(Succeed())
			return w
		}

		It("updates its spec when the spec has changed", func() {
			Expect(k8sClient.Create(ctx, work("old"))).To(Succeed())

			Expect(apply.Objects(ctx, k8sClient, []client.Object{work("new")})).To(Succeed())

			Expect(getWork().Spec.WorkloadGroups[0].Workloads[0].Content).To(Equal("new"))
		})

		It("does not write it when nothing has changed", func() {
			Expect(k8sClient.Create(ctx, work("same"))).To(Succeed())
			before := getWork()

			Expect(apply.Objects(ctx, k8sClient, []client.Object{work("same")})).To(Succeed())

			Expect(getWork().ResourceVersion).To(Equal(before.ResourceVersion))
		})
	})

	It("stops at the first failed create and names the object", func() {
		err := apply.Objects(ctx, k8sClient, []client.Object{
			configMap("Not_A_Valid_Name", nil),
			configMap("after", nil),
		})

		Expect(err).To(MatchError(ContainSubstring("ConfigMap " + namespace + "/Not_A_Valid_Name")))
		_, getErr := get("after")
		Expect(getErr).To(MatchError(ContainSubstring("not found")))
	})
})
