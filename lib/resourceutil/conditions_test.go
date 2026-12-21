package resourceutil_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/syntasso/kratix/lib/resourceutil"
)

var _ = Describe("SetConditionWithTransitionTime", func() {
	var (
		obj       *unstructured.Unstructured
		anHourAgo metav1.Time
		condition metav1.Condition
	)

	BeforeEach(func() {
		anHourAgo = metav1.NewTime(time.Now().Add(-time.Hour).UTC().Truncate(time.Second))
		obj = &unstructured.Unstructured{Object: map[string]any{}}
		condition = metav1.Condition{
			Type:    resourceutil.HealthChecksSucceededCondition,
			Status:  metav1.ConditionTrue,
			Reason:  resourceutil.HealthChecksAllRecordsHealthyReason,
			Message: "2 of 2 records have reported at v2.0.0",
		}
	})

	It("adds a missing condition with a transition time of now", func() {
		before := time.Now().Add(-time.Second)
		Expect(resourceutil.SetConditionWithTransitionTime(obj, &condition)).To(BeTrue())

		written := resourceutil.GetCondition(obj, condition.Type)
		Expect(written).NotTo(BeNil())
		Expect(written.Status).To(Equal(metav1.ConditionTrue))
		Expect(written.Message).To(Equal("2 of 2 records have reported at v2.0.0"))
		Expect(written.LastTransitionTime.Time).To(BeTemporally(">=", before.Truncate(time.Second)))
	})

	When("the condition already exists", func() {
		BeforeEach(func() {
			existing := condition
			existing.LastTransitionTime = anHourAgo
			resourceutil.SetCondition(obj, &existing)
			Expect(resourceutil.GetCondition(obj, condition.Type).LastTransitionTime.Time).To(BeTemporally("==", anHourAgo.Time))
		})

		It("does not write when status, reason and message are unchanged", func() {
			Expect(resourceutil.SetConditionWithTransitionTime(obj, &condition)).To(BeFalse())
			Expect(resourceutil.GetCondition(obj, condition.Type).LastTransitionTime.Time).To(BeTemporally("==", anHourAgo.Time))
		})

		It("keeps the transition time when only the message changes", func() {
			condition.Message = "3 of 2 records have reported at v2.0.0"
			Expect(resourceutil.SetConditionWithTransitionTime(obj, &condition)).To(BeTrue())

			written := resourceutil.GetCondition(obj, condition.Type)
			Expect(written.Message).To(Equal("3 of 2 records have reported at v2.0.0"))
			Expect(written.LastTransitionTime.Time).To(BeTemporally("==", anHourAgo.Time))
		})

		It("keeps the transition time when only the reason changes", func() {
			condition.Reason = "AnotherReason"
			Expect(resourceutil.SetConditionWithTransitionTime(obj, &condition)).To(BeTrue())

			written := resourceutil.GetCondition(obj, condition.Type)
			Expect(written.Reason).To(Equal("AnotherReason"))
			Expect(written.LastTransitionTime.Time).To(BeTemporally("==", anHourAgo.Time))
		})

		It("moves the transition time when the status changes", func() {
			condition.Status = metav1.ConditionFalse
			condition.Reason = resourceutil.HealthChecksUnhealthyReason
			Expect(resourceutil.SetConditionWithTransitionTime(obj, &condition)).To(BeTrue())

			written := resourceutil.GetCondition(obj, condition.Type)
			Expect(written.Status).To(Equal(metav1.ConditionFalse))
			Expect(written.LastTransitionTime.Time).To(BeTemporally(">", anHourAgo.Time))
		})

		It("leaves other conditions in place", func() {
			other := &metav1.Condition{Type: resourceutil.WorksSucceededCondition, Status: metav1.ConditionTrue}
			resourceutil.SetCondition(obj, other)
			condition.Status = metav1.ConditionFalse
			Expect(resourceutil.SetConditionWithTransitionTime(obj, &condition)).To(BeTrue())

			Expect(resourceutil.GetCondition(obj, resourceutil.WorksSucceededCondition)).NotTo(BeNil())
			Expect(resourceutil.GetCondition(obj, condition.Type).Status).To(Equal(metav1.ConditionFalse))
		})
	})
})

var _ = Describe("SetCondition", func() {
	It("keeps every field of the other conditions", func() {
		otherCondition := map[string]any{
			"type":               "Ready",
			"status":             "True",
			"reason":             "Ready",
			"message":            "",
			"lastTransitionTime": "2026-01-01T00:00:00Z",
			"observedGeneration": int64(3),
			"someUnknownField":   "kept",
		}
		obj := &unstructured.Unstructured{Object: map[string]any{
			"status": map[string]any{
				"conditions": []any{otherCondition},
			},
		}}

		resourceutil.SetCondition(obj, &metav1.Condition{
			Type:   resourceutil.WorksSucceededCondition,
			Status: metav1.ConditionTrue,
			Reason: "WorksSucceeded",
		})

		conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
		Expect(conditions).To(HaveLen(2))
		Expect(conditions[0]).To(Equal(otherCondition))
		Expect(resourceutil.GetCondition(obj, resourceutil.WorksSucceededCondition).Status).To(Equal(metav1.ConditionTrue))
	})
})

var _ = Describe("GetConditions", func() {
	It("returns every condition with its observed generation", func() {
		obj := &unstructured.Unstructured{Object: map[string]any{
			"status": map[string]any{
				"conditions": []any{
					map[string]any{"type": "Ready", "status": "True", "reason": "Ready", "observedGeneration": int64(3), "lastTransitionTime": "2026-01-01T00:00:00Z"},
					map[string]any{"type": "Reconciled", "status": "Unknown", "reason": "Pending", "lastTransitionTime": "2026-01-01T00:00:00Z"},
				},
			},
		}}

		conditions := resourceutil.GetConditions(obj)

		Expect(conditions).To(HaveLen(2))
		Expect(conditions[0]).To(SatisfyAll(HaveField("Type", "Ready"), HaveField("ObservedGeneration", int64(3))))
		Expect(conditions[1]).To(SatisfyAll(HaveField("Type", "Reconciled"), HaveField("Status", metav1.ConditionUnknown)))
	})
})

var _ = Describe("SetConditionKeepingTransitionTimeWhileStatusIsUnchanged", func() {
	var (
		obj       *unstructured.Unstructured
		anHourAgo metav1.Time
		condition metav1.Condition
	)

	BeforeEach(func() {
		anHourAgo = metav1.NewTime(time.Now().Add(-time.Hour).UTC().Truncate(time.Second))
		obj = &unstructured.Unstructured{Object: map[string]any{}}
		condition = metav1.Condition{
			Type:               "Ready",
			Status:             metav1.ConditionFalse,
			Reason:             "WorkflowRunning",
			Message:            "Waiting for the configure workflow to finish",
			ObservedGeneration: 1,
			LastTransitionTime: anHourAgo,
		}
		Expect(resourceutil.SetConditionKeepingTransitionTimeWhileStatusIsUnchanged(obj, condition)).To(BeTrue())
	})

	It("does not write when nothing changed", func() {
		Expect(resourceutil.SetConditionKeepingTransitionTimeWhileStatusIsUnchanged(obj, condition)).To(BeFalse())
	})

	It("keeps the transition time when the reason and observed generation change but the status does not", func() {
		condition.Reason = "WorksPending"
		condition.ObservedGeneration = 2
		condition.LastTransitionTime = metav1.Time{}

		Expect(resourceutil.SetConditionKeepingTransitionTimeWhileStatusIsUnchanged(obj, condition)).To(BeTrue())

		written := resourceutil.GetCondition(obj, "Ready")
		Expect(written.Reason).To(Equal("WorksPending"))
		Expect(written.ObservedGeneration).To(Equal(int64(2)))
		Expect(written.LastTransitionTime.Time).To(BeTemporally("==", anHourAgo.Time))
	})

	It("moves the transition time when the status changes", func() {
		condition.Status = metav1.ConditionTrue
		condition.LastTransitionTime = metav1.Time{}

		Expect(resourceutil.SetConditionKeepingTransitionTimeWhileStatusIsUnchanged(obj, condition)).To(BeTrue())

		Expect(resourceutil.GetCondition(obj, "Ready").LastTransitionTime.Time).To(BeTemporally(">", anHourAgo.Time))
	})
})

var _ = Describe("SetCondition on an object whose status is null", func() {
	It("writes the condition", func() {
		obj := &unstructured.Unstructured{Object: map[string]any{"status": nil}}

		resourceutil.SetCondition(obj, &metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready"})

		Expect(resourceutil.GetCondition(obj, "Ready")).NotTo(BeNil())
	})
})
