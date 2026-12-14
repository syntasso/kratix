package system_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/test/kubeutils"
)

var _ = Describe("Promise Revisions", func() {

	const assetsPath = "assets/promise-revision"

	promiseName := "upgrade"
	rrOneName := "upgrade-rr-one"
	rrTwoName := "upgrade-rr-two"

	BeforeEach(func() {
		SetDefaultEventuallyTimeout(4 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)
		kubeutils.SetTimeoutAndInterval(4*time.Minute, 2*time.Second)
	})

	AfterEach(func() {
		platform.EventuallyKubectlDelete("upgrades", rrOneName)
		platform.EventuallyKubectlDelete("upgrades", rrTwoName)
		platform.EventuallyKubectlDelete("promise", promiseName)
	})

	It("is used to manage the lifecycle of resources", func() {
		initialPromiseVersion := "v0.1.0-BETA"
		updatedPromiseVersion := "v0.2.0-NEXTVERSION"

		rrOneBeforeUpgradeCMName := "before-upgrade-banana"
		rrOneAfterUpgradeCMName := "after-upgrade-banana"
		rrTwoBeforeUpgradeCMName := "before-upgrade-apple"
		rrTwoAfterUpgradeCMName := "after-upgrade-apple"

		By("creating a promise revision on promise installation time", func() {
			platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "promise.yaml"))
			Eventually(func() string {
				return platform.Kubectl("get", "promise", promiseName)
			}).Should(SatisfyAll(
				ContainSubstring("Available"),
				ContainSubstring(initialPromiseVersion)))

			Eventually(func() string {
				return platform.KubectlAllowFail("get", "promiserevisions",
					"-l", fmt.Sprintf("%s=%s,%s=%s",
						platformv1alpha1.PromiseNameLabel, promiseName,
						platformv1alpha1.LatestRevisionLabel, platformv1alpha1.MetadataBoolTrue),
				)
			}).Should(SatisfyAll(
				ContainSubstring("NAME"), ContainSubstring(promiseName),
				ContainSubstring("PROMISE"), ContainSubstring(promiseName),
				ContainSubstring("VERSION"), ContainSubstring(initialPromiseVersion),
				ContainSubstring("LATEST"), ContainSubstring("true"),
			))
		})

		By("creating two resources", func() {
			platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "resource-request.yaml"))
			Eventually(func() string {
				return platform.Kubectl("get", "upgrades", rrOneName, `-o=jsonpath={.status.conditions[?(@.type=="Ready")].status}`)
			}).Should(Equal("True"))

			platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "resource-request-2.yaml"))
			Eventually(func() string {
				return platform.Kubectl("get", "upgrades", rrTwoName, `-o=jsonpath={.status.conditions[?(@.type=="Ready")].status}`)
			}).Should(Equal("True"))
		})

		By("creating a resource binding when making a request", func() {
			for _, resourceName := range []string{rrOneName, rrTwoName} {
				Eventually(func(g Gomega) {
					name := getBindingName(promiseName, resourceName)
					g.Expect(platform.Kubectl("get", "--namespace=default",
						name, "-o=jsonpath='{.spec.version}'")).To(ContainSubstring("latest"))
					g.Expect(platform.Kubectl("get", "--namespace=default",
						name, "-o=jsonpath='{.status.lastAppliedVersion}'")).To(ContainSubstring(initialPromiseVersion))
				}).Should(Succeed())
			}
		})

		By("propagating resource request labels to the resource binding", func() {
			Eventually(func(g Gomega) {
				g.Expect(getBindingLabels(promiseName, rrOneName)).To(Equal(map[string]string{
					"environment":             "staging",
					"kratix.io/promise-name":  promiseName,
					"kratix.io/resource-name": rrOneName,
				}))
				// rrTwo has no custom labels, so only the binding-specific labels should be present
				g.Expect(getBindingLabels(promiseName, rrTwoName)).To(Equal(map[string]string{
					"kratix.io/promise-name":  promiseName,
					"kratix.io/resource-name": rrTwoName,
				}))
			}).Should(Succeed())
		})

		By("updating a label on the resource request updates the resource binding", func() {
			platform.Kubectl("label", "--overwrite", "upgrades", rrOneName, "environment=production")
			Eventually(func(g Gomega) {
				g.Expect(getBindingLabels(promiseName, rrOneName)).To(Equal(map[string]string{
					"environment":             "production",
					"kratix.io/promise-name":  promiseName,
					"kratix.io/resource-name": rrOneName,
				}))
			}).Should(Succeed())
		})

		By("removing a label from the resource request removes it from the resource binding", func() {
			platform.Kubectl("label", "upgrades", rrOneName, "environment-")
			Eventually(func(g Gomega) {
				g.Expect(getBindingLabels(promiseName, rrOneName)).To(Equal(map[string]string{
					"kratix.io/promise-name":  promiseName,
					"kratix.io/resource-name": rrOneName,
				}))
			}).Should(Succeed())
		})

		By("pinning resource two to the current version", func() {
			bindingName := getBindingName(promiseName, rrTwoName)

			patch := []map[string]any{
				{
					"op":    "replace",
					"path":  "/spec/version",
					"value": initialPromiseVersion,
				},
			}

			b, marshalErr := json.Marshal(patch)
			Expect(marshalErr).NotTo(HaveOccurred())
			platform.Kubectl("patch", bindingName, "--type=json", "-p", string(b))
			Eventually(func() string {
				return platform.Kubectl("get", "upgrades", rrOneName, "-ojsonpath='{.status.promiseVersion}'")
			}).Should(ContainSubstring(initialPromiseVersion))
		})

		By("verifying the generated config maps", func() {
			Eventually(func() string {
				return worker.Kubectl("get", "configmap")
			}).Should(
				SatisfyAll(
					ContainSubstring(rrOneBeforeUpgradeCMName),
					ContainSubstring(rrTwoBeforeUpgradeCMName),
				),
			)
		})

		By("creating a new promise revision when a new promise version is installed", func() {
			platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "promise-new-version.yaml"))
			Eventually(func() string {
				return platform.Kubectl("get", "promise", promiseName)
			}).Should(SatisfyAll(
				ContainSubstring("Available"),
				ContainSubstring(updatedPromiseVersion)))
		})

		By("moving the latest revision label to the new promise version", func() {
			Eventually(func() string {
				return platform.Kubectl("get", "promiserevisions",
					"-l", fmt.Sprintf("%s=%s,%s!=%s", platformv1alpha1.PromiseNameLabel,
						promiseName, platformv1alpha1.LatestRevisionLabel, platformv1alpha1.MetadataBoolTrue),
				)
			}).Should(SatisfyAll(
				ContainSubstring(initialPromiseVersion),
				Not(ContainSubstring(updatedPromiseVersion)),
			))

			Eventually(func() string {
				return platform.Kubectl("get", "promiserevisions",
					"-l", fmt.Sprintf("%s=%s,%s=%s", platformv1alpha1.PromiseNameLabel,
						promiseName, platformv1alpha1.LatestRevisionLabel, platformv1alpha1.MetadataBoolTrue),
				)
			}).Should(SatisfyAll(
				ContainSubstring(updatedPromiseVersion),
				Not(ContainSubstring(initialPromiseVersion)),
			))
		})

		By("updating the resource request pinned to latest", func() {
			Eventually(func() string {
				return platform.Kubectl("get", "upgrades", rrOneName, "-ojsonpath='{.status.promiseVersion}'")
			}, time.Second*30).Should(ContainSubstring(updatedPromiseVersion))

			Eventually(func() string {
				return worker.Kubectl("get", "configmap")
			}).Should(ContainSubstring(rrOneAfterUpgradeCMName))

			Eventually(func(g Gomega) {
				name := getBindingName(promiseName, rrOneName)
				g.Expect(platform.Kubectl("get", "--namespace=default", name, "-o=jsonpath='{.status.lastAppliedVersion}'")).To(ContainSubstring(updatedPromiseVersion))
			}).Should(Succeed())
		})

		By("letting the previous pipeline's Job finish when the upgrade renamed the pipeline", func() {
			Eventually(func(g Gomega) {
				g.Expect(configureJobSucceeded(promiseName, rrOneName)).To(SatisfyAll(
					Not(BeEmpty()),
					HaveEach(HaveSuffix("=1")),
				))
			}).Should(Succeed())
		})

		By("not updating the resource request pinned to a specific version", func() {
			Consistently(func() string {
				return platform.Kubectl("get", "upgrades", rrTwoName, "-ojsonpath='{.status.promiseVersion}'")
			}, time.Second*5).Should(ContainSubstring(initialPromiseVersion))

			Consistently(func() string {
				return worker.Kubectl("get", "configmap")
			}, time.Second*5).Should(ContainSubstring(rrTwoBeforeUpgradeCMName))

			Eventually(func(g Gomega) {
				name := getBindingName(promiseName, rrTwoName)
				g.Expect(platform.Kubectl("get", "--namespace=default", name, "-o=jsonpath='{.status.lastAppliedVersion}'")).To(ContainSubstring(initialPromiseVersion))
			}).Should(Succeed())
		})

		By("running each version's pipelines with that version's own RBAC", func() {
			var rrOneSA, rrTwoSA string
			Eventually(func(g Gomega) {
				var version string
				version, rrOneSA = latestConfigurePipelineJob(promiseName, rrOneName)
				g.Expect(version).To(Equal(updatedPromiseVersion))
				version, rrTwoSA = latestConfigurePipelineJob(promiseName, rrTwoName)
				g.Expect(version).To(Equal(initialPromiseVersion))
			}).Should(Succeed())
			Expect(rrOneSA).NotTo(Equal(rrTwoSA))

			Expect(canServiceAccountGet(rrTwoSA, "configmaps")).To(BeTrue())
			Expect(canServiceAccountGet(rrTwoSA, "secrets")).To(BeFalse())
			Expect(canServiceAccountGet(rrOneSA, "secrets")).To(BeTrue())
			Expect(canServiceAccountGet(rrOneSA, "configmaps")).To(BeFalse())
		})

		initialRevisionName := func() string {
			return strings.TrimSpace(platform.Kubectl("get", "promiserevisions",
				"-l", fmt.Sprintf("%s=%s", platformv1alpha1.PromiseNameLabel, promiseName),
				fmt.Sprintf(`-o=jsonpath={.items[?(@.spec.version=="%s")].metadata.name}`, initialPromiseVersion)))
		}

		initialVersionRBAC := fmt.Sprintf("%s=%s,%s=%s",
			platformv1alpha1.PromiseNameLabel, promiseName, platformv1alpha1.PromiseVersionLabel, initialPromiseVersion)
		getInitialVersionRBAC := func() string {
			return strings.TrimSpace(platform.Kubectl("get", "serviceaccounts,roles,rolebindings", "--namespace=default", "-l", initialVersionRBAC, "-o=name"))
		}

		By("keeping a resource pinned to a version when that version's revision is deleted", func() {
			revisionName := initialRevisionName()
			Expect(revisionName).NotTo(BeEmpty())

			Expect(platform.Kubectl("delete", "promiserevision", revisionName, "--wait=false")).To(
				ContainSubstring("is still used by"))

			Consistently(func() string {
				return platform.Kubectl("get", "upgrades", rrTwoName, "-o=jsonpath={.metadata.deletionTimestamp}")
			}, 10*time.Second).Should(BeEmpty())
			Expect(platform.Kubectl("get", "--namespace=default", getBindingName(promiseName, rrTwoName))).NotTo(BeEmpty())
			Expect(platform.Kubectl("get", "promiserevision", revisionName, "-o=jsonpath={.metadata.deletionTimestamp}")).NotTo(BeEmpty())
			Expect(getInitialVersionRBAC()).NotTo(BeEmpty())
		})

		By("updating the resource binding to the new promise version", func() {
			bindingName := getBindingName(promiseName, rrTwoName)

			patch := []map[string]any{
				{
					"op":    "replace",
					"path":  "/spec/version",
					"value": updatedPromiseVersion,
				},
			}

			b, marshalErr := json.Marshal(patch)
			Expect(marshalErr).NotTo(HaveOccurred())
			platform.Kubectl("patch", bindingName, "--type=json", "-p", string(b))
			Eventually(func() string {
				return platform.Kubectl("get", "upgrades", rrTwoName, "-ojsonpath='{.status.promiseVersion}'")
			}).Should(ContainSubstring(updatedPromiseVersion))
		})

		By("upgrading the resource to the new promise version", func() {
			Eventually(func() string {
				return worker.Kubectl("get", "configmap")
			}).Should(SatisfyAll(
				ContainSubstring(rrTwoAfterUpgradeCMName),
				Not(ContainSubstring(rrTwoBeforeUpgradeCMName))))

			Eventually(func(g Gomega) {
				name := getBindingName(promiseName, rrTwoName)
				g.Expect(platform.Kubectl("get", "--namespace=default", name, "-o=jsonpath='{.status.lastAppliedVersion}'")).To(ContainSubstring(updatedPromiseVersion))
			}).Should(Succeed())
		})

		By("removing the deleted revision and its version's RBAC once no resource uses the version", func() {
			Eventually(initialRevisionName).Should(BeEmpty())
			Eventually(getInitialVersionRBAC).Should(BeEmpty())
			_, rrTwoSA := latestConfigurePipelineJob(promiseName, rrTwoName)
			Expect(canServiceAccountGet(rrTwoSA, "secrets")).To(BeTrue())
		})
	})
})

// latestConfigurePipelineJob returns the promise version and ServiceAccount of the
// newest configure Job of a resource request in the default namespace.
func latestConfigurePipelineJob(promiseName, resourceName string) (version, serviceAccount string) {
	GinkgoHelper()
	out := platform.Kubectl("get", "jobs", "--namespace=default",
		"-l", fmt.Sprintf("%s=%s,%s=%s,%s=%s",
			platformv1alpha1.PromiseNameLabel, promiseName,
			platformv1alpha1.ResourceNameLabel, resourceName,
			platformv1alpha1.WorkflowActionLabel, platformv1alpha1.WorkflowActionConfigure),
		"--sort-by=.metadata.creationTimestamp",
		`-o=jsonpath={.items[-1:].metadata.labels.kratix\.io/promise-version} {.items[-1:].spec.template.spec.serviceAccountName}`)
	fields := strings.Fields(out)
	if len(fields) != 2 {
		return "", ""
	}
	return fields[0], fields[1]
}

// configureJobSucceeded lists "<job>=<succeeded>" per configure Job; succeeded is empty until a Job completes.
func configureJobSucceeded(promiseName, resourceName string) []string {
	GinkgoHelper()
	out := platform.Kubectl("get", "jobs", "--namespace=default",
		"-l", fmt.Sprintf("%s=%s,%s=%s,%s=%s",
			platformv1alpha1.PromiseNameLabel, promiseName,
			platformv1alpha1.ResourceNameLabel, resourceName,
			platformv1alpha1.WorkflowActionLabel, platformv1alpha1.WorkflowActionConfigure),
		`-o=jsonpath={range .items[*]}{.metadata.name}={.status.succeeded}{"\n"}{end}`)
	return strings.Fields(out)
}

func canServiceAccountGet(serviceAccount, resource string) bool {
	GinkgoHelper()
	out := platform.KubectlAllowFail("auth", "can-i", "get", resource, "--namespace=default",
		"--as=system:serviceaccount:default:"+serviceAccount)
	return strings.TrimSpace(out) == "yes"
}

// The upgrade-failure and binding-management behaviours run as their own spec
// (with their own setup) so they can execute on a different ginkgo proc than
// the lifecycle spec above.
var _ = Describe("Promise Revisions upgrade failures and bindings", func() {

	const assetsPath = "assets/promise-revision"

	promiseName := "upgradefail"
	rrOneName := "upgradefail-rr-one"
	rrTwoName := "upgradefail-rr-two"
	rrThreeName := "upgradefail-rr-three"

	initialPromiseVersion := "v0.1.0-BETA"
	updatedPromiseVersion := "v0.2.0-NEXTVERSION"

	BeforeEach(func() {
		SetDefaultEventuallyTimeout(4 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)
		kubeutils.SetTimeoutAndInterval(4*time.Minute, 2*time.Second)

		// Recreate the state the lifecycle spec ends up in before its failing-
		// version phases: v0.1.0 then v0.2.0 installed (both revisions must
		// exist), rrOne bound to latest, rrTwo pinned to v0.2.0.
		platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "promise-fail.yaml"))
		Eventually(func() string {
			return platform.Kubectl("get", "promise", promiseName)
		}).Should(SatisfyAll(ContainSubstring("Available"), ContainSubstring(initialPromiseVersion)))

		platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "promise-new-version-fail.yaml"))
		Eventually(func() string {
			return platform.Kubectl("get", "promise", promiseName)
		}).Should(SatisfyAll(ContainSubstring("Available"), ContainSubstring(updatedPromiseVersion)))

		platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "resource-request-fail.yaml"))
		platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "resource-request-2-fail.yaml"))
		for _, rr := range []string{rrOneName, rrTwoName} {
			Eventually(func() string {
				return platform.Kubectl("get", "upgradefails", rr, "-ojsonpath='{.status.promiseVersion}'")
			}).Should(ContainSubstring(updatedPromiseVersion))
		}

		// Pin rrTwo to the current version so binding-restore assertions can
		// distinguish it from rrOne's "latest".
		pinPatch := fmt.Sprintf(`[{"op":"replace","path":"/spec/version","value":"%s"}]`, updatedPromiseVersion)
		platform.Kubectl("patch", getBindingName(promiseName, rrTwoName), "--type=json", "-p", pinPatch)
	})

	AfterEach(func() {
		platform.EventuallyKubectlDelete("upgradefails", rrTwoName)
		platform.EventuallyKubectlDelete("upgradefails", rrThreeName)
		platform.EventuallyKubectlDelete("promise", promiseName)
	})

	It("reports failed upgrades and manages resource bindings", func() {
		failingPromiseVersion := "v0.3.0-FAILING"

		By("setting UpgradeSucceeded to False when an upgrade pipeline fails", func() {
			// rrOne is pinned to "latest"; applying a failing promise version triggers
			// an upgrade attempt which will fail, setting UpgradeSucceeded=False on its binding.
			platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "promise-failing-version-fail.yaml"))

			upgradeSucceededCondition := `.status.conditions[?(@.type=="UpgradeSucceeded")]`
			Eventually(func(g Gomega) {
				name := getBindingName(promiseName, rrOneName)
				g.Expect(
					platform.Kubectl("get", "--namespace=default", name,
						fmt.Sprintf(`-o=jsonpath='{%s.status}'`, upgradeSucceededCondition)),
				).To(ContainSubstring("False"))
				// lastAppliedVersion must remain at the last successfully applied version
				g.Expect(
					platform.Kubectl("get", "--namespace=default", name, "-o=jsonpath='{.status.lastAppliedVersion}'"),
				).To(ContainSubstring(updatedPromiseVersion))
				// failedVersion must record the version that was being attempted when the failure occurred
				g.Expect(
					platform.Kubectl("get", "--namespace=default", name, "-o=jsonpath='{.status.failedVersion}'"),
				).To(ContainSubstring(failingPromiseVersion))
			}).Should(Succeed())
		})

		name := getBindingName(promiseName, rrOneName)
		upgradeSucceededCondition := `.status.conditions[?(@.type=="UpgradeSucceeded")]`
		By("not re-triggering the upgrade when the binding version has not changed (oscillation check)", func() {
			Consistently(func() string {
				return platform.Kubectl("get", "--namespace=default", name,
					fmt.Sprintf(`-o=jsonpath='{%s.status}'`, upgradeSucceededCondition))
			}, 3*time.Second, 300*time.Millisecond).Should(ContainSubstring("False"))
		})

		By("retrying when labelled for manual reconciliation", func() {
			jobsBeforeRetry := jobNamesForResourcePipeline(promiseName, "resource-configure")
			platform.Kubectl("label", "--overwrite", "--namespace=default", name, "kratix.io/manual-reconciliation=true")
			Eventually(func(g Gomega) {
				g.Expect(
					platform.Kubectl("get", "--namespace=default", name,
						`-o=jsonpath='{.metadata.labels.kratix\.io/manual-reconciliation}'`),
				).To(Equal(`''`))
			}).Should(Succeed())
			// A job count is unreliable here: this upgrade fails, and a failed run
			// prunes to numberOfJobsToKeep, so the count springs back instead of
			// growing. A retry is only reliably visible as a new job name.
			Eventually(func(g Gomega) {
				g.Expect(newJobNames(jobsBeforeRetry, jobNamesForResourcePipeline(promiseName, "resource-configure"))).
					NotTo(BeEmpty())
			}).Should(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(
					platform.Kubectl("get", "--namespace=default", name,
						fmt.Sprintf(`-o=jsonpath='{%s.status}'`, upgradeSucceededCondition)),
				).To(ContainSubstring("False"))
				g.Expect(
					platform.Kubectl("get", "--namespace=default", name, "-o=jsonpath='{.status.failedVersion}'"),
				).To(ContainSubstring(failingPromiseVersion))
			}).Should(Succeed())
		})

		By("recovering when a new (working) promise version is applied after the failure", func() {
			// Re-apply the working promise version to move "latest" past the failing one.
			platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "promise-new-version-fail.yaml"))

			Eventually(func(g Gomega) {
				name := getBindingName(promiseName, rrOneName)
				upgradeSucceededCondition := `.status.conditions[?(@.type=="UpgradeSucceeded")]`
				g.Expect(
					platform.Kubectl("get", "--namespace=default", name,
						fmt.Sprintf(`-o=jsonpath='{%s.status}'`, upgradeSucceededCondition)),
				).To(ContainSubstring("True"))
				// lastAppliedVersion must advance to the restored working version
				g.Expect(
					platform.Kubectl("get", "--namespace=default", name, "-o=jsonpath='{.status.lastAppliedVersion}'"),
				).To(ContainSubstring(updatedPromiseVersion))
				// failedVersion must be cleared after a successful upgrade
				g.Expect(
					platform.Kubectl("get", "--namespace=default", name, "-o=jsonpath='{.status.failedVersion}'"),
				).To(Equal(`''`))
			}).Should(Succeed())
		})

		By("restoring the bindings correctly when they are deleted", func() {
			// Scoped to this promise: --all would delete concurrently-running
			// specs' bindings too.
			platform.EventuallyKubectlDelete("resourcebindings", "-l", fmt.Sprintf("kratix.io/promise-name=%s", promiseName))

			Eventually(func(g Gomega) {
				resourceOneBindingName := getBindingName(promiseName, rrOneName)
				resourceTwoBindingName := getBindingName(promiseName, rrTwoName)

				g.Expect(platform.Kubectl("get", "--namespace=default", resourceOneBindingName, "-o=jsonpath='{.spec.version}'")).To(ContainSubstring("latest"))
				g.Expect(platform.Kubectl("get", "--namespace=default", resourceTwoBindingName, "-o=jsonpath='{.spec.version}'")).To(ContainSubstring(updatedPromiseVersion))
			}).Should(Succeed())
		})

		By("cleaning up the right resource binding when a request is deleted", func() {
			platform.EventuallyKubectlDelete("upgradefails", rrOneName)

			bindingLabels := strings.Join([]string{
				fmt.Sprintf("kratix.io/promise-name=%s", promiseName),
			}, ",")

			Eventually(func() string {
				return platform.Kubectl("get", "--namespace=default",
					"resourcebindings", "-l", bindingLabels)
			}).Should(SatisfyAll(
				ContainSubstring(fmt.Sprintf("%s-%s", rrTwoName, promiseName)),
				Not(ContainSubstring(rrOneName)),
			))
		})

		// A binding raised ahead of the request pins it to a version other than latest
		By("adopting a resource binding created before the request", func() {
			preCreatedBindingName := "pre-created-binding-for-rr-three"

			platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "resource-binding-3-fail.yaml"))
			platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "resource-request-3-fail.yaml"))

			Eventually(func() string {
				return platform.Kubectl("get", "upgradefails", rrThreeName, `-o=jsonpath={.status.conditions[?(@.type=="Ready")].status}`)
			}).Should(Equal("True"))

			Eventually(func(g Gomega) {
				g.Expect(platform.Kubectl("get", "upgradefails", rrThreeName,
					"-o=jsonpath='{.status.promiseVersion}'")).To(ContainSubstring(initialPromiseVersion))

				bindings := strings.TrimSpace(platform.Kubectl("get", "--namespace=default", "resourcebindings",
					"-l", fmt.Sprintf("kratix.io/promise-name=%s,kratix.io/resource-name=%s", promiseName, rrThreeName),
					"-o=name"))
				g.Expect(strings.Split(bindings, "\n")).To(ConsistOf(
					"resourcebinding.platform.kratix.io/" + preCreatedBindingName))
			}).Should(Succeed())
		})
	})
})

func getBindingName(promiseName, resourceName string) string {
	resourceBindingLabels := strings.Join([]string{
		fmt.Sprintf("kratix.io/resource-name=%s", resourceName),
		fmt.Sprintf("kratix.io/promise-name=%s", promiseName),
	}, ",")
	return strings.TrimSpace(
		platform.Kubectl("get", "--namespace=default", "resourcebindings", "-l", resourceBindingLabels, "-o=name"),
	)
}

func getBindingLabels(promiseName, resourceName string) map[string]string {
	GinkgoHelper()
	name := getBindingName(promiseName, resourceName)
	output := platform.Kubectl("get", "--namespace=default", name, "-o=json")
	var obj struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	Expect(json.Unmarshal([]byte(output), &obj)).To(Succeed())
	return obj.Metadata.Labels
}

var _ = Describe("Promise Revisions with different destination selectors", func() {
	const (
		assetsPath  = "assets/promise-revision-scheduling"
		promiseName = "revisionscheduling"
		rrV1Name    = "revision-scheduling-v1"
		rrV2Name    = "revision-scheduling-v2"
	)

	BeforeEach(func() {
		SetDefaultEventuallyTimeout(4 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)
		kubeutils.SetTimeoutAndInterval(4*time.Minute, 2*time.Second)
	})

	AfterEach(func() {
		platform.EventuallyKubectlDelete("revisionschedulings", rrV1Name)
		platform.EventuallyKubectlDelete("revisionschedulings", rrV2Name)
		platform.EventuallyKubectlDelete("promise", promiseName)
		platform.EventuallyKubectlDelete("destination", "revision-scheduling-a")
		platform.EventuallyKubectlDelete("destination", "revision-scheduling-b")
	})

	It("schedules each request with the destination selectors of its pinned version", func() {
		By("installing both promise versions", func() {
			platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "destinations.yaml"))
			platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "promise-v1.yaml"))
			Eventually(func() string {
				return platform.Kubectl("get", "promise", promiseName)
			}).Should(SatisfyAll(ContainSubstring("Available"), ContainSubstring("v1.0.0")))

			platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "promise-v2.yaml"))
			Eventually(func() string {
				return platform.Kubectl("get", "promise", promiseName)
			}).Should(SatisfyAll(ContainSubstring("Available"), ContainSubstring("v2.0.0")))
		})

		By("requesting a resource pinned to each version", func() {
			platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "resource-requests.yaml"))
			for rrName, version := range map[string]string{rrV1Name: "v1.0.0", rrV2Name: "v2.0.0"} {
				Eventually(func() string {
					return platform.Kubectl("get", "revisionschedulings", rrName, "-o=jsonpath={.status.promiseVersion}")
				}).Should(Equal(version))
			}
		})

		By("giving each version its own destination selectors ConfigMap", func() {
			for version, selector := range map[string]string{"v1.0.0": "revision-scheduling: a", "v2.0.0": "revision-scheduling: b"} {
				Eventually(func() string {
					return platform.Kubectl("get", "configmaps", "--namespace=default",
						"-l", fmt.Sprintf("%s=%s,%s=%s", platformv1alpha1.PromiseNameLabel, promiseName, platformv1alpha1.PromiseVersionLabel, version),
						"-o=jsonpath={.items[*].data.destinationSelectors}")
				}).Should(ContainSubstring(selector))
			}
		})

		By("scheduling each request to the destination its version selects", func() {
			Eventually(func() string {
				return platform.Kubectl("get", "workplacements", "--namespace=default", "-o",
					fmt.Sprintf(`jsonpath={range .items[?(@.spec.promiseName=="%s")]}{.spec.resourceName}={.spec.targetDestinationName}{"\n"}{end}`, promiseName))
			}).Should(SatisfyAll(
				ContainSubstring(rrV1Name+"=revision-scheduling-a"),
				ContainSubstring(rrV2Name+"=revision-scheduling-b"),
				Not(ContainSubstring(rrV1Name+"=revision-scheduling-b")),
				Not(ContainSubstring(rrV2Name+"=revision-scheduling-a")),
			))
		})
	})
})
