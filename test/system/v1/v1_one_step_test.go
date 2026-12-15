package system_test

import (
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/test/kubeutils"
)

const (
	oneStepAssetsPath  = "assets/one-step"
	oneStepPromiseName = "v1-one-step"
	oneStepRequestKind = "onesteps"
	oneStepRequestName = "one-step-req"
	oneStepStepID      = "deploy"
)

func oneStepJobNames() []string {
	GinkgoHelper()
	return strings.Fields(platform.Kubectl("get", "jobs", "--namespace=default",
		"--selector=kratix.io/promise-name="+oneStepPromiseName+
			",kratix.io/resource-name="+oneStepRequestName+
			",kratix.io/step="+oneStepStepID,
		"-o=jsonpath={.items[*].metadata.name}"))
}

func oneStepWorkNames() []string {
	GinkgoHelper()
	return strings.Fields(platform.Kubectl("get", "works", "--namespace=default",
		"--selector=kratix.io/promise-name="+oneStepPromiseName+",kratix.io/resource-name="+oneStepRequestName,
		"-o=jsonpath={.items[*].metadata.name}"))
}

var _ = Describe("A request for a v1 Promise with one step", Label("config-mutating"), Serial, Ordered, func() {
	BeforeAll(func() {
		SetDefaultEventuallyTimeout(3 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)
		kubeutils.SetTimeoutAndInterval(3*time.Minute, 2*time.Second)

		setPromiseV1Served(true)
		DeferCleanup(func() {
			platform.EventuallyKubectlDelete(oneStepRequestKind, oneStepRequestName, "--namespace=default")
			platform.EventuallyKubectlDelete("promise", oneStepPromiseName)
			setPromiseV1Served(false)
		})

		// The API server can take a moment to serve v1 after the CRD changes.
		platform.EventuallyKubectl("apply", "-f", filepath.Join(oneStepAssetsPath, "promise.yaml"))
		Eventually(func() string {
			return platform.Kubectl("get", "promises.v1alpha1.platform.kratix.io", oneStepPromiseName,
				"-o=jsonpath={.status.status}")
		}).Should(Equal("Available"))

		platform.EventuallyKubectl("apply", "-f", filepath.Join(oneStepAssetsPath, "request.yaml"))
	})

	// Ready and status.kratix.steps are checked once the request reports its step status.
	It("runs the step as a Job named after the request and the step", func() {
		Eventually(oneStepJobNames).Should(ConsistOf(HavePrefix(oneStepRequestName + "-" + oneStepStepID + "-")))

		Eventually(func() string {
			return platform.Kubectl("get", "job", oneStepJobNames()[0], "--namespace=default",
				"-o=jsonpath={.status.succeeded}")
		}).Should(Equal("1"))
	})

	It("creates the request's Work", func() {
		Eventually(oneStepWorkNames).ShouldNot(BeEmpty())
	})

	It("removes the step's Job and the Works when the request is deleted", func() {
		platform.EventuallyKubectlDelete(oneStepRequestKind, oneStepRequestName, "--namespace=default")

		Eventually(oneStepJobNames).Should(BeEmpty())
		Eventually(oneStepWorkNames).Should(BeEmpty())
	})
})
