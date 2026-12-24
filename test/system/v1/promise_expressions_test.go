package system_test

import (
	"encoding/json"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/test/kubeutils"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	promiseExpressionsAssetsPath  = "assets/promise-expressions"
	promiseExpressionsPromiseName = "v1-promise-expressions"
)

func promiseExpressionsWorkContent(g Gomega) string {
	output := platform.KubectlG(g, "get", "works", "--namespace="+platformNamespace, "-o=json",
		"--selector=kratix.io/promise-name="+promiseExpressionsPromiseName+",kratix.io/step=config")
	var works platformv1alpha1.WorkList
	g.Expect(json.Unmarshal([]byte(output), &works)).To(Succeed())
	g.Expect(works.Items).To(HaveLen(1))
	content, err := compression.DecompressContent([]byte(works.Items[0].Spec.WorkloadGroups[0].Workloads[0].Content))
	g.Expect(err).NotTo(HaveOccurred())
	return string(content)
}

func promiseExpressionsResourceVersion(g Gomega) string {
	return platform.KubectlG(g, "get", "promises.v1alpha1.platform.kratix.io", promiseExpressionsPromiseName,
		"-o=jsonpath={.metadata.resourceVersion}")
}

var _ = Describe("A v1 Promise whose own manifests read the Promise", Serial, func() {
	BeforeEach(func() {
		SetDefaultEventuallyTimeout(3 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)
		kubeutils.SetTimeoutAndInterval(3*time.Minute, 2*time.Second)

		setPromiseV1Served(true)
		DeferCleanup(func() {
			platform.EventuallyKubectlDelete("promise", promiseExpressionsPromiseName)
			setPromiseV1Served(false)
		})

		applyV1Promise(filepath.Join(promiseExpressionsAssetsPath, "promise.yaml"))
	})

	It("fills the manifests from the Promise's name and availability, then stops changing", func() {
		By("filling the values and becoming Ready")
		Eventually(func(g Gomega) {
			promise := promiseWithSteps(g, promiseExpressionsPromiseName)
			g.Expect(meta.FindStatusCondition(promise.Status.Conditions, "Ready")).
				To(HaveField("Status", metav1.ConditionTrue))
			available := meta.FindStatusCondition(promise.Status.Conditions, "Available")
			g.Expect(available).To(HaveField("Status", metav1.ConditionTrue))
			g.Expect(promiseExpressionsWorkContent(g)).To(SatisfyAll(
				ContainSubstring("name: "+promiseExpressionsPromiseName+"-config"),
				ContainSubstring("status: Available"),
				ContainSubstring(available.LastTransitionTime.UTC().Format(time.RFC3339)),
			))
		}).Should(Succeed())

		By("leaving the Promise unchanged once it has settled")
		Eventually(func(g Gomega) {
			settledAt := promiseExpressionsResourceVersion(g)
			g.Consistently(promiseExpressionsResourceVersion, 20*time.Second, 2*time.Second).Should(Equal(settledAt))
		}).Should(Succeed())
	})
})
