package kstatus

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	ReadyConditionType       = "Ready"
	ReconcilingConditionType = "Reconciling"
	StalledConditionType     = "Stalled"

	ReconciliationSucceededReason     = "ReconciliationSucceeded"
	ReconcilingReason                 = "Reconciling"
	StalledReason                     = "Stalled"
	LatestGenerationNotObservedReason = "LatestGenerationNotObserved"
	PausedReason                      = "Paused"
	WorkflowSuspendedReason           = "WorkflowSuspended"
	ConfigureWorkflowFailedReason     = "ConfigureWorkflowFailed"
	WorkflowRunningReason             = "WorkflowRunning"
	PromiseUnavailableReason          = "PromiseUnavailable"
	RequirementsNotFulfilledReason    = "RequirementsNotFulfilled"
	RequirementsNotInstalledReason    = "RequirementsNotInstalled"
	WorksRejectedReason               = "WorksRejected"
	WorksUnscheduledReason            = "WorksUnscheduled"
	WorksPendingReason                = "WorksPending"
	WaitingForHealthRecordsReason     = "WaitingForHealthRecords"
	WaitingForReconciliationReason    = "WaitingForReconciliation"
)

const (
	reconciledConditionType                 = "Reconciled"
	configureWorkflowCompletedConditionType = "ConfigureWorkflowCompleted"
	promiseAvailableConditionType           = "PromiseAvailable"
	worksSucceededConditionType             = "WorksSucceeded"
	healthChecksSucceededConditionType      = "HealthChecksSucceeded"
	requirementsFulfilledConditionType      = "RequirementsFulfilled"
	availableConditionType                  = "Available"

	pausedReconciliationReason = "PausedReconciliation"
)

type outcomeKind int

const (
	outcomeReady outcomeKind = iota
	outcomeReconciling
	outcomeStalled
)

type outcome struct {
	kind    outcomeKind
	reason  string
	message string
}

func readyOutcome() outcome {
	return outcome{kind: outcomeReady, reason: ReconciliationSucceededReason, message: "Ready"}
}

func reconcilingOutcome(reason, message string) outcome {
	return outcome{kind: outcomeReconciling, reason: reason, message: message}
}

func stalledOutcome(reason, message string) outcome {
	return outcome{kind: outcomeStalled, reason: reason, message: message}
}

func messageOrDefault(condition *metav1.Condition, defaultMessage string) string {
	if condition != nil && condition.Message != "" {
		return condition.Message
	}
	return defaultMessage
}

func conditionsForOutcome(generation int64, existingConditions []metav1.Condition, result outcome) (ready, reconciling, stalled metav1.Condition) {
	switch result.kind {
	case outcomeStalled:
		ready = newCondition(ReadyConditionType, metav1.ConditionFalse, result.reason, result.message, generation)
		reconciling = newCondition(ReconcilingConditionType, metav1.ConditionFalse, StalledReason, "Not reconciling", generation)
		stalled = newCondition(StalledConditionType, metav1.ConditionTrue, result.reason, result.message, generation)
		return ready, reconciling, stalled
	case outcomeReconciling:
		ready = readyWhileReconciling(generation, existingConditions, result)
		reconciling = newCondition(ReconcilingConditionType, metav1.ConditionTrue, result.reason, result.message, generation)
		stalled = newCondition(StalledConditionType, metav1.ConditionFalse, ReconcilingReason, "Not stalled", generation)
		return ready, reconciling, stalled
	default:
		ready = newCondition(ReadyConditionType, metav1.ConditionTrue, result.reason, result.message, generation)
		reconciling = newCondition(ReconcilingConditionType, metav1.ConditionFalse, ReconciliationSucceededReason, "Reconciliation succeeded", generation)
		stalled = newCondition(StalledConditionType, metav1.ConditionFalse, ReconciliationSucceededReason, "Reconciliation succeeded", generation)
		return ready, reconciling, stalled
	}
}

func readyWhileReconciling(generation int64, existingConditions []metav1.Condition, result outcome) metav1.Condition {
	existingReady := meta.FindStatusCondition(existingConditions, ReadyConditionType)
	if existingReady != nil && existingReady.ObservedGeneration < generation {
		return *existingReady
	}
	return newCondition(ReadyConditionType, metav1.ConditionFalse, result.reason, result.message, generation)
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
