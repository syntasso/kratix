package system_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/test/kubeutils"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	manifestsStepAssetsPath  = "assets/manifests-step"
	manifestsStepPromiseName = "v1-manifests-step"
	manifestsStepRequestKind = "manifestssteps"
	manifestsStepRequestName = "manifests-step-req"
	manifestsStepStepID      = "config"
)

var _ = Describe("A request for a v1 Promise with a manifests step", Serial, func() {
	BeforeEach(func() {
		SetDefaultEventuallyTimeout(3 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)
		kubeutils.SetTimeoutAndInterval(3*time.Minute, 2*time.Second)

		setPromiseV1Served(true)
		DeferCleanup(func() {
			platform.EventuallyKubectlDelete(manifestsStepRequestKind, manifestsStepRequestName, "--namespace=default")
			platform.EventuallyKubectlDelete("promise", manifestsStepPromiseName)
			setPromiseV1Served(false)
		})

		applyV1Promise(filepath.Join(manifestsStepAssetsPath, "promise.yaml"))
		Eventually(func() string {
			return platform.Kubectl("get", "promises.v1alpha1.platform.kratix.io", manifestsStepPromiseName,
				"-o=jsonpath={.status.status}")
		}).Should(Equal("Available"))

		platform.EventuallyKubectl("apply", "-f", filepath.Join(manifestsStepAssetsPath, "request.yaml"))
	})

	It("writes the manifests step as a Work, updates it in place, and removes it when the step or the request goes", func() {
		By("writing the manifests step as one Work, scheduled to a Destination")
		Eventually(manifestsStepWorkNames).Should(MatchRegexp(`^%s-%s-%s-[0-9a-f]{10}$`,
			manifestsStepPromiseName, manifestsStepRequestName, manifestsStepStepID))
		workName := manifestsStepWorkNames()
		Eventually(func() string {
			return platform.Kubectl("get", "workplacements", "--namespace=default",
				"--selector=kratix.io/work="+workName, "-o=jsonpath={.items[*].metadata.name}")
		}).ShouldNot(BeEmpty())
		Eventually(manifestsStepWorkContent).Should(ContainSubstring("blue"))

		By("reporting the manifests step as succeeded with its Work and no Job, and becoming Ready")
		Eventually(func(g Gomega) {
			request := manifestsStepRequest(g)
			g.Expect(request.Status.Kratix.Steps).To(ContainElement(SatisfyAll(
				HaveField("ID", manifestsStepStepID),
				HaveField("Phase", "Succeeded"),
				HaveField("Pipeline", BeNil()),
				HaveField("Manifests.Work", workName),
			)))
			g.Expect(meta.FindStatusCondition(request.Status.Conditions, "Ready")).
				To(HaveField("Status", metav1.ConditionTrue))
		}).Should(Succeed())

		By("updating the same Work when the Promise's manifests change")
		uidBefore := manifestsStepWorkUID()
		applyV1Promise(filepath.Join(manifestsStepAssetsPath, "promise-changed.yaml"))
		Eventually(manifestsStepWorkContent).Should(ContainSubstring("green"))
		Expect(manifestsStepWorkContent(Default)).NotTo(ContainSubstring("blue"))
		Expect(manifestsStepWorkUID()).To(Equal(uidBefore))
		Expect(strings.Fields(manifestsStepWorkNames())).To(ConsistOf(workName))

		By("removing the manifests step's Work when a second Promise change removes the step")
		applyV1Promise(filepath.Join(manifestsStepAssetsPath, "promise-without-manifests-step.yaml"))
		Eventually(manifestsStepWorkNames).Should(BeEmpty())
		Eventually(func(g Gomega) {
			g.Expect(manifestsStepRequest(g).Status.Kratix.Steps).NotTo(ContainElement(HaveField("ID", manifestsStepStepID)))
		}).Should(Succeed())

		By("removing the request's Works when the request is deleted")
		Expect(manifestsStepRequestWorkNames()).NotTo(BeEmpty())
		platform.EventuallyKubectlDelete(manifestsStepRequestKind, manifestsStepRequestName, "--namespace=default")
		Eventually(manifestsStepRequestWorkNames).Should(BeEmpty())
	})
})

func manifestsStepWorkNames() string {
	GinkgoHelper()
	return platform.Kubectl("get", "works", "--namespace=default",
		"--selector=kratix.io/promise-name="+manifestsStepPromiseName+
			",kratix.io/work-type=resource"+
			",kratix.io/pipeline-name="+manifestsStepStepID+
			",kratix.io/resource-name="+manifestsStepRequestName,
		"--ignore-not-found", "-o=jsonpath={.items[*].metadata.name}")
}

func manifestsStepRequestWorkNames() string {
	GinkgoHelper()
	return platform.Kubectl("get", "works", "--namespace=default",
		"--selector=kratix.io/promise-name="+manifestsStepPromiseName+",kratix.io/resource-name="+manifestsStepRequestName,
		"--ignore-not-found", "-o=jsonpath={.items[*].metadata.name}")
}

func manifestsStepWorkContent(g Gomega) string {
	output := platform.KubectlG(g, "get", "work", manifestsStepWorkNames(), "--namespace=default",
		"-o=jsonpath={.spec.workloadGroups[*].workloads[*].content}")
	content, err := compression.DecompressContent([]byte(output))
	g.Expect(err).NotTo(HaveOccurred())
	return string(content)
}

func manifestsStepWorkUID() string {
	GinkgoHelper()
	return platform.Kubectl("get", "work", manifestsStepWorkNames(), "--namespace=default",
		"-o=jsonpath={.metadata.uid}")
}

func manifestsStepRequest(g Gomega) promiseStepsStatus {
	output := platform.KubectlG(g, "get", manifestsStepRequestKind, manifestsStepRequestName,
		"--namespace=default", "-o=json")
	var request promiseStepsStatus
	g.Expect(json.Unmarshal([]byte(output), &request)).To(Succeed())
	return request
}
