package kstatus

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/syntasso/kratix/lib/resourceutil"
)

const (
	reconciliationSucceededReason     = "ReconciliationSucceeded"
	reconcilingReason                 = "Reconciling"
	stalledReason                     = "Stalled"
	latestGenerationNotObservedReason = "LatestGenerationNotObserved"
	pausedReason                      = "Paused"
	workflowRunningReason             = "WorkflowRunning"
	promiseUnavailableReason          = "PromiseUnavailable"
	requirementsNotFulfilledReason    = "RequirementsNotFulfilled"
	worksUnscheduledReason            = "WorksUnscheduled"
	worksPendingReason                = "WorksPending"
	waitingForHealthRecordsReason     = "WaitingForHealthRecords"
	waitingForReconciliationReason    = "WaitingForReconciliation"
)

func messageOrDefault(condition *metav1.Condition, defaultMessage string) string {
	if condition != nil && condition.Message != "" {
		return condition.Message
	}
	return defaultMessage
}

func conditionsFor(generation int64, existingConditions []metav1.Condition, outcome, reason, message string) (ready, reconciling, stalled metav1.Condition) {
	switch outcome {
	case resourceutil.StalledCondition:
		ready = newCondition(resourceutil.ReadyCondition, metav1.ConditionFalse, reason, message, generation)
		reconciling = newCondition(resourceutil.ReconcilingCondition, metav1.ConditionFalse, stalledReason, "Not reconciling", generation)
		stalled = newCondition(resourceutil.StalledCondition, metav1.ConditionTrue, reason, message, generation)
		return ready, reconciling, stalled
	case resourceutil.ReconcilingCondition:
		ready = readyWhileReconciling(generation, existingConditions, reason, message)
		reconciling = newCondition(resourceutil.ReconcilingCondition, metav1.ConditionTrue, reason, message, generation)
		stalled = newCondition(resourceutil.StalledCondition, metav1.ConditionFalse, reconcilingReason, "Not stalled", generation)
		return ready, reconciling, stalled
	default:
		ready = newCondition(resourceutil.ReadyCondition, metav1.ConditionTrue, reason, message, generation)
		reconciling = newCondition(resourceutil.ReconcilingCondition, metav1.ConditionFalse, reconciliationSucceededReason, "Reconciliation succeeded", generation)
		stalled = newCondition(resourceutil.StalledCondition, metav1.ConditionFalse, reconciliationSucceededReason, "Reconciliation succeeded", generation)
		return ready, reconciling, stalled
	}
}

func readyWhileReconciling(generation int64, existingConditions []metav1.Condition, reason, message string) metav1.Condition {
	existingReady := meta.FindStatusCondition(existingConditions, resourceutil.ReadyCondition)
	if existingReady != nil && existingReady.ObservedGeneration < generation {
		return *existingReady
	}
	return newCondition(resourceutil.ReadyCondition, metav1.ConditionFalse, reason, message, generation)
}

func newCondition(conditionType string, status metav1.ConditionStatus, reason, message string, generation int64) metav1.Condition {
	return metav1.Condition{
		Type:               conditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: generation,
	}
}

func ConditionsChanged(existing []metav1.Condition, ready, reconciling, stalled metav1.Condition) bool {
	for _, desired := range []metav1.Condition{ready, reconciling, stalled} {
		if conditionChanged(existing, desired) {
			return true
		}
	}
	return false
}

func conditionChanged(existing []metav1.Condition, desired metav1.Condition) bool {
	current := meta.FindStatusCondition(existing, desired.Type)
	if current == nil {
		return true
	}
	return current.Status != desired.Status ||
		current.Reason != desired.Reason ||
		current.Message != desired.Message ||
		current.ObservedGeneration != desired.ObservedGeneration
}
