package kstatus

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type PromiseState struct {
	Generation         int64
	ObservedGeneration int64
	Conditions         []metav1.Condition
}

func ConditionsForPromise(state PromiseState) (ready, reconciling, stalled metav1.Condition) {
	return conditionsForOutcome(state.Generation, state.Conditions, promiseOutcome(state))
}

func promiseOutcome(state PromiseState) outcome {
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

	requirementsFulfilled := meta.FindStatusCondition(state.Conditions, requirementsFulfilledConditionType)
	if requirementsFulfilled != nil && requirementsFulfilled.Status == metav1.ConditionFalse {
		if requirementsFulfilled.Reason == RequirementsNotInstalledReason {
			return stalledOutcome(RequirementsNotInstalledReason, messageOrDefault(requirementsFulfilled, "A required Promise is not installed"))
		}
		return reconcilingOutcome(RequirementsNotFulfilledReason, messageOrDefault(requirementsFulfilled, "Waiting for the required Promises"))
	}

	worksSucceeded := meta.FindStatusCondition(state.Conditions, worksSucceededConditionType)
	if worksSucceeded != nil && worksSucceeded.Status == metav1.ConditionFalse {
		return stalledOutcome(worksSucceeded.Reason, messageOrDefault(worksSucceeded, "Some Works failed"))
	}
	if worksSucceeded != nil && worksSucceeded.Status == metav1.ConditionUnknown {
		return reconcilingOutcome(WorksPendingReason, messageOrDefault(worksSucceeded, "Waiting for the Works to succeed"))
	}

	available := meta.FindStatusCondition(state.Conditions, availableConditionType)
	if available == nil || available.Status != metav1.ConditionTrue {
		return reconcilingOutcome(PromiseUnavailableReason, "Waiting for the Promise to become available")
	}

	if reconciled == nil || reconciled.Status != metav1.ConditionTrue {
		return reconcilingOutcome(WaitingForReconciliationReason, "Waiting for reconciliation to finish")
	}

	return readyOutcome()
}
