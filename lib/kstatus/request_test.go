package kstatus_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/syntasso/kratix/lib/kstatus"
)

func healthyRequestConditions() []metav1.Condition {
	return []metav1.Condition{
		condition("ConfigureWorkflowCompleted", True, "PipelinesExecutedSuccessfully", ""),
		condition("PromiseAvailable", True, "PromiseAvailable", "Promise is available"),
		condition("WorksSucceeded", True, "WorksSucceeded", "All works associated with this resource are ready"),
		condition("Reconciled", True, "Reconciled", "Reconciled"),
		condition("HealthChecksSucceeded", True, "AllRecordsHealthy", "All records are healthy"),
	}
}

// request is a healthy request at generation 3 with the given conditions changed.
func request(changes ...metav1.Condition) kstatus.RequestState {
	return kstatus.RequestState{Generation: 3, ObservedGeneration: 3, Conditions: withConditions(healthyRequestConditions(), changes...)}
}

func requestAtNewGeneration(changes ...metav1.Condition) kstatus.RequestState {
	state := request(changes...)
	state.Generation = 4
	return state
}

func requestWithout(conditionTypes ...string) kstatus.RequestState {
	state := request()
	state.Conditions = withoutConditions(state.Conditions, conditionTypes...)
	return state
}

func requestWithOnly(conditions ...metav1.Condition) kstatus.RequestState {
	return kstatus.RequestState{Generation: 3, ObservedGeneration: 3, Conditions: conditions}
}

func requestWithUnscheduledWorks(works ...string) kstatus.RequestState {
	state := request()
	state.UnscheduledWorks = works
	return state
}

var _ = Describe("ConditionsForRequest", func() {
	var (
		paused         = condition("Reconciled", Unknown, "PausedReconciliation", "Paused")
		workflowFailed = condition("ConfigureWorkflowCompleted", False, "ConfigureWorkflowFailed", "A Configure Pipeline has failed: create-database")
		worksFailing   = condition("WorksSucceeded", False, "WorksFailing", "Some works associated with this resource failed: [db]")
		worksRejected  = condition("Reconciled", False, "WorksRejected", "Rejected by destination worker-1")
		unhealthy      = condition("HealthChecksSucceeded", False, "Unhealthy", "Some records are unhealthy")
	)

	expectOutcomeFor := func(outcome string) func(kstatus.RequestState, string) {
		return func(state kstatus.RequestState, reason string) {
			ready, reconciling, stalled := kstatus.ConditionsForRequest(state)
			expectOutcome(ready, reconciling, stalled, outcome, reason)
		}
	}

	DescribeTable("is Ready",
		expectOutcomeFor("Ready"),
		Entry("when every condition is healthy", request(), "ReconciliationSucceeded"),
		Entry("after a dry run",
			request(condition("Reconciled", True, "DryRunSucceeded", "Dry run completed")), "ReconciliationSucceeded"),
		Entry("when ConfigureWorkflowCompleted and HealthChecksSucceeded are missing",
			requestWithout("ConfigureWorkflowCompleted", "HealthChecksSucceeded"), "ReconciliationSucceeded"),
		Entry("when the Promise has no configure workflow, without WorksSucceeded or Reconciled",
			requestWithOnly(condition("PromiseAvailable", True, "PromiseAvailable", "Promise is available")), "ReconciliationSucceeded"),
		Entry("when the Promise has no configure workflow and the request was unpaused",
			requestWithOnly(condition("Reconciled", Unknown, "Unpaused", "Pending")), "ReconciliationSucceeded"),
	)

	DescribeTable("is Reconciling",
		expectOutcomeFor("Reconciling"),
		Entry("when reconciliation is paused", request(paused), "Paused"),
		Entry("when reconciliation is paused, even if the spec changed", requestAtNewGeneration(paused), "Paused"),
		Entry("when the workflow is suspended",
			request(condition("Reconciled", Unknown, "WorkflowSuspended", "Suspended")), "WorkflowSuspended"),
		Entry("when Kratix has not started on the latest generation", requestAtNewGeneration(), "LatestGenerationNotObserved"),
		Entry("when the configure workflow is running",
			request(condition("ConfigureWorkflowCompleted", False, "PipelinesInProgress", "In progress")), "WorkflowRunning"),
		Entry("when the Promise is not available",
			request(condition("PromiseAvailable", False, "PromiseRequirementsNotInstalled", "Not installed")), "PromiseUnavailable"),
		Entry("when the Works are pending",
			request(condition("WorksSucceeded", Unknown, "WorksPending", "Pending")), "WorksPending"),
		Entry("when WorksSucceeded is missing", requestWithout("WorksSucceeded"), "WorksPending"),
		Entry("when Reconciled is Unknown, using the Reconciled reason",
			request(condition("Reconciled", Unknown, "WorksAwaitingDelivery", "Waiting for worker-1")), "WorksAwaitingDelivery"),
		Entry("when the health checks are waiting for records",
			request(condition("HealthChecksSucceeded", Unknown, "WaitingForRecords", "Waiting")), "WaitingForHealthRecords"),
		Entry("when Reconciled is missing", requestWithout("Reconciled"), "WaitingForReconciliation"),
	)

	DescribeTable("is Stalled",
		expectOutcomeFor("Stalled"),
		Entry("when the configure workflow failed", request(workflowFailed), "ConfigureWorkflowFailed"),
		Entry("when the configure workflow failed, even with no WorksSucceeded",
			requestWithOnly(workflowFailed, condition("Reconciled", False, "ConfigureWorkflowFailed", "Failing")), "ConfigureWorkflowFailed"),
		Entry("when some Works are failing, using the WorksSucceeded reason", request(worksFailing), "WorksFailing"),
		Entry("when some Works are misplaced, using the WorksSucceeded reason",
			request(condition("WorksSucceeded", False, "WorksMisplaced", "Misplaced: [db]")), "WorksMisplaced"),
		Entry("when some Works were rejected", request(worksRejected), "WorksRejected"),
		Entry("when some Works could not be scheduled", requestWithUnscheduledWorks("redis-a", "redis-b"), "WorksUnscheduled"),
		Entry("when the health checks are unhealthy, using the HealthChecksSucceeded reason", request(unhealthy), "Unhealthy"),
		Entry("when the health checks are degraded, using the HealthChecksSucceeded reason",
			request(condition("HealthChecksSucceeded", False, "Degraded", "Degraded")), "Degraded"),
		Entry("when Reconciled is False, using the Reconciled reason",
			request(condition("Reconciled", False, "WorksFailing", "Failing")), "WorksFailing"),
	)

	DescribeTable("passes on the message of what stalled it",
		func(state kstatus.RequestState, message string) {
			_, _, stalled := kstatus.ConditionsForRequest(state)
			Expect(stalled.Message).To(Equal(message))
		},
		Entry("the configure workflow", request(workflowFailed), workflowFailed.Message),
		Entry("the Works", request(worksFailing), worksFailing.Message),
		Entry("the rejected Works", request(worksRejected), worksRejected.Message),
		Entry("the health checks", request(unhealthy), unhealthy.Message),
		Entry("the unscheduled Works, by name", requestWithUnscheduledWorks("redis-a", "redis-b"),
			"Some Works could not be scheduled: redis-a, redis-b"),
	)
})
