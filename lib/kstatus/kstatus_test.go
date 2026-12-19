package kstatus_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/syntasso/kratix/lib/kstatus"
)

const (
	True    = metav1.ConditionTrue
	False   = metav1.ConditionFalse
	Unknown = metav1.ConditionUnknown
)

func condition(conditionType string, status metav1.ConditionStatus, reason, message string) metav1.Condition {
	return metav1.Condition{Type: conditionType, Status: status, Reason: reason, Message: message}
}

func withConditions(conditions []metav1.Condition, changes ...metav1.Condition) []metav1.Condition {
	for _, change := range changes {
		meta.SetStatusCondition(&conditions, change)
	}
	return conditions
}

func withoutConditions(conditions []metav1.Condition, conditionTypes ...string) []metav1.Condition {
	for _, conditionType := range conditionTypes {
		meta.RemoveStatusCondition(&conditions, conditionType)
	}
	return conditions
}

// expectOutcome checks that exactly one of Ready, Reconciling and Stalled is True, with the given reason.
func expectOutcome(ready, reconciling, stalled metav1.Condition, outcome, reason string) {
	GinkgoHelper()
	switch outcome {
	case "Ready":
		Expect(ready).To(SatisfyAll(HaveField("Status", True), HaveField("Reason", reason)))
		Expect(reconciling.Status).To(Equal(False))
		Expect(stalled.Status).To(Equal(False))
	case "Reconciling":
		Expect(reconciling).To(SatisfyAll(HaveField("Status", True), HaveField("Reason", reason)))
		Expect(stalled.Status).To(Equal(False))
	case "Stalled":
		Expect(stalled).To(SatisfyAll(HaveField("Status", True), HaveField("Reason", reason)))
		Expect(reconciling.Status).To(Equal(False))
		Expect(ready.Status).To(Equal(False))
	default:
		Fail("unknown outcome " + outcome)
	}
}

var _ = Describe("Ready, Reconciling and Stalled for each outcome", func() {
	const generation = 3

	state := func(changes ...metav1.Condition) kstatus.RequestState {
		return kstatus.RequestState{
			Generation:         generation,
			ObservedGeneration: generation,
			Conditions:         withConditions(healthyRequestConditions(), changes...),
		}
	}

	When("Ready", func() {
		It("sets all three at the current generation and says reconciliation succeeded", func() {
			ready, reconciling, stalled := kstatus.ConditionsForRequest(state())

			Expect(ready).To(Equal(metav1.Condition{Type: "Ready", Status: True,
				Reason: "ReconciliationSucceeded", Message: "Ready", ObservedGeneration: generation}))
			Expect(reconciling).To(Equal(metav1.Condition{Type: "Reconciling", Status: False,
				Reason: "ReconciliationSucceeded", Message: "Reconciliation succeeded", ObservedGeneration: generation}))
			Expect(stalled).To(Equal(metav1.Condition{Type: "Stalled", Status: False,
				Reason: "ReconciliationSucceeded", Message: "Reconciliation succeeded", ObservedGeneration: generation}))
		})
	})

	When("Stalled", func() {
		It("gives Ready the Stalled reason and message, and says it is not reconciling", func() {
			ready, reconciling, stalled := kstatus.ConditionsForRequest(state(
				condition("WorksSucceeded", False, "WorksFailing", "Some works failed: [db]")))

			Expect(stalled).To(Equal(metav1.Condition{Type: "Stalled", Status: True,
				Reason: "WorksFailing", Message: "Some works failed: [db]", ObservedGeneration: generation}))
			Expect(ready).To(Equal(metav1.Condition{Type: "Ready", Status: False,
				Reason: "WorksFailing", Message: "Some works failed: [db]", ObservedGeneration: generation}))
			Expect(reconciling).To(Equal(metav1.Condition{Type: "Reconciling", Status: False,
				Reason: "Stalled", Message: "Not reconciling", ObservedGeneration: generation}))
		})
	})

	When("Reconciling", func() {
		workflowRunning := condition("ConfigureWorkflowCompleted", False, "PipelinesInProgress", "Pipelines are still in progress")

		It("says it is not stalled", func() {
			_, _, stalled := kstatus.ConditionsForRequest(state(workflowRunning))

			Expect(stalled).To(Equal(metav1.Condition{Type: "Stalled", Status: False,
				Reason: "Reconciling", Message: "Not stalled", ObservedGeneration: generation}))
		})

		It("keeps Ready exactly as it was when Ready is from a previous generation", func() {
			previousReady := metav1.Condition{
				Type: "Ready", Status: True, Reason: "ReconciliationSucceeded", Message: "Ready",
				ObservedGeneration: generation - 1,
				LastTransitionTime: metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
			}

			ready, _, _ := kstatus.ConditionsForRequest(state(workflowRunning, previousReady))

			Expect(ready).To(Equal(previousReady))
		})

		It("sets Ready to False with the Reconciling reason when Ready is already at the current generation", func() {
			currentReady := metav1.Condition{Type: "Ready", Status: True, Reason: "ReconciliationSucceeded",
				Message: "Ready", ObservedGeneration: generation}

			ready, _, _ := kstatus.ConditionsForRequest(state(workflowRunning, currentReady))

			Expect(ready).To(Equal(metav1.Condition{Type: "Ready", Status: False,
				Reason: "WorkflowRunning", Message: "Waiting for the configure workflow to finish", ObservedGeneration: generation}))
		})

		It("sets Ready to False with the Reconciling reason when there is no Ready yet", func() {
			ready, reconciling, _ := kstatus.ConditionsForRequest(kstatus.RequestState{Generation: 1})

			Expect(ready).To(Equal(metav1.Condition{Type: "Ready", Status: False,
				Reason: reconciling.Reason, Message: reconciling.Message, ObservedGeneration: 1}))
		})
	})
})

var _ = Describe("ConditionsChanged", func() {
	var existing []metav1.Condition
	var ready, reconciling, stalled metav1.Condition

	BeforeEach(func() {
		ready, reconciling, stalled = kstatus.ConditionsForRequest(kstatus.RequestState{
			Generation: 3, ObservedGeneration: 3, Conditions: healthyRequestConditions(),
		})
		existing = withConditions(healthyRequestConditions(), ready, reconciling, stalled)
	})

	It("is false when all three conditions are the same", func() {
		Expect(kstatus.ConditionsChanged(existing, ready, reconciling, stalled)).To(BeFalse())
	})

	DescribeTable("is true when",
		func(change func()) {
			change()
			Expect(kstatus.ConditionsChanged(existing, ready, reconciling, stalled)).To(BeTrue())
		},
		Entry("a condition is missing", func() { meta.RemoveStatusCondition(&existing, "Stalled") }),
		Entry("the status changes", func() { reconciling.Status = True }),
		Entry("the reason changes", func() { stalled.Reason = "WorksFailing" }),
		Entry("the message changes", func() { ready.Message = "Something else" }),
		Entry("the observedGeneration changes", func() { ready.ObservedGeneration = 4 }),
	)
})
