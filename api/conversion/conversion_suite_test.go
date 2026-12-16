package conversion_test

import (
	"context"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/conversion"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	webhookconversion "sigs.k8s.io/controller-runtime/pkg/webhook/conversion"
)

func TestConversion(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Conversion Suite")
}

var promiseConverter webhookconversion.Converter

var _ = BeforeSuite(func() {
	scheme := runtime.NewScheme()
	Expect(platformv1alpha1.AddToScheme(scheme)).To(Succeed())
	Expect(platformv1.AddToScheme(scheme)).To(Succeed())
	var err error
	promiseConverter, err = conversion.NewPromiseConverter()(scheme)
	Expect(err).NotTo(HaveOccurred())
})

func convertToV1(src *platformv1alpha1.Promise, dst *platformv1.Promise) error {
	src = src.DeepCopy()
	src.TypeMeta = metav1.TypeMeta{APIVersion: platformv1alpha1.GroupVersion.String(), Kind: "Promise"}
	dst.TypeMeta = metav1.TypeMeta{APIVersion: platformv1.SchemeGroupVersion.String(), Kind: "Promise"}
	return promiseConverter.ConvertObject(context.Background(), src, dst)
}

func convertFromV1(src *platformv1.Promise, dst *platformv1alpha1.Promise) error {
	src = src.DeepCopy()
	src.TypeMeta = metav1.TypeMeta{APIVersion: platformv1.SchemeGroupVersion.String(), Kind: "Promise"}
	dst.TypeMeta = metav1.TypeMeta{APIVersion: platformv1alpha1.GroupVersion.String(), Kind: "Promise"}
	return promiseConverter.ConvertObject(context.Background(), src, dst)
}
