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
)

const (
	deleteRestartAssetsPath  = "assets/delete-restart"
	deleteRestartPromiseName = "v1-delete-restart"
	deleteRestartRequestKind = "deleterestarts"
	deleteRestartRequestName = "delete-restart-req"
)

func deleteRestartJobs(stepID string) []batchv1.Job {
	GinkgoHelper()
	output := platform.Kubectl("get", "jobs", "--namespace=default", "-o=json",
		"--selector=kratix.io/promise-name="+deleteRestartPromiseName+
			",kratix.io/resource-name="+deleteRestartRequestName+
			",kratix.io/step="+stepID+
			",kratix.io/workflow-action=delete")
	var jobs batchv1.JobList
	Expect(json.Unmarshal([]byte(output), &jobs)).To(Succeed())
	return jobs.Items
}

func deleteRestartStepPhase(stepID string) string {
	GinkgoHelper()
	return platform.Kubectl("get", deleteRestartRequestKind, deleteRestartRequestName, "--namespace=default",
		`-o=jsonpath={.status.kratix.steps[?(@.id=="`+stepID+`")].phase}`)
}

func deleteRestartRequestExists() bool {
	GinkgoHelper()
	output := platform.Kubectl("get", deleteRestartRequestKind, deleteRestartRequestName, "--namespace=default",
		"--ignore-not-found", "-o=name")
	return strings.TrimSpace(output) != ""
}

var _ = Describe("Restarting Kratix while a v1 request is being deleted", Serial, func() {
	BeforeEach(func() {
		SetDefaultEventuallyTimeout(3 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)
		kubeutils.SetTimeoutAndInterval(3*time.Minute, 2*time.Second)

		setPromiseV1Served(true)
		DeferCleanup(func() {
			platform.EventuallyKubectlDelete(deleteRestartRequestKind, deleteRestartRequestName, "--namespace=default")
			platform.EventuallyKubectlDelete("promise", deleteRestartPromiseName)
			setPromiseV1Served(false)
		})

		applyV1Promise(filepath.Join(deleteRestartAssetsPath, "promise.yaml"))
		Eventually(func() string {
			return platform.Kubectl("get", "promises.v1alpha1.platform.kratix.io", deleteRestartPromiseName,
				"-o=jsonpath={.status.status}")
		}).Should(Equal("Available"))

		platform.EventuallyKubectl("apply", "-f", filepath.Join(deleteRestartAssetsPath, "request.yaml"))
		platform.Kubectl("wait", "--for=condition=Ready", deleteRestartRequestKind+"/"+deleteRestartRequestName,
			"--namespace=default", "--timeout=3m")
	})

	It("starts a delete-only step straight away, and carries on from the next step after the restart", func() {
		platform.Kubectl("delete", deleteRestartRequestKind, deleteRestartRequestName, "--namespace=default", "--wait=false")

		By("starting the delete-only step before db's delete pipeline has finished")
		var auditJobs, dbJobs []batchv1.Job
		Eventually(func() []batchv1.Job { auditJobs = deleteRestartJobs("audit"); return auditJobs }).Should(HaveLen(1))
		Eventually(func() string { return deleteRestartStepPhase("db") }).Should(Equal("Succeeded"))
		dbJobs = deleteRestartJobs("db")
		Expect(dbJobs).To(HaveLen(1))
		Expect(auditJobs[0].CreationTimestamp.Time).To(BeTemporally("<", dbJobs[0].Status.CompletionTime.Time))

		By("restarting Kratix while network's delete pipeline runs")
		var networkJobs []batchv1.Job
		Eventually(func() []batchv1.Job { networkJobs = deleteRestartJobs("network"); return networkJobs }).Should(HaveLen(1))
		// With its Job gone, as when its TTL passes, only the request's status says that db has been deleted.
		platform.Kubectl("delete", "job", dbJobs[0].Name, "--namespace=default")
		platform.Kubectl("delete", "pod", "--namespace="+platformNamespace, "--selector=control-plane=controller-manager")

		jobsAfterRestart := deleteRestartJobs("network")
		Expect(jobsAfterRestart).To(HaveLen(1))
		Expect(jobsAfterRestart[0].Status.CompletionTime).To(BeNil(), "network's delete pipeline finished before the restart")

		By("finishing network's delete pipeline and removing the request, without running db's again")
		Eventually(func() bool {
			Expect(deleteRestartJobs("db")).To(BeEmpty())
			for _, job := range deleteRestartJobs("network") {
				Expect(job.UID).To(Equal(networkJobs[0].UID))
			}
			return deleteRestartRequestExists()
		}).Should(BeFalse())
	})
})
