package system_test

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/test/kubeutils"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The dryRun feature flag is set suite-wide in assets/kratix-config.yaml. The specs
// share namespaces, two Destinations and two Promises, so they run in order on one process.
var _ = Describe("DryRun", Ordered, ContinueOnFailure, func() {
	const (
		assetsPath          = "assets/dry-run"
		destinationName     = "dryrun-test"
		liveDestinationName = "dryrun-test-live"
		teamNs              = "dryrun-team"
		liveNs              = "dryrun-live"
		dryNs               = "dryrun-dry"

		defaultPromise = "drydefault"
		defaultPlural  = "drydefaults"
		pipesPromise   = "drypipes"
		pipesPlural    = "drypipes"
	)

	// objects returns "namespace/name" for every object kubectl lists.
	objects := func(g Gomega, args ...string) []string {
		list := &unstructured.UnstructuredList{}
		g.Expect(list.UnmarshalJSON([]byte(platform.KubectlG(g, append(args, "-o=json")...)))).To(Succeed())
		var names []string
		for _, item := range list.Items {
			names = append(names, item.GetNamespace()+"/"+item.GetName())
		}
		return names
	}

	resourceJobs := func(promiseName, requestName string) string {
		return strings.Join([]string{
			"kratix.io/promise-name=" + promiseName,
			"kratix.io/workflow-type=resource",
			"kratix.io/resource-name=" + requestName,
		}, ",")
	}

	// DryRun names are only unique per namespace, so the throwaway request is found
	// by both owner labels.
	ownedBy := func(dryRunName string) string {
		return "kratix.io/dry-run-owner=" + dryRunName + ",kratix.io/dry-run-owner-namespace=" + teamNs
	}

	waitForCompleted := func(dryRunName string) {
		GinkgoHelper()
		Eventually(func() string {
			status := platform.Kubectl("get", "--namespace", teamNs, "dryrun", dryRunName,
				"-o=jsonpath={.status.conditions[?(@.type=='Completed')].status}")
			if status == "False" {
				StopTrying("the DryRun failed: " + platform.Kubectl("get", "--namespace", teamNs, "dryrun", dryRunName,
					"-o=jsonpath={.status.conditions[?(@.type=='Completed')].message}")).Now()
			}
			return status
		}).Should(Equal("True"))
	}

	// dryRunRequest returns the name of the DryRun's throwaway request, after checking
	// it is the only one and lives in namespace.
	dryRunRequest := func(plural, dryRunName, namespace string) string {
		GinkgoHelper()
		requests := objects(Default, "get", plural, "--all-namespaces", "-l", ownedBy(dryRunName))
		Expect(requests).To(HaveLen(1))
		Expect(requests[0]).To(HavePrefix(namespace + "/"))
		return strings.TrimPrefix(requests[0], namespace+"/")
	}

	expectJobsOnlyIn := func(namespace, promiseName, requestName string) {
		GinkgoHelper()
		jobs := objects(Default, "get", "jobs", "--all-namespaces", "-l", resourceJobs(promiseName, requestName))
		Expect(jobs).NotTo(BeEmpty())
		for _, job := range jobs {
			Expect(job).To(HavePrefix(namespace + "/"))
		}
	}

	summaryOf := func(dryRunName string) string {
		GinkgoHelper()
		works := &v1alpha1.WorkList{}
		kubeutils.ParseOutput(platform.Kubectl("get", "works", "--namespace", teamNs, "-o=json", "-l",
			"kratix.io/dry-run-summary=true,kratix.io/dry-run-owner="+dryRunName), works)
		Expect(works.Items).To(HaveLen(1))

		var summary string
		for _, group := range works.Items[0].Spec.WorkloadGroups {
			for _, workload := range group.Workloads {
				content, err := compression.DecompressContent([]byte(workload.Content))
				Expect(err).NotTo(HaveOccurred())
				summary += string(content)
			}
		}
		return summary
	}

	// liveRequestAccess lists the Role and RoleBinding that let the DryRun's pipelines
	// read the live request, when that request is outside the dry-run namespace.
	liveRequestAccess := func(g Gomega, dryRunName string) []string {
		roles := objects(g, "get", "roles", "--namespace", teamNs, "-l", ownedBy(dryRunName))
		bindings := objects(g, "get", "rolebindings", "--namespace", teamNs, "-l", ownedBy(dryRunName))
		return append(roles, bindings...)
	}

	deleteAndExpectCleanedUp := func(promiseName, plural, dryRunName, requestName string) {
		GinkgoHelper()
		platform.Kubectl("delete", "--namespace", teamNs, "dryrun", dryRunName, "--wait=false")

		Eventually(func(g Gomega) {
			g.Expect(objects(g, "get", "dryruns", "--namespace", teamNs,
				"--field-selector", "metadata.name="+dryRunName)).To(BeEmpty())
			g.Expect(objects(g, "get", plural, "--all-namespaces", "-l", ownedBy(dryRunName))).To(BeEmpty())
			g.Expect(objects(g, "get", "resourcebindings", "--all-namespaces",
				"-l", "kratix.io/promise-name="+promiseName+",kratix.io/resource-name="+requestName)).To(BeEmpty())
			g.Expect(objects(g, "get", "works", "--all-namespaces",
				"-l", "kratix.io/dry-run-owner="+dryRunName)).To(BeEmpty())
			g.Expect(objects(g, "get", "works", "--all-namespaces",
				"-l", "kratix.io/promise-name="+promiseName+",kratix.io/resource-name="+requestName)).To(BeEmpty())
			g.Expect(liveRequestAccess(g, dryRunName)).To(BeEmpty())
			g.Expect(objects(g, "get", "jobs", "--all-namespaces",
				"-l", resourceJobs(promiseName, requestName))).To(BeEmpty())
		}).Should(Succeed())
	}

	BeforeAll(func() {
		SetDefaultEventuallyTimeout(4 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)
		kubeutils.SetTimeoutAndInterval(4*time.Minute, 2*time.Second)

		// A Promise is rejected unless its pipeline namespaces exist.
		platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "namespaces.yaml"))
		platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "destination.yaml"))
		platform.EventuallyKubectl("apply", "-f", filepath.Join(assetsPath, "promise-default.yaml"))
		platform.EventuallyKubectl("apply", "-f", filepath.Join(assetsPath, "promise-pipes.yaml"))
		for _, promiseName := range []string{defaultPromise, pipesPromise} {
			Eventually(func() string {
				return platform.Kubectl("get", "promise", promiseName)
			}).Should(ContainSubstring("Available"))
		}
	})

	AfterEach(func() {
		if CurrentSpecReport().State.Is(types.SpecStatePassed) {
			return
		}
		platform.KubectlAllowFail("get", "--namespace", teamNs, "dryruns", "-o=yaml")
		platform.KubectlAllowFail("get", "--all-namespaces", defaultPlural+","+pipesPlural, "-o=yaml")
		for _, promiseName := range []string{defaultPromise, pipesPromise} {
			platform.KubectlAllowFail("get", "--all-namespaces", "resourcebindings", "-l", "kratix.io/promise-name="+promiseName, "-o=yaml")
			platform.KubectlAllowFail("get", "--all-namespaces", "jobs,pods", "-l", "kratix.io/promise-name="+promiseName, "-o=wide")
			platform.KubectlAllowFail("get", "--all-namespaces", "works", "-l", "kratix.io/promise-name="+promiseName,
				"-o=jsonpath={range .items[*]}{.metadata.namespace}/{.metadata.name}{\"\\n\"}{.metadata.labels}{\"\\n\"}{.status}{\"\\n\\n\"}{end}")
		}
		platform.KubectlAllowFail("get", "destination", destinationName, liveDestinationName, "-o=yaml")
		printControllerLogsMentioning(defaultPromise, pipesPromise, destinationName, liveDestinationName)
	})

	AfterAll(func() {
		platform.EventuallyKubectlDelete("--namespace", teamNs, "dryrun", "new-app")
		platform.EventuallyKubectlDelete("--namespace", teamNs, "dryrun", "same-value")
		platform.EventuallyKubectlDelete("-f", filepath.Join(assetsPath, "request.yaml"))
		platform.EventuallyKubectlDelete("promise", defaultPromise)
		platform.EventuallyKubectlDelete("promise", pipesPromise)
		platform.EventuallyKubectlDelete("destination", destinationName)
		platform.EventuallyKubectlDelete("destination", liveDestinationName)
		platform.EventuallyKubectlDelete("namespace", teamNs, liveNs, dryNs)
	})

	It("runs in the DryRun's namespace when dryRun.pipelineNamespace is not set", func() {
		const dryRunName = "new-app"
		platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "dry-run-default.yaml"))

		By("completing the DryRun", func() {
			waitForCompleted(dryRunName)
		})

		var requestName string
		By("creating the throwaway request and running its pipelines in the DryRun's namespace", func() {
			requestName = dryRunRequest(defaultPlural, dryRunName, teamNs)
			request := &unstructured.Unstructured{}
			kubeutils.ParseOutput(platform.Kubectl("get", defaultPlural, requestName, "-n", teamNs, "-o=json"), request)
			Expect(request.GetLabels()).To(HaveKeyWithValue("team", "data"))
			Expect(request.GetLabels()).To(HaveKeyWithValue("kratix.io/dry-run", "true"))
			Expect(request.GetLabels()).To(HaveKeyWithValue("kratix.io/promise-name", "drydefault"))
			Expect(request.GetAnnotations()).To(HaveKeyWithValue("ci.example.com/commit", "abc123"))
			expectJobsOnlyIn(teamNs, defaultPromise, requestName)
		})

		By("writing a summary in the DryRun's namespace", func() {
			summary := summaryOf(dryRunName)
			Expect(summary).To(ContainSubstring("1 added"))
			// With no live request, the pipeline sees the name the request would have.
			Expect(summary).To(ContainSubstring("not-created-yet"))
		})

		By("not granting extra access when the pipelines run in the request's namespace", func() {
			Expect(liveRequestAccess(Default, dryRunName)).To(BeEmpty())
		})

		By("removing everything the DryRun created when it is deleted", func() {
			deleteAndExpectCleanedUp(defaultPromise, defaultPlural, dryRunName, requestName)
		})
	})

	It("runs in dryRun.pipelineNamespace when it is set", func() {
		const (
			dryRunName  = "same-value"
			liveRequest = "my-app"
		)

		By("running the live request's pipeline in pipelineNamespace", func() {
			platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "request.yaml"))
			Eventually(func() string {
				return platform.Kubectl("get", "--namespace", teamNs, pipesPlural, liveRequest,
					`-o=jsonpath={.status.conditions[?(@.type=="Reconciled")].status}`)
			}).Should(Equal("True"))
			expectJobsOnlyIn(liveNs, pipesPromise, liveRequest)
		})

		platform.Kubectl("apply", "-f", filepath.Join(assetsPath, "dry-run-pipes.yaml"))

		By("completing the DryRun", func() {
			waitForCompleted(dryRunName)
		})

		var requestName string
		By("creating the throwaway request and running its pipelines in dryRun.pipelineNamespace", func() {
			requestName = dryRunRequest(pipesPlural, dryRunName, dryNs)
			expectJobsOnlyIn(dryNs, pipesPromise, requestName)
		})

		By("granting the dry-run pipelines read access to the live request", func() {
			roles := objects(Default, "get", "roles", "--namespace", teamNs, "-l", ownedBy(dryRunName))
			bindings := objects(Default, "get", "rolebindings", "--namespace", teamNs, "-l", ownedBy(dryRunName))
			Expect(roles).NotTo(BeEmpty())
			Expect(bindings).NotTo(BeEmpty())
		})

		// The output holds the request's name and namespace, so "No changes." also
		// proves the pipeline read the live request rather than the throwaway one.
		By("writing a summary in the DryRun's namespace that diffs against the live request", func() {
			Expect(summaryOf(dryRunName)).To(ContainSubstring("No changes."))
		})

		By("removing everything the DryRun created when it is deleted", func() {
			deleteAndExpectCleanedUp(pipesPromise, pipesPlural, dryRunName, requestName)
		})

		By("leaving the live request in place", func() {
			Expect(objects(Default, "get", pipesPlural, "--namespace", teamNs)).To(ConsistOf(teamNs + "/" + liveRequest))
		})
	})
})

// The controller log covers every spec running in parallel, so only the lines
// about this spec's objects are printed.
func printControllerLogsMentioning(names ...string) {
	out, err := exec.Command("kubectl", "logs", "--context="+platform.Context,
		"--namespace=kratix-platform-system", "deployment/kratix-platform-controller-manager",
		"--container=manager", "--since=10m").CombinedOutput()
	if err != nil {
		fmt.Fprintf(GinkgoWriter, "could not read controller logs: %v\n%s\n", err, out)
		return
	}
	fmt.Fprintln(GinkgoWriter, "controller logs mentioning", names)
	for _, line := range strings.Split(string(out), "\n") {
		for _, name := range names {
			if strings.Contains(line, name) {
				fmt.Fprintln(GinkgoWriter, line)
				break
			}
		}
	}
}
