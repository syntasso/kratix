package kstatus_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/syntasso/kratix/lib/kstatus"
)

func healthyPromiseConditions() []metav1.Condition {
	return []metav1.Condition{
		condition("ConfigureWorkflowCompleted", True, "PipelinesExecutedSuccessfully", ""),
		condition("RequirementsFulfilled", True, "RequirementsInstalled", "Requirements fulfilled"),
		condition("WorksSucceeded", True, "WorksSucceeded", "All works associated with this promise are ready"),
		condition("Reconciled", True, "Reconciled", "Reconciled"),
		condition("Available", True, "PromiseAvailable", "Ready to fulfil resource requests"),
	}
}

// promise is a healthy Promise at generation 2 with the given conditions changed.
func promise(changes ...metav1.Condition) kstatus.PromiseState {
	return kstatus.PromiseState{Generation: 2, ObservedGeneration: 2, Conditions: withConditions(healthyPromiseConditions(), changes...)}
}

func promiseAtNewGeneration(changes ...metav1.Condition) kstatus.PromiseState {
	state := promise(changes...)
	state.Generation = 3
	return state
}

func promiseWithout(conditionTypes ...string) kstatus.PromiseState {
	state := promise()
	state.Conditions = withoutConditions(state.Conditions, conditionTypes...)
	return state
}

var _ = Describe("ConditionsForPromise", func() {
	var (
		paused             = condition("Reconciled", Unknown, "PausedReconciliation", "Paused")
		workflowFailed     = condition("ConfigureWorkflowCompleted", False, "ConfigureWorkflowFailed", "A Configure Pipeline has failed: install-operator")
		requirementMissing = condition("RequirementsFulfilled", False, "RequirementsNotInstalled", "Required Promise kafka not installed")
		worksFailing       = condition("WorksSucceeded", False, "WorksFailing", "Some works associated with this promise failed: [operator]")
	)

	expectOutcomeFor := func(outcome string) func(kstatus.PromiseState, string) {
		return func(state kstatus.PromiseState, reason string) {
			ready, reconciling, stalled := kstatus.ConditionsForPromise(state)
			expectOutcome(ready, reconciling, stalled, outcome, reason)
		}
	}

	DescribeTable("is Ready",
		expectOutcomeFor("Ready"),
		Entry("when every condition is healthy", promise(), "ReconciliationSucceeded"),
	)

	DescribeTable("is Reconciling",
		expectOutcomeFor("Reconciling"),
		Entry("when reconciliation is paused", promise(paused), "Paused"),
		Entry("when reconciliation is paused, even if the spec changed", promiseAtNewGeneration(paused), "Paused"),
		Entry("when the workflow is suspended",
			promise(condition("Reconciled", Unknown, "WorkflowSuspended", "Suspended")), "WorkflowSuspended"),
		Entry("when Kratix has not started on the latest generation", promiseAtNewGeneration(), "LatestGenerationNotObserved"),
		Entry("when the configure workflow is running",
			promise(condition("ConfigureWorkflowCompleted", False, "PipelinesInProgress", "In progress")), "WorkflowRunning"),
		Entry("when a required Promise is installed but not available",
			promise(condition("RequirementsFulfilled", False, "RequirementsNotAvailable", "Not available")), "RequirementsNotFulfilled"),
		Entry("when the Works are pending",
			promise(condition("WorksSucceeded", Unknown, "WorksPending", "Pending")), "WorksPending"),
		Entry("when the Promise is not Available",
			promise(condition("Available", False, "PromiseUnavailable", "Unavailable")), "PromiseUnavailable"),
		Entry("when the Promise has no Available condition", promiseWithout("Available"), "PromiseUnavailable"),
		Entry("when Reconciled is not True yet",
			promise(condition("Reconciled", Unknown, "WorkflowPending", "Pending")), "WaitingForReconciliation"),
	)

	DescribeTable("is Stalled",
		expectOutcomeFor("Stalled"),
		Entry("when the configure workflow failed", promise(workflowFailed), "ConfigureWorkflowFailed"),
		Entry("when a required Promise is missing or at the wrong version", promise(requirementMissing), "RequirementsNotInstalled"),
		Entry("when some Works are failing, using the WorksSucceeded reason", promise(worksFailing), "WorksFailing"),
	)

	DescribeTable("passes on the message of the condition that stalled it",
		func(state kstatus.PromiseState, message string) {
			_, _, stalled := kstatus.ConditionsForPromise(state)
			Expect(stalled.Message).To(Equal(message))
		},
		Entry("the configure workflow", promise(workflowFailed), workflowFailed.Message),
		Entry("the requirements", promise(requirementMissing), requirementMissing.Message),
		Entry("the Works", promise(worksFailing), worksFailing.Message),
	)
})
