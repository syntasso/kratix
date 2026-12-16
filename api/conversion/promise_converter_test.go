package conversion_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/conversion"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

var _ = Describe("NewPromiseConverter", func() {
	It("converts Promises both ways through v1", func() {
		scheme := runtime.NewScheme()
		Expect(platformv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(platformv1.AddToScheme(scheme)).To(Succeed())
		converter, err := conversion.NewPromiseConverter()(scheme)
		Expect(err).NotTo(HaveOccurred())

		v1Promise := &platformv1.Promise{
			TypeMeta:   metav1.TypeMeta{APIVersion: platformv1.SchemeGroupVersion.String(), Kind: "Promise"},
			ObjectMeta: metav1.ObjectMeta{Name: "postgres"},
			Spec: platformv1.PromiseSpec{Resource: platformv1.ResourceSpec{Steps: []platformv1.Step{{
				ID: "db",
				Pipeline: &platformv1.PipelineStep{Configure: &platformv1alpha1.PipelineSpec{
					Containers: []platformv1alpha1.Container{{Name: "provision", Image: "ghcr.io/acme/pg-provision:1.4"}},
				}},
			}}}},
		}
		stored := &platformv1alpha1.Promise{TypeMeta: metav1.TypeMeta{APIVersion: platformv1alpha1.GroupVersion.String(), Kind: "Promise"}}
		Expect(converter.ConvertObject(context.Background(), v1Promise, stored)).To(Succeed())
		Expect(stored.Spec.Workflows.Resource.Configure).To(HaveLen(1))

		readBack := &platformv1.Promise{TypeMeta: metav1.TypeMeta{APIVersion: platformv1.SchemeGroupVersion.String(), Kind: "Promise"}}
		Expect(converter.ConvertObject(context.Background(), stored, readBack)).To(Succeed())
		Expect(readBack.Spec).To(Equal(v1Promise.Spec))
	})
})
