package system_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	promiseConversionAssetsPath     = "assets/promise-conversion"
	promiseConversionV1PromiseName  = "conversion-v1"
	promiseConversionV1alpha1Name   = "conversion-v1alpha1"
	promiseConversionPromiseCRDName = "promises.platform.kratix.io"
)

func setPromiseV1Served(served bool) {
	GinkgoHelper()
	versionNames := strings.Fields(platform.Kubectl("get", "crd", promiseConversionPromiseCRDName, "-o=jsonpath={.spec.versions[*].name}"))
	v1Index := slices.Index(versionNames, "v1")
	Expect(v1Index).NotTo(Equal(-1))

	patch := fmt.Sprintf(`[{"op":"replace","path":"/spec/versions/%d/served","value":%t}]`, v1Index, served)
	platform.Kubectl("patch", "crd", promiseConversionPromiseCRDName, "--type=json", "-p", patch)
}

var _ = Describe("Promise conversion between v1 and v1alpha1", Label("config-mutating"), Serial, Ordered, func() {
	BeforeAll(func() {
		setPromiseV1Served(true)
		DeferCleanup(func() {
			platform.EventuallyKubectlDelete("promise", promiseConversionV1PromiseName)
			platform.EventuallyKubectlDelete("promise", promiseConversionV1alpha1Name)
			setPromiseV1Served(false)
		})

		platform.EventuallyKubectl("apply", "-f", filepath.Join(promiseConversionAssetsPath, "v1-promise.yaml"))
		platform.Kubectl("apply", "-f", filepath.Join(promiseConversionAssetsPath, "v1alpha1-promise.yaml"))
	})

	It("stores a v1 Promise as v1alpha1, with its step as a configure pipeline and its v1 spec in an annotation", func() {
		Expect(platform.Kubectl("get", "promises.v1alpha1.platform.kratix.io", promiseConversionV1PromiseName,
			"-o=jsonpath={.spec.workflows.resource.configure[0].metadata.name}")).To(Equal("deploy"))
		Expect(platform.Kubectl("get", "promises.v1alpha1.platform.kratix.io", promiseConversionV1PromiseName,
			`-o=jsonpath={.metadata.annotations.kratix\.io/v1-spec}`)).NotTo(BeEmpty())
	})

	It("reads a v1 Promise back as v1, without the annotation", func() {
		Expect(platform.Kubectl("get", "promises.v1.platform.kratix.io", promiseConversionV1PromiseName,
			"-o=jsonpath={.spec.resource.steps[0].id}")).To(Equal("deploy"))
		Expect(platform.Kubectl("get", "promises.v1.platform.kratix.io", promiseConversionV1PromiseName,
			`-o=jsonpath={.metadata.annotations.kratix\.io/v1-spec}`)).To(BeEmpty())
	})

	It("reads a v1alpha1 Promise as v1, with its configure pipelines as steps", func() {
		Expect(platform.Kubectl("get", "promises.v1.platform.kratix.io", promiseConversionV1alpha1Name,
			"-o=jsonpath={.spec.resource.steps[0].id}")).To(Equal("instance-configure"))
	})
})
