package system_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/test/kubeutils"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	deleteOrderAssetsPath  = "assets/delete-order"
	deleteOrderPromiseName = "v1-delete-order"
	deleteOrderRequestKind = "deleteorders"
	deleteOrderRequestName = "delete-order-req"
)

func deleteOrderDeleteJobNameOfStep(stepID string) string {
	GinkgoHelper()
	return strings.TrimSpace(platform.Kubectl("get", "jobs", "--namespace=default",
		"--selector=kratix.io/promise-name="+deleteOrderPromiseName+
			",kratix.io/resource-name="+deleteOrderRequestName+
			",kratix.io/step="+stepID+
			",kratix.io/workflow-action=delete",
		"-o=jsonpath={.items[*].metadata.name}"))
}

// deleteOrderDeleteJobsByStep reads every delete Job in one call, as they are all removed soon after the last
// one finishes.
func deleteOrderDeleteJobsByStep(g Gomega) map[string]batchv1.Job {
	output := platform.KubectlG(g, "get", "jobs", "--namespace=default",
		"--selector=kratix.io/promise-name="+deleteOrderPromiseName+
			",kratix.io/resource-name="+deleteOrderRequestName+
			",kratix.io/workflow-action=delete",
		"-o=json")
	var jobs batchv1.JobList
	g.Expect(json.Unmarshal([]byte(output), &jobs)).To(Succeed())
	jobsByStep := map[string]batchv1.Job{}
	for _, job := range jobs.Items {
		jobsByStep[job.Labels["kratix.io/step"]] = job
	}
	return jobsByStep
}

func deleteOrderWorkNamesOfStep(stepID string) string {
	GinkgoHelper()
	return strings.TrimSpace(platform.Kubectl("get", "works", "--namespace=default",
		"--selector=kratix.io/promise-name="+deleteOrderPromiseName+
			",kratix.io/resource-name="+deleteOrderRequestName+
			",kratix.io/pipeline-name="+stepID,
		"--ignore-not-found", "-o=jsonpath={.items[*].metadata.name}"))
}

func deleteOrderRequestWorkNames() string {
	GinkgoHelper()
	return strings.TrimSpace(platform.Kubectl("get", "works", "--namespace=default",
		"--selector=kratix.io/promise-name="+deleteOrderPromiseName+
			",kratix.io/resource-name="+deleteOrderRequestName,
		"--ignore-not-found", "-o=jsonpath={.items[*].metadata.name}"))
}

func deleteOrderRequestExists() bool {
	GinkgoHelper()
	output := platform.Kubectl("get", deleteOrderRequestKind, deleteOrderRequestName, "--namespace=default",
		"--ignore-not-found", "-o=name")
	return strings.TrimSpace(output) != ""
}

type deleteOrderRequestStatus struct {
	Status struct {
		Conditions []metav1.Condition `json:"conditions"`
		Kratix     struct {
			Steps []struct {
				ID      string `json:"id"`
				Phase   string `json:"phase"`
				Message string `json:"message"`
			} `json:"steps"`
		} `json:"kratix"`
	} `json:"status"`
}

func deleteOrderRequest(g Gomega) deleteOrderRequestStatus {
	output := platform.KubectlG(g, "get", deleteOrderRequestKind, deleteOrderRequestName, "--namespace=default", "-o=json")
	var request deleteOrderRequestStatus
	g.Expect(json.Unmarshal([]byte(output), &request)).To(Succeed())
	return request
}

var _ = Describe("A request for a v1 Promise whose pipeline and manifests steps need each other", Serial, Ordered, func() {
	BeforeAll(func() {
		SetDefaultEventuallyTimeout(3 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)
		kubeutils.SetTimeoutAndInterval(3*time.Minute, 2*time.Second)

		setPromiseV1Served(true)
		DeferCleanup(func() {
			platform.EventuallyKubectlDelete(deleteOrderRequestKind, deleteOrderRequestName, "--namespace=default")
			platform.EventuallyKubectlDelete("promise", deleteOrderPromiseName)
			setPromiseV1Served(false)
		})

		applyV1Promise(filepath.Join(deleteOrderAssetsPath, "promise.yaml"))
		Eventually(func() string {
			return platform.Kubectl("get", "promises.v1alpha1.platform.kratix.io", deleteOrderPromiseName,
				"-o=jsonpath={.status.status}")
		}).Should(Equal("Available"))

		platform.EventuallyKubectl("apply", "-f", filepath.Join(deleteOrderAssetsPath, "request.yaml"))
		Eventually(func(g Gomega) {
			g.Expect(meta.FindStatusCondition(deleteOrderRequest(g).Status.Conditions, "Ready")).
				To(HaveField("Status", metav1.ConditionTrue))
		}).Should(Succeed())
	})

	It("deletes each step once every step that needs it has gone, then removes the request", func() {
		By("having a Work for every step")
		for _, stepID := range []string{"network", "network-config", "db", "db-config"} {
			Eventually(func() string { return deleteOrderWorkNamesOfStep(stepID) }).ShouldNot(BeEmpty())
		}

		platform.Kubectl("delete", deleteOrderRequestKind, deleteOrderRequestName, "--namespace=default", "--wait=false")

		By("removing db-config's Work before db's delete pipeline starts")
		Eventually(func() string { return deleteOrderDeleteJobNameOfStep("db") }).ShouldNot(BeEmpty())
		Expect(deleteOrderWorkNamesOfStep("db-config")).To(BeEmpty())

		By("keeping db's Work and the steps db needs while db's delete pipeline runs")
		Expect(deleteOrderWorkNamesOfStep("db")).NotTo(BeEmpty())
		Expect(deleteOrderWorkNamesOfStep("network-config")).NotTo(BeEmpty())
		Expect(deleteOrderDeleteJobNameOfStep("network")).To(BeEmpty())
		Eventually(func(g Gomega) {
			g.Expect(deleteOrderRequest(g).Status.Kratix.Steps).To(ContainElement(SatisfyAll(
				HaveField("ID", "network-config"),
				HaveField("Phase", "Pending"),
				HaveField("Message", "waiting for db"),
			)))
		}).Should(Succeed())

		By("starting network's delete pipeline only after db's has finished and the Works of db and network-config are gone")
		var deleteJobs map[string]batchv1.Job
		Eventually(func(g Gomega) {
			deleteJobs = deleteOrderDeleteJobsByStep(g)
			g.Expect(deleteJobs).To(HaveKey("network"))
		}).Should(Succeed())
		Expect(deleteOrderWorkNamesOfStep("db")).To(BeEmpty())
		Expect(deleteOrderWorkNamesOfStep("network-config")).To(BeEmpty())
		Expect(deleteJobs).To(HaveKey("db"))
		dbFinishedAt := deleteJobs["db"].Status.CompletionTime
		Expect(dbFinishedAt).NotTo(BeNil())
		Expect(deleteJobs["network"].CreationTimestamp.Time).NotTo(BeTemporally("<", dbFinishedAt.Time))

		By("removing every Work and then the request")
		Eventually(deleteOrderRequestExists).Should(BeFalse())
		Expect(deleteOrderRequestWorkNames()).To(BeEmpty())
	})
})
