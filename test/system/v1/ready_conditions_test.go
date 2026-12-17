package system_test

import (
	"encoding/json"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/test/kubeutils"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	readyConditionsAssetsPath             = "assets/ready-conditions"
	readyConditionsPromiseName            = "ready-conditions"
	readyConditionsRequestKind            = "readychecks"
	readyConditionsPipelineName           = "configure"
	readyConditionsPromiseWithRequirement = "ready-conditions-dependent"
	readyConditionsRequiredPromiseName    = "ready-conditions-required"
)

type readyConditionsSnapshot struct {
	Metadata struct {
		Generation int64 `json:"generation"`
	} `json:"metadata"`
	Status struct {
		Conditions []metav1.Condition `json:"conditions"`
	} `json:"status"`
}

func (snapshot readyConditionsSnapshot) condition(conditionType string) *metav1.Condition {
	return meta.FindStatusCondition(snapshot.Status.Conditions, conditionType)
}

func readyConditionsSnapshotOfRequest(g Gomega, requestName string) readyConditionsSnapshot {
	output := platform.KubectlG(g, "get", readyConditionsRequestKind, requestName, "--namespace=default", "-o=json")
	var snapshot readyConditionsSnapshot
	g.Expect(json.Unmarshal([]byte(output), &snapshot)).To(Succeed())
	return snapshot
}

func readyConditionsSnapshotOfPromise(g Gomega, promiseName string) readyConditionsSnapshot {
	output := platform.KubectlG(g, "get", "promises.v1alpha1.platform.kratix.io", promiseName, "-o=json")
	var snapshot readyConditionsSnapshot
	g.Expect(json.Unmarshal([]byte(output), &snapshot)).To(Succeed())
	return snapshot
}

func readyConditionsWaitForRequestToBeReady(requestName string) {
	GinkgoHelper()
	platform.Kubectl("wait", "--for=condition=Ready", readyConditionsRequestKind+"/"+requestName,
		"--namespace=default", "--timeout=2m")
}

func readyConditionsSetTimeouts() {
	SetDefaultEventuallyTimeout(2 * time.Minute)
	SetDefaultEventuallyPollingInterval(2 * time.Second)
	kubeutils.SetTimeoutAndInterval(3*time.Minute, 2*time.Second)
}

var _ = Describe("Ready, Reconciling and Stalled conditions on a request", Ordered, ContinueOnFailure, func() {
	BeforeAll(func() {
		readyConditionsSetTimeouts()
		platform.Kubectl("apply", "-f", filepath.Join(readyConditionsAssetsPath, "promise.yaml"))
		Eventually(func() string {
			return platform.Kubectl("get", "promises.v1alpha1.platform.kratix.io", readyConditionsPromiseName, "-o=jsonpath={.status.status}")
		}).Should(Equal("Available"))
	})

	AfterAll(func() {
		platform.EventuallyKubectlDelete("promises.v1alpha1.platform.kratix.io", readyConditionsPromiseName)
	})

	It("becomes Ready once its pipeline has finished and its Works have succeeded", func() {
		requestName := "ready-check-new"
		platform.Kubectl("apply", "-f", filepath.Join(readyConditionsAssetsPath, "new-request.yaml"))

		readyConditionsWaitForRequestToBeReady(requestName)

		snapshot := readyConditionsSnapshotOfRequest(Default, requestName)
		Expect(snapshot.condition("ConfigureWorkflowCompleted")).To(HaveField("Status", metav1.ConditionTrue))
		Expect(snapshot.condition("WorksSucceeded")).To(HaveField("Status", metav1.ConditionTrue))
		Expect(snapshot.condition("Ready")).To(HaveField("Status", metav1.ConditionTrue))
		Expect(snapshot.condition("Ready")).To(HaveField("ObservedGeneration", snapshot.Metadata.Generation))
		Expect(snapshot.condition("Reconciling")).To(HaveField("Status", metav1.ConditionFalse))
		Expect(snapshot.condition("Stalled")).To(HaveField("Status", metav1.ConditionFalse))
	})

	It("is not Ready after a spec change until Kratix has run its pipeline for the change", func() {
		requestName := "ready-check-changed"
		platform.Kubectl("apply", "-f", filepath.Join(readyConditionsAssetsPath, "changed-request.yaml"))
		readyConditionsWaitForRequestToBeReady(requestName)
		generationBeforeChange := readyConditionsSnapshotOfRequest(Default, requestName).Metadata.Generation

		platform.Kubectl("patch", readyConditionsRequestKind, requestName, "--namespace=default",
			"--type=merge", "-p", `{"spec":{"sleepSeconds":30}}`)

		By("reporting Reconciling, with Ready behind the new generation, while the pipeline runs", func() {
			Eventually(func(g Gomega) {
				snapshot := readyConditionsSnapshotOfRequest(g, requestName)
				g.Expect(snapshot.Metadata.Generation).To(BeNumerically(">", generationBeforeChange))
				g.Expect(snapshot.condition("ConfigureWorkflowCompleted")).To(HaveField("Status", metav1.ConditionFalse))
				g.Expect(snapshot.condition("Reconciling")).To(HaveField("Status", metav1.ConditionTrue))
				g.Expect(snapshot.condition("Ready")).To(HaveField("ObservedGeneration", BeNumerically("<", snapshot.Metadata.Generation)))
			}).Should(Succeed())
		})

		By("becoming Ready at the new generation once the pipeline has finished", func() {
			readyConditionsWaitForRequestToBeReady(requestName)
			Eventually(func(g Gomega) {
				snapshot := readyConditionsSnapshotOfRequest(g, requestName)
				g.Expect(snapshot.condition("ConfigureWorkflowCompleted")).To(HaveField("Status", metav1.ConditionTrue))
				g.Expect(snapshot.condition("Ready")).To(HaveField("Status", metav1.ConditionTrue))
				g.Expect(snapshot.condition("Ready")).To(HaveField("ObservedGeneration", snapshot.Metadata.Generation))
				g.Expect(snapshot.condition("Reconciling")).To(HaveField("Status", metav1.ConditionFalse))
			}).Should(Succeed())
		})
	})

	It("becomes Stalled when its pipeline fails", func() {
		requestName := "ready-check-failing"
		platform.Kubectl("apply", "-f", filepath.Join(readyConditionsAssetsPath, "failing-request.yaml"))

		Eventually(func(g Gomega) {
			snapshot := readyConditionsSnapshotOfRequest(g, requestName)
			g.Expect(snapshot.condition("Stalled")).To(HaveField("Status", metav1.ConditionTrue))
			g.Expect(snapshot.condition("Stalled")).To(HaveField("Message", ContainSubstring(readyConditionsPipelineName)))
			g.Expect(snapshot.condition("Ready")).To(HaveField("Status", metav1.ConditionFalse))
			g.Expect(snapshot.condition("Reconciling")).To(HaveField("Status", metav1.ConditionFalse))
		}).Should(Succeed())
	})

	It("fails the pipeline when its status.yaml sets the Ready condition", func() {
		requestName := "ready-check-writes-ready"
		platform.Kubectl("apply", "-f", filepath.Join(readyConditionsAssetsPath, "writes-ready-request.yaml"))

		By("failing the configure workflow and marking the request Stalled", func() {
			Eventually(func(g Gomega) {
				snapshot := readyConditionsSnapshotOfRequest(g, requestName)
				g.Expect(snapshot.condition("ConfigureWorkflowCompleted")).To(HaveField("Status", metav1.ConditionFalse))
				g.Expect(snapshot.condition("ConfigureWorkflowCompleted")).To(HaveField("Reason", "ConfigureWorkflowFailed"))
				g.Expect(snapshot.condition("Stalled")).To(HaveField("Status", metav1.ConditionTrue))
				g.Expect(snapshot.condition("Ready")).To(HaveField("Status", metav1.ConditionFalse))
				g.Expect(snapshot.condition("Ready")).To(HaveField("Reason", "ConfigureWorkflowFailed"))
			}).Should(Succeed())
		})

		By("saying in the pipeline log that Ready is managed by Kratix", func() {
			pipelinePodSelector := "kratix.io/promise-name=" + readyConditionsPromiseName +
				",kratix.io/resource-name=" + requestName
			Eventually(func() string {
				return platform.KubectlAllowFail("logs", "--namespace=default", "--selector="+pipelinePodSelector,
					"--container=status-writer", "--tail=-1")
			}).Should(ContainSubstring("'Ready' is a kratix managed"))
		})
	})
})

var _ = Describe("Ready, Reconciling and Stalled conditions on a Promise", func() {
	BeforeEach(func() {
		readyConditionsSetTimeouts()
	})

	AfterEach(func() {
		platform.EventuallyKubectlDelete("promises.v1alpha1.platform.kratix.io", readyConditionsPromiseWithRequirement)
		platform.EventuallyKubectlDelete("promises.v1alpha1.platform.kratix.io", readyConditionsRequiredPromiseName)
	})

	It("is not Ready until the Promises it requires are installed", func() {
		platform.Kubectl("apply", "-f", filepath.Join(readyConditionsAssetsPath, "promise-with-requirement.yaml"))

		By("reporting Stalled while its required Promise is missing", func() {
			Eventually(func(g Gomega) {
				snapshot := readyConditionsSnapshotOfPromise(g, readyConditionsPromiseWithRequirement)
				g.Expect(snapshot.condition("ConfigureWorkflowCompleted")).To(HaveField("Status", metav1.ConditionTrue))
				g.Expect(snapshot.condition("RequirementsFulfilled")).To(HaveField("Status", metav1.ConditionFalse))
				g.Expect(snapshot.condition("Stalled")).To(HaveField("Status", metav1.ConditionTrue))
				g.Expect(snapshot.condition("Ready")).To(HaveField("Status", metav1.ConditionFalse))
			}).Should(Succeed())
		})

		By("becoming Ready once its required Promise is installed", func() {
			platform.Kubectl("apply", "-f", filepath.Join(readyConditionsAssetsPath, "required-promise.yaml"))
			platform.Kubectl("wait", "--for=condition=Ready", "promise/"+readyConditionsPromiseWithRequirement, "--timeout=2m")

			snapshot := readyConditionsSnapshotOfPromise(Default, readyConditionsPromiseWithRequirement)
			Expect(snapshot.condition("Ready")).To(HaveField("ObservedGeneration", snapshot.Metadata.Generation))
			Expect(snapshot.condition("Reconciling")).To(HaveField("Status", metav1.ConditionFalse))
			Expect(snapshot.condition("Stalled")).To(HaveField("Status", metav1.ConditionFalse))
		})
	})
})
