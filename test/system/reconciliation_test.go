package system_test

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/test/kubeutils"
)

var _ = Describe("Reconciliation", func() {
	BeforeEach(func() {
		SetDefaultEventuallyTimeout(4 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)
		kubeutils.SetTimeoutAndInterval(4*time.Minute, 2*time.Second)
	})

	When("a Promise is paused", func() {
		var promiseName = "pausedtest"
		BeforeEach(func() {
			platform.Kubectl("apply", "-f", "assets/reconciliation/pause-promise.yaml")
			Eventually(func() string {
				return platform.Kubectl("get", "promise", promiseName)
			}).Should(ContainSubstring("Available"))
			platform.Kubectl("apply", "-f", "assets/reconciliation/pause-promise-rr-one.yaml")
		})

		AfterEach(func() {
			platform.KubectlAllowFail("label", "promise", promiseName, "kratix.io/paused-")
			platform.EventuallyKubectlDelete(promiseName, "one")
			platform.EventuallyKubectlDelete(promiseName, "two")
			platform.EventuallyKubectlDelete("promise", promiseName)
		})

		It("pauses reconciliation and resumes after label has been removed", func() {
			workflowTimeStampJsonPath := `-o=jsonpath='{.status.conditions[?(@.type=="ConfigureWorkflowCompleted")].lastTransitionTime}'`
			promiseWorkflowTimeStamp := platform.Kubectl("get", "promises", promiseName, workflowTimeStampJsonPath)

			Eventually(func() string {
				return platform.Kubectl("get", promiseName, "one", `-o=jsonpath={.status.conditions[?(@.type=="Ready")].status}`)
			}).Should(Equal("True"))

			podLabels := "kratix.io/promise-name=pausedtest,kratix.io/workflow-type=resource"
			goTemplate := `go-template='{{printf "%d\n" (len  .items)}}'`
			numberOfTriggeredPods := platform.Kubectl("get", "pods", "-l", podLabels, "-o", goTemplate)

			platform.Kubectl("label", "promise", promiseName, "kratix.io/paused=true")

			By("accepting create/update requests while paused")
			Eventually(func() string {
				return platform.Kubectl("describe", "promises", promiseName)
			}).Should(ContainSubstring("PausedReconciliation"))

			platform.Kubectl("apply", "-f", "assets/reconciliation/pause-promise-rr-one-updated.yaml")
			platform.Kubectl("apply", "-f", "assets/reconciliation/pause-promise-rr-two.yaml")

			Eventually(func() string {
				return platform.Kubectl("get", promiseName, "two", `-o=jsonpath={.status.conditions[?(@.type=="Reconciling")].reason}`)
			}).Should(Equal("Paused"))
			Eventually(func() string {
				return platform.Kubectl("get", promiseName, "one", `-o=jsonpath={.status.conditions[?(@.type=="Reconciling")].reason}`)
			}).Should(Equal("Paused"))

			By("not running any workflow while paused")
			// Reconciliation is event-driven and the global re-reconcile
			// interval is hours, so 30s is long enough to catch a
			// wrongly-triggered workflow.
			Consistently(func() string {
				return platform.Kubectl("get", "pods", "-l", podLabels, "-o", goTemplate)
			}, 30*time.Second).Should(Equal(numberOfTriggeredPods))

			By("rerunning promise workflows after unpaused")
			platform.Kubectl("label", "promise", promiseName, "kratix.io/paused-")

			Eventually(func() string {
				return platform.Kubectl("get", "promises", promiseName, workflowTimeStampJsonPath)
			}).ShouldNot(Equal(promiseWorkflowTimeStamp))

			By("resuming reconciliation for resource requests after unpaused")
			Eventually(func() string {
				return platform.Kubectl("get", "pods", "-l", podLabels, "-o", goTemplate)
			}, 90*time.Second, time.Second).Should(ContainSubstring("3"))

			Eventually(func() string {
				return platform.Kubectl("get", promiseName, "one", `-o=jsonpath={.status.conditions[?(@.type=="Ready")].status}`)
			}).Should(Equal("True"))
			Eventually(func() string {
				return platform.Kubectl("get", promiseName, "two", `-o=jsonpath={.status.conditions[?(@.type=="Ready")].status}`)
			}).Should(Equal("True"))
		})
	})

	When("a Resource Request is paused", func() {
		var (
			promiseName         = "pausedtest-rr"
			resourceRequestName = "one"
			kindName            = "pausedtestrr"
		)

		BeforeEach(func() {
			platform.Kubectl("apply", "-f", "assets/reconciliation/pause-request-promise.yaml")
			Eventually(func() string {
				return platform.Kubectl("get", "promise", promiseName)
			}).Should(ContainSubstring("Available"))
			platform.Kubectl("apply", "-f", "assets/reconciliation/pause-request-promise-rr.yaml")
		})

		It("does not do reconciliation for paused resource request", func() {
			platform.Kubectl("label", kindName, resourceRequestName, "kratix.io/paused=true")
			platform.Kubectl("apply", "-f", "assets/reconciliation/pause-request-promise-rr-update.yaml")
			platform.Kubectl("apply", "-f", "assets/reconciliation/pause-request-promise-update.yaml")

			By("not running any workflow while paused")
			Consistently(func() string {
				return platform.Kubectl("get", kindName, resourceRequestName, `-o=jsonpath={.status.conditions[?(@.type=="Reconciling")].reason}`)
			}, 10*time.Second).Should(Equal("Paused"))

			platform.Kubectl("label", kindName, resourceRequestName, "kratix.io/paused-")

			By("resuming reconciliation for resource request after unpaused")
			Eventually(func() string {
				return platform.Kubectl("get", kindName, resourceRequestName, `-o=jsonpath={.status.conditions[?(@.type=="Ready")].status}`)
			}).Should(Equal("True"))

			Eventually(func() string {
				return worker.KubectlAllowFail("get", "configmap", "one-after", "-n", "pausedtestrr", "-o=jsonpath='{.data.key1}'")
			}).Should(ContainSubstring("config1"))
		})

		AfterEach(func() {
			platform.KubectlAllowFail("label", kindName, resourceRequestName, "kratix.io/paused-")
			platform.EventuallyKubectlDelete(kindName, resourceRequestName)
			platform.EventuallyKubectlDelete("promise", promiseName)
		})

	})

	When("a Promise declares dependencies", func() {
		var promiseName = "depstest"

		workResourceVersion := func() string {
			return platform.Kubectl("get", "work",
				"-n", "kratix-platform-system",
				"-l", "kratix.io/promise-name="+promiseName+",kratix.io/work-type=static-dependency",
				"-o=jsonpath={.items[0].metadata.resourceVersion}")
		}

		// Work status changes also bump resourceVersion, so wait until the Work is written.
		expectWorkReady := func() {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				fields := strings.Fields(platform.Kubectl("get", "work",
					"-n", "kratix-platform-system",
					"-l", "kratix.io/promise-name="+promiseName+",kratix.io/work-type=static-dependency",
					`-o=jsonpath={.items[0].metadata.generation} {.items[0].status.conditions[?(@.type=="Ready")].observedGeneration} {.items[0].status.conditions[?(@.type=="Ready")].status}`))
				g.Expect(fields).To(HaveLen(3))
				g.Expect(fields[1]).To(Equal(fields[0]), "Ready is not at the current generation")
				g.Expect(fields[2]).To(Equal("True"))
			}).Should(Succeed())
		}

		BeforeEach(func() {
			platform.Kubectl("apply", "-f", "assets/reconciliation/deps-promise.yaml")
			Eventually(func() string {
				return platform.Kubectl("get", "promise", promiseName)
			}).Should(ContainSubstring("Available"))
			Eventually(workResourceVersion).ShouldNot(BeEmpty())
			expectWorkReady()
		})

		AfterEach(func() {
			platform.EventuallyKubectlDelete("promise", promiseName)
		})

		It("only updates the dependency Work when the dependencies change", func() {
			By("not updating the Work while the dependencies are unchanged")
			resourceVersion := workResourceVersion()
			Consistently(workResourceVersion, 60*time.Second, 5*time.Second).Should(Equal(resourceVersion))

			By("updating the Work once the dependencies change")
			platform.Kubectl("apply", "-f", "assets/reconciliation/deps-promise-updated.yaml")
			Eventually(workResourceVersion).ShouldNot(Equal(resourceVersion))

			By("leaving the Work untouched once the Work is updated")
			expectWorkReady()
			resourceVersion = workResourceVersion()
			Consistently(workResourceVersion, 60*time.Second, 5*time.Second).Should(Equal(resourceVersion))
		})
	})
})
