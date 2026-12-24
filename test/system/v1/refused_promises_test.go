package system_test

import (
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/test/kubeutils"
)

const (
	refusedAssetsPath  = "assets/refused"
	refusedPromiseName = "v1-refused"
)

var _ = Describe("Applying a v1 Promise whose steps can't work", Serial, Ordered, func() {
	BeforeAll(func() {
		SetDefaultEventuallyTimeout(time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)
		kubeutils.SetTimeoutAndInterval(time.Minute, 2*time.Second)

		setPromiseV1Served(true)
		DeferCleanup(func() {
			platform.EventuallyKubectlDelete("promise", refusedPromiseName)
			setPromiseV1Served(false)
		})
	})

	DescribeTable("is refused, and the message names the problem", func(file string, expectedMessages ...string) {
		// The API server can take a moment to serve v1 after the CRD changes.
		var output string
		Eventually(func() string {
			output = platform.KubectlAllowFail("apply", "-f", filepath.Join(refusedAssetsPath, file))
			return output
		}).Should(ContainSubstring(expectedMessages[0]))

		for _, message := range expectedMessages {
			Expect(output).To(ContainSubstring(message))
		}
		Expect(promiseExists(refusedPromiseName)).To(BeFalse())
	},
		Entry("when a step needs one that doesn't exist", "missing-step.yaml",
			`step "db" needs "network", which is not a step here`),
		Entry("when steps need each other", "loop.yaml",
			"steps need each other in a loop: network -> db -> network"),
		Entry("when an expression reads a field the API doesn't have", "type-error.yaml",
			`step "config"`, `expression "self.spec.color"`, "undefined field 'color'"),
	)
})
