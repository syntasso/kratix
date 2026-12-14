package kstatus

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/resourceutil"
)

type PromiseState struct {
	Generation         int64
	ObservedGeneration int64
	Conditions         []metav1.Condition
}

func ConditionsForPromise(state PromiseState) (ready, reconciling, stalled metav1.Condition) {
	outcome, reason, message := promiseOutcome(state)
	return conditionsFor(state.Generation, state.Conditions, outcome, reason, message)
}

func promiseOutcome(state PromiseState) (outcome, reason, message string) {
	reconciled := meta.FindStatusCondition(state.Conditions, resourceutil.ReconciledCondition)
	if reconciled != nil && reconciled.Reason == resourceutil.PausedReconciliationReason {
		return resourceutil.ReconcilingCondition, pausedReason, "Reconciliation is paused"
	}
	if reconciled != nil && reconciled.Reason == resourceutil.WorkflowSuspendedReason {
		return resourceutil.ReconcilingCondition, resourceutil.WorkflowSuspendedReason, "The workflow is suspended"
	}

	if state.ObservedGeneration < state.Generation {
		return resourceutil.ReconcilingCondition, latestGenerationNotObservedReason, "Kratix has not started on the latest generation yet"
	}

	workflowCompleted := meta.FindStatusCondition(state.Conditions, resourceutil.ConfigureWorkflowCompletedCondition)
	if workflowCompleted != nil && workflowCompleted.Status == metav1.ConditionFalse {
		if workflowCompleted.Reason == resourceutil.ConfigureWorkflowCompletedFailedReason {
			return resourceutil.StalledCondition, resourceutil.ConfigureWorkflowCompletedFailedReason, messageOrDefault(workflowCompleted, "The configure workflow failed")
		}
		return resourceutil.ReconcilingCondition, workflowRunningReason, "Waiting for the configure workflow to finish"
	}

	requirementsFulfilled := meta.FindStatusCondition(state.Conditions, v1alpha1.PromiseRequirementsFulfilledCondition)
	if requirementsFulfilled != nil && requirementsFulfilled.Status == metav1.ConditionFalse {
		if requirementsFulfilled.Reason == v1alpha1.PromiseRequirementsNotInstalledReason {
			return resourceutil.StalledCondition, v1alpha1.PromiseRequirementsNotInstalledReason, messageOrDefault(requirementsFulfilled, "A required Promise is not installed")
		}
		return resourceutil.ReconcilingCondition, requirementsNotFulfilledReason, messageOrDefault(requirementsFulfilled, "Waiting for the required Promises")
	}

	worksSucceeded := meta.FindStatusCondition(state.Conditions, resourceutil.WorksSucceededCondition)
	if worksSucceeded != nil && worksSucceeded.Status == metav1.ConditionFalse {
		return resourceutil.StalledCondition, worksSucceeded.Reason, messageOrDefault(worksSucceeded, "Some Works failed")
	}
	if worksSucceeded != nil && worksSucceeded.Status == metav1.ConditionUnknown {
		return resourceutil.ReconcilingCondition, worksPendingReason, messageOrDefault(worksSucceeded, "Waiting for the Works to succeed")
	}

	if !meta.IsStatusConditionTrue(state.Conditions, v1alpha1.PromiseAvailableConditionType) {
		return resourceutil.ReconcilingCondition, promiseUnavailableReason, "Waiting for the Promise to become available"
	}

	if reconciled == nil || reconciled.Status != metav1.ConditionTrue {
		return resourceutil.ReconcilingCondition, waitingForReconciliationReason, "Waiting for reconciliation to finish"
	}

	return resourceutil.ReadyCondition, reconciliationSucceededReason, "Ready"
}
