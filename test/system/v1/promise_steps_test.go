package system_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/test/kubeutils"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	promiseStepsAssetsPath = "assets/promise-steps"
	promiseStepsName       = "v1-promise-steps"
	promiseStepsStepID     = "setup"
	promiseManifestsStepID = "dependencies"
	platformNamespace      = "kratix-platform-system"
)

type promiseStepsStatus struct {
	Status struct {
		Conditions []metav1.Condition `json:"conditions"`
		Kratix     struct {
			Steps []struct {
				ID       string `json:"id"`
				Phase    string `json:"phase"`
				Pipeline *struct {
					Job  string `json:"job"`
					Work string `json:"work"`
				} `json:"pipeline"`
				Manifests *struct {
					Work string `json:"work"`
				} `json:"manifests"`
			} `json:"steps"`
		} `json:"kratix"`
	} `json:"status"`
}

func promiseWithSteps(g Gomega, name string) promiseStepsStatus {
	output := platform.KubectlG(g, "get", "promises.v1alpha1.platform.kratix.io", name, "-o=json")
	var promise promiseStepsStatus
	g.Expect(json.Unmarshal([]byte(output), &promise)).To(Succeed())
	return promise
}

func promiseStepJobNames(action string) []string {
	GinkgoHelper()
	return strings.Fields(platform.Kubectl("get", "jobs", "--namespace="+platformNamespace,
		"--selector=kratix.io/promise-name="+promiseStepsName+
			",kratix.io/step="+promiseStepsStepID+
			",kratix.io/workflow-action="+action,
		"-o=jsonpath={.items[*].metadata.name}"))
}

func promiseExists(name string) bool {
	GinkgoHelper()
	output := platform.Kubectl("get", "promises.v1alpha1.platform.kratix.io", name, "--ignore-not-found", "-o=name")
	return strings.TrimSpace(output) != ""
}

func applyV1Promise(path string) {
	GinkgoHelper()
	// The API server can take a moment to serve v1 after the CRD changes.
	platform.EventuallyKubectl("apply", "-f", path)
}

var _ = Describe("A v1 Promise's own steps", Serial, Ordered, func() {
	BeforeAll(func() {
		SetDefaultEventuallyTimeout(3 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)
		kubeutils.SetTimeoutAndInterval(3*time.Minute, 2*time.Second)

		setPromiseV1Served(true)
		DeferCleanup(func() {
			platform.EventuallyKubectlDelete("promise", promiseStepsName)
			setPromiseV1Served(false)
		})

		applyV1Promise(filepath.Join(promiseStepsAssetsPath, "promise.yaml"))
	})

	It("runs the Promise's step, and the Promise becomes Ready once it has finished", func() {
		Eventually(func() []string { return promiseStepJobNames("configure") }).
			Should(ConsistOf(HavePrefix(promiseStepsName + "-" + promiseStepsStepID + "-")))

		Eventually(func(g Gomega) {
			promise := promiseWithSteps(g, promiseStepsName)
			g.Expect(promise.Status.Kratix.Steps).To(ContainElement(SatisfyAll(
				HaveField("ID", promiseStepsStepID),
				HaveField("Phase", "Succeeded"),
			)))
			g.Expect(meta.FindStatusCondition(promise.Status.Conditions, "Ready")).
				To(HaveField("Status", metav1.ConditionTrue))
		}).Should(Succeed())
	})

	It("writes the Promise's manifests step as one Work, scheduled to a Destination", func() {
		var workName string
		Eventually(func() string {
			workName = platform.Kubectl("get", "works", "--namespace="+platformNamespace,
				"--selector=kratix.io/promise-name="+promiseStepsName+
					",kratix.io/work-type=promise,kratix.io/pipeline-name="+promiseManifestsStepID,
				"-o=jsonpath={.items[*].metadata.name}")
			return workName
		}).Should(MatchRegexp(`^%s-%s-[0-9a-f]{10}$`, promiseStepsName, promiseManifestsStepID))

		Eventually(func() string {
			return platform.Kubectl("get", "workplacements", "--namespace="+platformNamespace,
				"--selector=kratix.io/work="+workName, "-o=jsonpath={.items[*].metadata.name}")
		}).ShouldNot(BeEmpty())

		Eventually(func(g Gomega) {
			g.Expect(promiseWithSteps(g, promiseStepsName).Status.Kratix.Steps).To(ContainElement(SatisfyAll(
				HaveField("ID", promiseManifestsStepID),
				HaveField("Phase", "Succeeded"),
				HaveField("Pipeline", BeNil()),
				HaveField("Manifests.Work", workName),
			)))
		}).Should(Succeed())

		Expect(platform.Kubectl("get", "works", "--namespace="+platformNamespace,
			"--selector=kratix.io/promise-name="+promiseStepsName+",kratix.io/work-type=static-dependency",
			"--ignore-not-found", "-o=name")).To(BeEmpty())
	})

	It("runs the delete step when the Promise is deleted, and then the Promise and its Works are gone", func() {
		platform.Kubectl("delete", "promises.v1alpha1.platform.kratix.io", promiseStepsName, "--wait=false")

		Eventually(func() []string { return promiseStepJobNames("delete") }).
			Should(ConsistOf(HavePrefix(promiseStepsName + "-" + promiseStepsStepID + "-")))
		Expect(promiseExists(promiseStepsName)).To(BeTrue())

		Eventually(func() bool { return promiseExists(promiseStepsName) }).Should(BeFalse())
		Expect(platform.Kubectl("get", "works", "--all-namespaces",
			"--selector=kratix.io/promise-name="+promiseStepsName,
			"--ignore-not-found", "-o=name")).To(BeEmpty())
	})
})

var _ = Describe("Deleting one of two v1 Promises", Serial, Ordered, func() {
	const (
		keepRequestKind = "v1keeps"
		keepRequestName = "keep-req"
	)

	keepRequest := func(g Gomega) promiseStepsStatus {
		output := platform.KubectlG(g, "get", keepRequestKind, keepRequestName, "--namespace=default", "-o=json")
		var request promiseStepsStatus
		g.Expect(json.Unmarshal([]byte(output), &request)).To(Succeed())
		return request
	}

	BeforeAll(func() {
		SetDefaultEventuallyTimeout(3 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)
		kubeutils.SetTimeoutAndInterval(3*time.Minute, 2*time.Second)

		setPromiseV1Served(true)
		DeferCleanup(func() {
			platform.EventuallyKubectlDelete(keepRequestKind, keepRequestName, "--namespace=default")
			platform.EventuallyKubectlDelete("promise", "v1-keep")
			platform.EventuallyKubectlDelete("promise", "v1-remove")
			setPromiseV1Served(false)
		})

		for _, name := range []string{"keep", "remove"} {
			applyV1Promise(filepath.Join(promiseStepsAssetsPath, "promise-"+name+".yaml"))
			Eventually(func() string {
				return platform.Kubectl("get", "promises.v1alpha1.platform.kratix.io", "v1-"+name,
					"-o=jsonpath={.status.status}")
			}).Should(Equal("Available"))
			platform.EventuallyKubectl("apply", "-f", filepath.Join(promiseStepsAssetsPath, "request-"+name+".yaml"))
		}

		Eventually(func(g Gomega) {
			g.Expect(meta.FindStatusCondition(keepRequest(g).Status.Conditions, "Ready")).
				To(HaveField("Status", metav1.ConditionTrue))
		}).Should(Succeed())
	})

	It("keeps reconciling the other Promise's request", func() {
		platform.EventuallyKubectlDelete("promise", "v1-remove")
		Eventually(func() bool { return promiseExists("v1-remove") }).Should(BeFalse())

		var jobBefore string
		Eventually(func(g Gomega) {
			steps := keepRequest(g).Status.Kratix.Steps
			g.Expect(steps).To(HaveLen(1))
			jobBefore = steps[0].Pipeline.Job
		}).Should(Succeed())

		platform.Kubectl("patch", keepRequestKind, keepRequestName, "--namespace=default",
			"--type=merge", "-p", `{"spec":{"colour":"green"}}`)

		Eventually(func(g Gomega) {
			request := keepRequest(g)
			g.Expect(request.Status.Kratix.Steps).To(ConsistOf(SatisfyAll(
				HaveField("Pipeline.Job", Not(Equal(jobBefore))),
				HaveField("Phase", "Succeeded"),
			)))
			g.Expect(meta.FindStatusCondition(request.Status.Conditions, "Ready")).
				To(HaveField("Status", metav1.ConditionTrue))
		}).Should(Succeed())
	})
})
