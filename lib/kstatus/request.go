package kstatus

import (
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type RequestState struct {
	Generation         int64
	ObservedGeneration int64
	Conditions         []metav1.Condition
	UnscheduledWorks   []string
}

func ConditionsForRequest(state RequestState) (ready, reconciling, stalled metav1.Condition) {
	return conditionsForOutcome(state.Generation, state.Conditions, requestOutcome(state))
}

func requestOutcome(state RequestState) outcome {
	reconciled := meta.FindStatusCondition(state.Conditions, reconciledConditionType)
	if reconciled != nil && reconciled.Reason == pausedReconciliationReason {
		return reconcilingOutcome(PausedReason, "Reconciliation is paused")
	}
	if reconciled != nil && reconciled.Reason == WorkflowSuspendedReason {
		return reconcilingOutcome(WorkflowSuspendedReason, "The workflow is suspended")
	}

	if state.ObservedGeneration < state.Generation {
		return reconcilingOutcome(LatestGenerationNotObservedReason, "Kratix has not started on the latest generation yet")
	}

	workflowCompleted := meta.FindStatusCondition(state.Conditions, configureWorkflowCompletedConditionType)
	if workflowCompleted != nil && workflowCompleted.Status == metav1.ConditionFalse {
		if workflowCompleted.Reason == ConfigureWorkflowFailedReason {
			return stalledOutcome(ConfigureWorkflowFailedReason, messageOrDefault(workflowCompleted, "The configure workflow failed"))
		}
		return reconcilingOutcome(WorkflowRunningReason, "Waiting for the configure workflow to finish")
	}

	if meta.IsStatusConditionFalse(state.Conditions, promiseAvailableConditionType) {
		return reconcilingOutcome(PromiseUnavailableReason, "Waiting for the Promise to become available")
	}

	worksSucceeded := meta.FindStatusCondition(state.Conditions, worksSucceededConditionType)
	if worksSucceeded != nil && worksSucceeded.Status == metav1.ConditionFalse {
		return stalledOutcome(worksSucceeded.Reason, messageOrDefault(worksSucceeded, "Some Works failed"))
	}

	if reconciled != nil && reconciled.Status == metav1.ConditionFalse && reconciled.Reason == WorksRejectedReason {
		return stalledOutcome(WorksRejectedReason, messageOrDefault(reconciled, "Some Works were rejected"))
	}

	if len(state.UnscheduledWorks) > 0 {
		return stalledOutcome(WorksUnscheduledReason, "Some Works could not be scheduled: "+strings.Join(state.UnscheduledWorks, ", "))
	}

	healthChecks := meta.FindStatusCondition(state.Conditions, healthChecksSucceededConditionType)
	if healthChecks != nil && healthChecks.Status == metav1.ConditionFalse {
		return stalledOutcome(healthChecks.Reason, messageOrDefault(healthChecks, "Health checks are failing"))
	}

	hasNoConfigureWorkflow := workflowCompleted == nil
	if hasNoConfigureWorkflow {
		return readyOutcome()
	}

	if worksSucceeded == nil || worksSucceeded.Status == metav1.ConditionUnknown {
		return reconcilingOutcome(WorksPendingReason, messageOrDefault(worksSucceeded, "Waiting for the Works to succeed"))
	}
	if reconciled != nil && reconciled.Status == metav1.ConditionUnknown {
		return reconcilingOutcome(reconciled.Reason, messageOrDefault(reconciled, "Waiting for reconciliation to finish"))
	}
	if healthChecks != nil && healthChecks.Status == metav1.ConditionUnknown {
		return reconcilingOutcome(WaitingForHealthRecordsReason, "Waiting for health records")
	}

	if reconciled != nil && reconciled.Status == metav1.ConditionTrue {
		return readyOutcome()
	}
	if reconciled != nil && reconciled.Status == metav1.ConditionFalse {
		return stalledOutcome(reconciled.Reason, messageOrDefault(reconciled, "Reconciliation failed"))
	}
	return reconcilingOutcome(WaitingForReconciliationReason, "Waiting for reconciliation to finish")
}
