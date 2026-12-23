package system_test

import (
	"encoding/json"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/test/kubeutils"

	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
)

const (
	manifestsExpressionsAssetsPath  = "assets/manifests-expressions"
	manifestsExpressionsPromiseName = "v1-manifests-expressions"
	manifestsExpressionsRequestKind = "manifestsexpressions"
	manifestsExpressionsRequestName = "manifests-expressions-req"
)

var _ = Describe("A request for a v1 Promise whose manifests read the request", Serial, func() {
	BeforeEach(func() {
		SetDefaultEventuallyTimeout(3 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)
		kubeutils.SetTimeoutAndInterval(3*time.Minute, 2*time.Second)

		setPromiseV1Served(true)
		DeferCleanup(func() {
			platform.EventuallyKubectlDelete(manifestsExpressionsRequestKind, manifestsExpressionsRequestName, "--namespace=default")
			platform.EventuallyKubectlDelete("promise", manifestsExpressionsPromiseName)
			setPromiseV1Served(false)
		})

		applyV1Promise(filepath.Join(manifestsExpressionsAssetsPath, "promise.yaml"))
		Eventually(func() string {
			return platform.Kubectl("get", "promises.v1alpha1.platform.kratix.io", manifestsExpressionsPromiseName,
				"-o=jsonpath={.status.status}")
		}).Should(Equal("Available"))

		platform.EventuallyKubectl("apply", "-f", filepath.Join(manifestsExpressionsAssetsPath, "request.yaml"))
	})

	It("fills the manifests from the request's name, spec and status, and updates them when the request changes", func() {
		By("filling the values, including a status field that another step writes")
		var workBefore platformv1alpha1.Work
		Eventually(func(g Gomega) {
			var content string
			workBefore, content = manifestsExpressionsWork(g)
			g.Expect(content).To(SatisfyAll(
				ContainSubstring("name: "+manifestsExpressionsRequestName+"-config"),
				ContainSubstring("colour: blue"),
				ContainSubstring("host: db.local"),
			))
		}).Should(Succeed())
		platform.Kubectl("wait", "--for=condition=Ready", manifestsExpressionsRequestKind+"/"+manifestsExpressionsRequestName,
			"--namespace=default", "--timeout=3m")

		By("updating the same Work when the request changes")
		platform.Kubectl("apply", "-f", filepath.Join(manifestsExpressionsAssetsPath, "request-changed.yaml"))
		Eventually(func(g Gomega) {
			work, content := manifestsExpressionsWork(g)
			g.Expect(content).To(SatisfyAll(ContainSubstring("colour: green"), ContainSubstring("host: db.local")))
			g.Expect(work.UID).To(Equal(workBefore.UID))
		}).Should(Succeed())
	})
})

func manifestsExpressionsWork(g Gomega) (platformv1alpha1.Work, string) {
	output := platform.KubectlG(g, "get", "works", "--namespace=default", "-o=json",
		"--selector=kratix.io/promise-name="+manifestsExpressionsPromiseName+
			",kratix.io/resource-name="+manifestsExpressionsRequestName+
			",kratix.io/step=config")
	var works platformv1alpha1.WorkList
	g.Expect(json.Unmarshal([]byte(output), &works)).To(Succeed())
	g.Expect(works.Items).To(HaveLen(1))
	content, err := compression.DecompressContent([]byte(works.Items[0].Spec.WorkloadGroups[0].Workloads[0].Content))
	g.Expect(err).NotTo(HaveOccurred())
	return works.Items[0], string(content)
}
