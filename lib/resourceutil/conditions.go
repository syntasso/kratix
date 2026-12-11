package resourceutil

import (
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func GetCondition(obj *unstructured.Unstructured, conditionType string) *metav1.Condition {
	for _, item := range readRawConditions(obj) {
		rawCondition, isMap := item.(map[string]any)
		if !isMap || rawCondition["type"] != conditionType {
			continue
		}
		condition := &metav1.Condition{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(rawCondition, condition); err != nil {
			return nil
		}
		return condition
	}
	return nil
}

func GetConditions(obj *unstructured.Unstructured) []metav1.Condition {
	var conditions []metav1.Condition
	for _, item := range readRawConditions(obj) {
		rawCondition, isMap := item.(map[string]any)
		if !isMap {
			continue
		}
		condition := metav1.Condition{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(rawCondition, &condition); err != nil {
			continue
		}
		conditions = append(conditions, condition)
	}
	return conditions
}

func SetConditionKeepingTransitionTimeWhileStatusIsUnchanged(obj *unstructured.Unstructured, condition metav1.Condition) bool {
	conditions := GetConditions(obj)
	if !meta.SetStatusCondition(&conditions, condition) {
		return false
	}
	writeCondition(obj, meta.FindStatusCondition(conditions, condition.Type))
	return true
}

func HasCondition(obj *unstructured.Unstructured, conditionType string) bool {
	return GetCondition(obj, conditionType) != nil
}

func SetCondition(obj *unstructured.Unstructured, condition *metav1.Condition) {
	existing := GetCondition(obj, condition.Type)
	if existing == nil {
		if condition.LastTransitionTime.IsZero() {
			condition.LastTransitionTime = transitionTimeNow()
		}
		writeCondition(obj, condition)
		return
	}

	if hasSameStatusReasonAndMessage(existing, condition) {
		condition.LastTransitionTime = existing.LastTransitionTime
		if existing.ObservedGeneration == condition.ObservedGeneration {
			return
		}
		writeCondition(obj, condition)
		return
	}

	condition.LastTransitionTime = transitionTimeNow()
	writeCondition(obj, condition)
}

// SetConditionIfChanged writes condition onto obj when it differs in status, reason or
// message, and reports whether it wrote. Comparing status alone leaves a condition that
// stays Unknown reporting whichever reason it was first given.
func SetConditionIfChanged(obj *unstructured.Unstructured, condition *metav1.Condition) bool {
	existing := GetCondition(obj, condition.Type)
	if existing != nil && hasSameStatusReasonAndMessage(existing, condition) {
		return false
	}
	SetCondition(obj, condition)
	return true
}

// SetConditionWithTransitionTime writes condition when status, reason or message differ.
// Unlike SetCondition it keeps LastTransitionTime while the status is unchanged.
func SetConditionWithTransitionTime(obj *unstructured.Unstructured, condition *metav1.Condition) bool {
	existing := GetCondition(obj, condition.Type)
	condition.LastTransitionTime = transitionTimeNow()
	if existing == nil {
		writeCondition(obj, condition)
		return true
	}

	if existing.Status == condition.Status {
		if existing.Reason == condition.Reason && existing.Message == condition.Message {
			return false
		}
		condition.LastTransitionTime = existing.LastTransitionTime
	}
	writeCondition(obj, condition)
	return true
}

func HasReconcilePausedCondition(obj *unstructured.Unstructured) bool {
	cond := GetCondition(obj, ReconciledCondition)
	return cond != nil && cond.Status == metav1.ConditionUnknown && cond.Reason == pausedReconciliationReason
}

func hasSameStatusReasonAndMessage(existing, condition *metav1.Condition) bool {
	return existing.Status == condition.Status &&
		existing.Reason == condition.Reason &&
		existing.Message == condition.Message
}

func transitionTimeNow() metav1.Time {
	return metav1.NewTime(time.Now().UTC().Truncate(time.Second))
}

func readRawConditions(obj *unstructured.Unstructured) []any {
	rawConditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	return rawConditions
}

func writeCondition(obj *unstructured.Unstructured, condition *metav1.Condition) {
	rawCondition, err := runtime.DefaultUnstructuredConverter.ToUnstructured(condition)
	if err != nil {
		return
	}

	if obj.Object == nil {
		obj.Object = map[string]any{}
	}
	if obj.Object["status"] == nil {
		obj.Object["status"] = map[string]any{}
	}

	rawConditions := readRawConditions(obj)
	for index, item := range rawConditions {
		existing, isMap := item.(map[string]any)
		if isMap && existing["type"] == condition.Type {
			rawConditions[index] = rawCondition
			_ = unstructured.SetNestedSlice(obj.Object, rawConditions, "status", "conditions")
			return
		}
	}

	rawConditions = append(rawConditions, rawCondition)
	_ = unstructured.SetNestedSlice(obj.Object, rawConditions, "status", "conditions")
}
