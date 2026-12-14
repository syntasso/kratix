package kstatus

import (
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/syntasso/kratix/lib/resourceutil"
)

type RequestState struct {
	Generation         int64
	ObservedGeneration int64
	Conditions         []metav1.Condition
	UnscheduledWorks   []string
}

func ConditionsForRequest(state RequestState) (ready, reconciling, stalled metav1.Condition) {
	outcome, reason, message := requestOutcome(state)
	return conditionsFor(state.Generation, state.Conditions, outcome, reason, message)
}

func requestOutcome(state RequestState) (outcome, reason, message string) {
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

	if meta.IsStatusConditionFalse(state.Conditions, resourceutil.PromiseAvailableCondition) {
		return resourceutil.ReconcilingCondition, promiseUnavailableReason, "Waiting for the Promise to become available"
	}

	worksSucceeded := meta.FindStatusCondition(state.Conditions, resourceutil.WorksSucceededCondition)
	if worksSucceeded != nil && worksSucceeded.Status == metav1.ConditionFalse {
		return resourceutil.StalledCondition, worksSucceeded.Reason, messageOrDefault(worksSucceeded, "Some Works failed")
	}

	if reconciled != nil && reconciled.Status == metav1.ConditionFalse && reconciled.Reason == resourceutil.WorksRejectedReason {
		return resourceutil.StalledCondition, resourceutil.WorksRejectedReason, messageOrDefault(reconciled, "Some Works were rejected")
	}

	if len(state.UnscheduledWorks) > 0 {
		return resourceutil.StalledCondition, worksUnscheduledReason, "Some Works could not be scheduled: " + strings.Join(state.UnscheduledWorks, ", ")
	}

	healthChecks := meta.FindStatusCondition(state.Conditions, resourceutil.HealthChecksSucceededCondition)
	if healthChecks != nil && healthChecks.Status == metav1.ConditionFalse {
		return resourceutil.StalledCondition, healthChecks.Reason, messageOrDefault(healthChecks, "Health checks are failing")
	}

	hasNoConfigureWorkflow := workflowCompleted == nil
	if hasNoConfigureWorkflow {
		return resourceutil.ReadyCondition, reconciliationSucceededReason, "Ready"
	}

	if worksSucceeded == nil || worksSucceeded.Status == metav1.ConditionUnknown {
		return resourceutil.ReconcilingCondition, worksPendingReason, messageOrDefault(worksSucceeded, "Waiting for the Works to succeed")
	}
	if reconciled != nil && reconciled.Status == metav1.ConditionUnknown {
		return resourceutil.ReconcilingCondition, reconciled.Reason, messageOrDefault(reconciled, "Waiting for reconciliation to finish")
	}
	if healthChecks != nil && healthChecks.Status == metav1.ConditionUnknown {
		return resourceutil.ReconcilingCondition, waitingForHealthRecordsReason, "Waiting for health records"
	}

	if reconciled != nil && reconciled.Status == metav1.ConditionTrue {
		return resourceutil.ReadyCondition, reconciliationSucceededReason, "Ready"
	}
	if reconciled != nil && reconciled.Status == metav1.ConditionFalse {
		return resourceutil.StalledCondition, reconciled.Reason, messageOrDefault(reconciled, "Reconciliation failed")
	}
	return resourceutil.ReconcilingCondition, waitingForReconciliationReason, "Waiting for reconciliation to finish"
}
