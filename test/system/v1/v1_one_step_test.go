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

func oneStepDeleteJobNames() []string {
	GinkgoHelper()
	return strings.Fields(platform.Kubectl("get", "jobs", "--namespace=default",
		"--selector=kratix.io/promise-name="+oneStepPromiseName+
			",kratix.io/resource-name="+oneStepRequestName+
			",kratix.io/step="+oneStepStepID+
			",kratix.io/workflow-action=delete",
		"-o=jsonpath={.items[*].metadata.name}"))
}

func oneStepRequestExists() bool {
	GinkgoHelper()
	output := platform.Kubectl("get", oneStepRequestKind, oneStepRequestName, "--namespace=default",
		"--ignore-not-found", "-o=name")
	return strings.TrimSpace(output) != ""
}

type oneStepRequestStatus struct {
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

func oneStepRequest(g Gomega) oneStepRequestStatus {
	output := platform.KubectlG(g, "get", oneStepRequestKind, oneStepRequestName, "--namespace=default", "-o=json")
	var request oneStepRequestStatus
	g.Expect(json.Unmarshal([]byte(output), &request)).To(Succeed())
	return request
}

func oneStepWorkNames() []string {
	GinkgoHelper()
	return strings.Fields(platform.Kubectl("get", "works", "--namespace=default",
		"--selector=kratix.io/promise-name="+oneStepPromiseName+",kratix.io/resource-name="+oneStepRequestName,
		"-o=jsonpath={.items[*].metadata.name}"))
}

var _ = Describe("A request for a v1 Promise with one step", Serial, Ordered, func() {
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

	It("runs the step as a Job named after the request and the step", func() {
		Eventually(oneStepJobNames).Should(ConsistOf(HavePrefix(oneStepRequestName + "-" + oneStepStepID + "-")))

		Eventually(func() string {
			return platform.Kubectl("get", "job", oneStepJobNames()[0], "--namespace=default",
				"-o=jsonpath={.status.succeeded}")
		}).Should(Equal("1"))
	})

	It("becomes Ready and reports the step as succeeded", func() {
		Eventually(func(g Gomega) {
			request := oneStepRequest(g)
			g.Expect(meta.FindStatusCondition(request.Status.Conditions, "Ready")).
				To(HaveField("Status", metav1.ConditionTrue))
			g.Expect(request.Status.Kratix.Steps).To(ConsistOf(SatisfyAll(
				HaveField("ID", oneStepStepID),
				HaveField("Phase", "Succeeded"),
				HaveField("Pipeline.Job", HavePrefix(oneStepRequestName+"-"+oneStepStepID+"-")),
				HaveField("Pipeline.Work", HavePrefix(oneStepPromiseName+"-"+oneStepRequestName+"-"+oneStepStepID+"-")),
			)))
		}).Should(Succeed())
	})

	It("creates the request's Work", func() {
		Eventually(oneStepWorkNames).ShouldNot(BeEmpty())
	})

	It("carries one finalizer", func() {
		Expect(platform.Kubectl("get", oneStepRequestKind, oneStepRequestName, "--namespace=default",
			"-o=jsonpath={.metadata.finalizers}")).To(Equal(`["kratix.io/steps-cleanup"]`))
	})

	It("runs the delete step when the request is deleted, then removes the step's Jobs, the Works and the request", func() {
		platform.Kubectl("delete", oneStepRequestKind, oneStepRequestName, "--namespace=default", "--wait=false")

		Eventually(oneStepDeleteJobNames).Should(ConsistOf(HavePrefix(oneStepRequestName + "-" + oneStepStepID + "-")))
		Expect(oneStepRequestExists()).To(BeTrue())
		Expect(oneStepWorkNames()).NotTo(BeEmpty())

		Eventually(oneStepRequestExists).Should(BeFalse())
		Expect(oneStepJobNames()).To(BeEmpty())
		Expect(oneStepWorkNames()).To(BeEmpty())
	})
})
