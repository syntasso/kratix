package system_test

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/syntasso/kratix/test/kubeutils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("State store deletion policy", Label("destination"), func() {
	BeforeEach(func() {
		SetDefaultEventuallyTimeout(3 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)
		kubeutils.SetTimeoutAndInterval(3*time.Minute, 2*time.Second)
	})

	// The specs read the bucket directly, which is only reachable on KinD.
	if os.Getenv("LRE") == "true" {
		return
	}

	When("the deletion policy is waitForDestinations", func() {
		const (
			assets          = "assets/statestore-deletion-policy/wait-for-destinations.yaml"
			storeName       = "deletion-policy-wait-store"
			cleanupAllName  = "deletion-policy-cleanup-all"
			cleanupNoneName = "deletion-policy-cleanup-none"
			promiseAssets   = "assets/statestore-deletion-policy/promise.yaml"
			promiseName     = "deletion-policy-deps"
		)

		workPlacements := func() string {
			return platform.Kubectl("get", "workplacements", "--all-namespaces",
				"-l", "kratix.io/targetDestinationName="+cleanupAllName)
		}

		BeforeEach(func() {
			platform.Kubectl("apply", "-f", assets)
			platform.Kubectl("apply", "-f", promiseAssets)
		})

		AfterEach(func() {
			platform.EventuallyKubectlDelete("promise", promiseName)
			platform.Kubectl("delete", "-f", assets, "--ignore-not-found", "--wait=false")
			platform.EventuallyKubectlDelete("destination", cleanupAllName)
			platform.EventuallyKubectlDelete("destination", cleanupNoneName)
			platform.EventuallyKubectlDelete("bucketstatestore", storeName)
			bucketRemoveAll(cleanupNoneName)
		})

		It("keeps the state store until its cleanup:all Destinations are deleted", func() {
			WaitReady("bucketstatestore", storeName)
			WaitReady("destination", cleanupAllName)
			WaitReady("destination", cleanupNoneName)

			Eventually(func() string {
				return bucketLs(cleanupAllName, true)
			}).Should(SatisfyAll(
				ContainSubstring("kratix-canary-namespace.yaml"),
				ContainSubstring("kratix-canary-configmap.yaml"),
				ContainSubstring("dependencies/"+promiseName+"/"),
			))
			Expect(workPlacements()).To(ContainSubstring(promiseName))
			Expect(promiseDestinations(promiseName)).To(ConsistOf(cleanupAllName))

			By("waiting for the cleanup:all Destination when the state store is deleted", func() {
				platform.Kubectl("delete", "bucketstatestore", storeName, "--wait=false")

				Eventually(func() string {
					return platform.Kubectl("get", "bucketstatestore", storeName,
						"-o", "jsonpath={.metadata.deletionTimestamp}")
				}).ShouldNot(BeEmpty())

				Eventually(func() string {
					return storeCondition(storeName, "DestinationsDeleted")
				}).Should(Equal("False|WaitingForDestinations|Waiting for Destinations to be deleted: " + cleanupAllName))

				Consistently(func() string {
					return platform.Kubectl("get", "bucketstatestore", storeName, "-o", "name")
				}, "10s", "2s").Should(ContainSubstring(storeName))
			})

			By("removing the state store once the cleanup:all Destination is deleted", func() {
				platform.EventuallyKubectlDelete("destination", cleanupAllName)

				Eventually(workPlacements).Should(ContainSubstring("No resources found"))
				Eventually(func() string {
					return bucketLs(cleanupAllName, true)
				}).Should(BeEmpty())

				Eventually(func() string {
					return platform.Kubectl("get", "bucketstatestore", storeName, "--ignore-not-found")
				}).Should(BeEmpty())
			})
		})
	})

	When("the deletion policy is left as the default", func() {
		const (
			assets          = "assets/statestore-deletion-policy/orphan.yaml"
			storeName       = "deletion-policy-orphan-store"
			destinationName = "deletion-policy-orphan-cleanup-all"
		)

		BeforeEach(func() {
			platform.Kubectl("apply", "-f", assets)
		})

		AfterEach(func() {
			platform.Kubectl("delete", "-f", assets, "--ignore-not-found", "--wait=false")
			// With its state store gone, the Destination cannot remove its files,
			// so its finalizer would hold it forever.
			platform.KubectlAllowFail("patch", "destination", destinationName,
				"--type=merge", "-p", `{"metadata":{"finalizers":null}}`)
			platform.EventuallyKubectlDelete("destination", destinationName)
			bucketRemoveAll(destinationName)
		})

		It("deletes the state store straight away, even with a cleanup:all Destination", func() {
			WaitReady("bucketstatestore", storeName)
			WaitReady("destination", destinationName)

			Expect(platform.Kubectl("get", "bucketstatestore", storeName,
				"-o", "jsonpath={.spec.deletionPolicy}")).To(Equal("orphan"))

			platform.Kubectl("delete", "bucketstatestore", storeName, "--wait=false")

			Eventually(func() string {
				return platform.Kubectl("get", "bucketstatestore", storeName, "--ignore-not-found")
			}, "30s").Should(BeEmpty())

			Expect(platform.Kubectl("get", "destination", destinationName, "-o", "name")).
				To(ContainSubstring(destinationName))
		})
	})
})

// storeCondition returns the status, reason and message of the condition with
// the given type on the BucketStateStore, joined by "|".
func storeCondition(name, conditionType string) string {
	GinkgoHelper()
	return platform.Kubectl("get", "bucketstatestore", name, "-o",
		`jsonpath={.status.conditions[?(@.type=="`+conditionType+`")].status}|{.status.conditions[?(@.type=="`+conditionType+`")].reason}|{.status.conditions[?(@.type=="`+conditionType+`")].message}`)
}

// promiseDestinations returns the Destination of every WorkPlacement made for
// the Promise.
func promiseDestinations(promiseName string) []string {
	GinkgoHelper()
	out := platform.Kubectl("get", "workplacements", "--all-namespaces", "-o",
		`jsonpath={range .items[*]}{.spec.promiseName}={.spec.targetDestinationName}{"\n"}{end}`)
	destinations := []string{}
	for _, line := range strings.Split(out, "\n") {
		if name, found := strings.CutPrefix(line, promiseName+"="); found {
			destinations = append(destinations, name)
		}
	}
	return destinations
}

func bucketRemoveAll(dir string) {
	GinkgoHelper()
	client := bucketClient()
	objects := client.ListObjects(context.Background(), bucketName, minio.ListObjectsOptions{
		Prefix:    dir + "/",
		Recursive: true,
	})
	for err := range client.RemoveObjects(context.Background(), bucketName, objects, minio.RemoveObjectsOptions{}) {
		Expect(err.Err).ToNot(HaveOccurred())
	}
}
