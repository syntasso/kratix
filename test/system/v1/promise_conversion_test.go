package system_test

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	promiseConversionAssetsPath    = "assets/promise-conversion"
	promiseConversionV1PromiseName = "conversion-v1"
	promiseConversionV1alpha1Name  = "conversion-v1alpha1"
	promiseConversionLiteralName   = "conversion-literal"
)

var _ = Describe("Promise conversion between v1 and v1alpha1", Serial, Ordered, func() {
	BeforeAll(func() {
		setPromiseV1Served(true)
		DeferCleanup(func() {
			platform.EventuallyKubectlDelete("promise", promiseConversionV1PromiseName)
			platform.EventuallyKubectlDelete("promise", promiseConversionV1alpha1Name)
			platform.EventuallyKubectlDelete("promise", promiseConversionLiteralName)
			setPromiseV1Served(false)
		})

		platform.EventuallyKubectl("apply", "-f", filepath.Join(promiseConversionAssetsPath, "v1-promise.yaml"))
		platform.Kubectl("apply", "-f", filepath.Join(promiseConversionAssetsPath, "v1alpha1-promise.yaml"))
		platform.Kubectl("apply", "-f", filepath.Join(promiseConversionAssetsPath, "v1alpha1-literal-promise.yaml"))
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

	It("keeps a literal ${ in a v1alpha1 Promise's dependencies when the Promise is read and written as v1", func() {
		const script = "echo ${colour:=blue}"

		By("escaping it in v1, so that it isn't read as an expression")
		Expect(platform.Kubectl("get", "promises.v1.platform.kratix.io", promiseConversionLiteralName,
			"-o=jsonpath={.spec.promise.steps[0].manifests[0].data.script}")).To(Equal("echo $${colour:=blue}"))

		By("writing the Promise back as v1")
		v1File := filepath.Join(GinkgoT().TempDir(), "promise.yaml")
		Eventually(func(g Gomega) { // Kratix may update the Promise in between, and the replace is then refused.
			v1Promise := platform.KubectlG(g, "get", "promises.v1.platform.kratix.io", promiseConversionLiteralName, "-o=yaml")
			g.Expect(os.WriteFile(v1File, []byte(v1Promise), 0o600)).To(Succeed())
			platform.KubectlG(g, "replace", "-f", v1File)
		}).Should(Succeed())

		Expect(platform.Kubectl("get", "promises.v1alpha1.platform.kratix.io", promiseConversionLiteralName,
			`-o=jsonpath={.metadata.annotations.kratix\.io/v1-spec}`)).NotTo(BeEmpty())
		Expect(platform.Kubectl("get", "promises.v1alpha1.platform.kratix.io", promiseConversionLiteralName,
			"-o=jsonpath={.spec.dependencies[0].data.script}")).To(Equal(script))
	})
})
