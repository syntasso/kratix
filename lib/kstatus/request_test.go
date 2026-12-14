package kstatus_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/syntasso/kratix/lib/kstatus"
)

func condition(conditionType string, status metav1.ConditionStatus, reason, message string) metav1.Condition {
	return metav1.Condition{Type: conditionType, Status: status, Reason: reason, Message: message}
}

func withCondition(conditions []metav1.Condition, newCondition metav1.Condition) []metav1.Condition {
	meta.SetStatusCondition(&conditions, newCondition)
	return conditions
}

func withoutCondition(conditions []metav1.Condition, conditionType string) []metav1.Condition {
	meta.RemoveStatusCondition(&conditions, conditionType)
	return conditions
}

func healthyRequestConditions() []metav1.Condition {
	return []metav1.Condition{
		condition("ConfigureWorkflowCompleted", metav1.ConditionTrue, "PipelinesExecutedSuccessfully", ""),
		condition("PromiseAvailable", metav1.ConditionTrue, "PromiseAvailable", "Promise is available"),
		condition("WorksSucceeded", metav1.ConditionTrue, "WorksSucceeded", "All works associated with this resource are ready"),
		condition("Reconciled", metav1.ConditionTrue, "Reconciled", "Reconciled"),
		condition("HealthChecksSucceeded", metav1.ConditionTrue, "AllRecordsHealthy", "All records are healthy"),
	}
}

func requestState(conditions []metav1.Condition) kstatus.RequestState {
	return kstatus.RequestState{Generation: 3, ObservedGeneration: 3, Conditions: conditions}
}

var _ = Describe("ConditionsForRequest", func() {
	When("everything is good", func() {
		It("is Ready at the current generation and neither Reconciling nor Stalled", func() {
			ready, reconciling, stalled := kstatus.ConditionsForRequest(requestState(healthyRequestConditions()))

			Expect(ready.Type).To(Equal("Ready"))
			Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			Expect(ready.Reason).To(Equal("ReconciliationSucceeded"))
			Expect(ready.Message).NotTo(BeEmpty())
			Expect(ready.ObservedGeneration).To(Equal(int64(3)))
			Expect(ready.LastTransitionTime.IsZero()).To(BeTrue())

			Expect(reconciling.Type).To(Equal("Reconciling"))
			Expect(reconciling.Status).To(Equal(metav1.ConditionFalse))
			Expect(reconciling.Reason).NotTo(BeEmpty())
			Expect(reconciling.ObservedGeneration).To(Equal(int64(3)))

			Expect(stalled.Type).To(Equal("Stalled"))
			Expect(stalled.Status).To(Equal(metav1.ConditionFalse))
			Expect(stalled.Reason).NotTo(BeEmpty())
			Expect(stalled.ObservedGeneration).To(Equal(int64(3)))
		})

		It("is Ready after a dry run", func() {
			conditions := withCondition(healthyRequestConditions(),
				condition("Reconciled", metav1.ConditionTrue, "DryRunSucceeded", "Dry run completed"))

			ready, _, _ := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		})

		It("is Ready when ConfigureWorkflowCompleted and HealthChecksSucceeded are missing", func() {
			conditions := withoutCondition(healthyRequestConditions(), "ConfigureWorkflowCompleted")
			conditions = withoutCondition(conditions, "HealthChecksSucceeded")

			ready, _, _ := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		})
	})

	When("the Promise has no configure workflow", func() {
		It("is Ready without WorksSucceeded or Reconciled", func() {
			conditions := []metav1.Condition{
				condition("PromiseAvailable", metav1.ConditionTrue, "PromiseAvailable", "Promise is available"),
			}

			ready, reconciling, stalled := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Status).To(Equal(metav1.ConditionFalse))
			Expect(stalled.Status).To(Equal(metav1.ConditionFalse))
		})

		It("is Ready after it was unpaused", func() {
			conditions := []metav1.Condition{
				condition("Reconciled", metav1.ConditionUnknown, "Unpaused", "Pending"),
			}

			ready, _, _ := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		})
	})

	When("the spec has changed and Kratix has not started on it yet", func() {
		It("keeps the old Ready exactly as it was and is Reconciling", func() {
			oldReady := metav1.Condition{
				Type:               "Ready",
				Status:             metav1.ConditionTrue,
				Reason:             "ReconciliationSucceeded",
				Message:            "Ready",
				ObservedGeneration: 1,
				LastTransitionTime: metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
			}
			conditions := withCondition(healthyRequestConditions(), oldReady)

			ready, reconciling, stalled := kstatus.ConditionsForRequest(kstatus.RequestState{
				Generation:         2,
				ObservedGeneration: 1,
				Conditions:         conditions,
			})

			Expect(ready).To(Equal(oldReady))
			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("LatestGenerationNotObserved"))
			Expect(reconciling.ObservedGeneration).To(Equal(int64(2)))
			Expect(stalled.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	When("the request is new and has no Ready yet", func() {
		It("is Reconciling and Ready is False at the current generation with the same reason", func() {
			ready, reconciling, stalled := kstatus.ConditionsForRequest(kstatus.RequestState{
				Generation:         1,
				ObservedGeneration: 0,
			})

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("LatestGenerationNotObserved"))
			Expect(stalled.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal("LatestGenerationNotObserved"))
			Expect(ready.Message).To(Equal(reconciling.Message))
			Expect(ready.ObservedGeneration).To(Equal(int64(1)))
		})
	})

	When("it is Reconciling and Ready is already at the current generation", func() {
		It("sets Ready to False with the Reconciling reason", func() {
			conditions := withCondition(healthyRequestConditions(),
				condition("ConfigureWorkflowCompleted", metav1.ConditionFalse, "PipelinesInProgress", "Pipelines are still in progress"))
			conditions = withCondition(conditions, metav1.Condition{
				Type: "Ready", Status: metav1.ConditionTrue, Reason: "ReconciliationSucceeded", Message: "Ready", ObservedGeneration: 3,
			})

			ready, reconciling, _ := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal("WorkflowRunning"))
			Expect(ready.Message).To(Equal("Waiting for the configure workflow to finish"))
			Expect(ready.ObservedGeneration).To(Equal(int64(3)))
		})
	})

	When("reconciliation is paused", func() {
		It("is Reconciling, not Stalled", func() {
			conditions := withCondition(healthyRequestConditions(),
				condition("Reconciled", metav1.ConditionUnknown, "PausedReconciliation", "Paused"))

			ready, reconciling, stalled := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("Paused"))
			Expect(stalled.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		})

		It("says Paused even when the spec changed while paused", func() {
			conditions := withCondition(healthyRequestConditions(),
				condition("Reconciled", metav1.ConditionUnknown, "PausedReconciliation", "Paused"))

			_, reconciling, _ := kstatus.ConditionsForRequest(kstatus.RequestState{
				Generation:         4,
				ObservedGeneration: 3,
				Conditions:         conditions,
			})

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("Paused"))
		})
	})

	When("the workflow is suspended", func() {
		It("is Reconciling", func() {
			conditions := withCondition(healthyRequestConditions(),
				condition("Reconciled", metav1.ConditionUnknown, "WorkflowSuspended", "Suspended"))

			_, reconciling, stalled := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("WorkflowSuspended"))
			Expect(stalled.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	When("the configure workflow has failed", func() {
		It("is Stalled with a message that names the pipeline, even with no WorksSucceeded", func() {
			conditions := []metav1.Condition{
				condition("ConfigureWorkflowCompleted", metav1.ConditionFalse, "ConfigureWorkflowFailed", "A Configure Pipeline has failed: create-database"),
				condition("Reconciled", metav1.ConditionFalse, "ConfigureWorkflowFailed", "Failing"),
			}

			ready, reconciling, stalled := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal("ConfigureWorkflowFailed"))
			Expect(stalled.Message).To(ContainSubstring("create-database"))
			Expect(stalled.ObservedGeneration).To(Equal(int64(3)))
			Expect(reconciling.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal("ConfigureWorkflowFailed"))
			Expect(ready.Message).To(Equal(stalled.Message))
			Expect(ready.ObservedGeneration).To(Equal(int64(3)))
		})
	})

	When("the configure workflow is still running", func() {
		It("is Reconciling", func() {
			conditions := withCondition(healthyRequestConditions(),
				condition("ConfigureWorkflowCompleted", metav1.ConditionFalse, "PipelinesInProgress", "Pipelines are still in progress"))

			_, reconciling, stalled := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("WorkflowRunning"))
			Expect(reconciling.Message).To(Equal("Waiting for the configure workflow to finish"))
			Expect(stalled.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	When("the Promise is not available", func() {
		It("is Reconciling", func() {
			conditions := withCondition(healthyRequestConditions(),
				condition("PromiseAvailable", metav1.ConditionFalse, "PromiseRequirementsNotInstalled", "Promise Requirements are not installed"))

			_, reconciling, _ := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("PromiseUnavailable"))
		})
	})

	When("some Works are failing", func() {
		It("is Stalled with the WorksSucceeded reason and message", func() {
			conditions := withCondition(healthyRequestConditions(),
				condition("WorksSucceeded", metav1.ConditionFalse, "WorksFailing", "Some works associated with this resource failed: [db]"))

			_, reconciling, stalled := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal("WorksFailing"))
			Expect(stalled.Message).To(Equal("Some works associated with this resource failed: [db]"))
			Expect(reconciling.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	When("some Works are misplaced", func() {
		It("is Stalled with the WorksSucceeded reason", func() {
			conditions := withCondition(healthyRequestConditions(),
				condition("WorksSucceeded", metav1.ConditionFalse, "WorksMisplaced", "Some works associated with this resource are misplaced: [db]"))

			_, _, stalled := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal("WorksMisplaced"))
		})
	})

	When("some Works were rejected", func() {
		It("is Stalled", func() {
			conditions := withCondition(healthyRequestConditions(),
				condition("Reconciled", metav1.ConditionFalse, "WorksRejected", "Rejected by destination worker-1"))

			_, reconciling, stalled := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal("WorksRejected"))
			Expect(reconciling.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	When("some Works are unscheduled", func() {
		It("is Stalled with a message that names the Works", func() {
			state := requestState(healthyRequestConditions())
			state.UnscheduledWorks = []string{"redis-a", "redis-b"}

			_, _, stalled := kstatus.ConditionsForRequest(state)

			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal("WorksUnscheduled"))
			Expect(stalled.Message).To(ContainSubstring("redis-a"))
			Expect(stalled.Message).To(ContainSubstring("redis-b"))
		})
	})

	When("the health checks are unhealthy", func() {
		It("is Stalled with the HealthChecksSucceeded reason", func() {
			conditions := withCondition(healthyRequestConditions(),
				condition("HealthChecksSucceeded", metav1.ConditionFalse, "Unhealthy", "Some records are unhealthy"))

			_, _, stalled := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal("Unhealthy"))
		})
	})

	When("the health checks are degraded", func() {
		It("is Stalled with the HealthChecksSucceeded reason", func() {
			conditions := withCondition(healthyRequestConditions(),
				condition("HealthChecksSucceeded", metav1.ConditionFalse, "Degraded", "Some records are degraded"))

			_, _, stalled := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal("Degraded"))
		})
	})

	When("the Works are pending", func() {
		It("is Reconciling", func() {
			conditions := withCondition(healthyRequestConditions(),
				condition("WorksSucceeded", metav1.ConditionUnknown, "WorksPending", "Some works associated with this resource are not ready: [db]"))

			_, reconciling, stalled := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("WorksPending"))
			Expect(stalled.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	When("WorksSucceeded is missing", func() {
		It("is Reconciling", func() {
			conditions := withoutCondition(healthyRequestConditions(), "WorksSucceeded")

			_, reconciling, _ := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("WorksPending"))
		})
	})

	When("Reconciled is Unknown", func() {
		It("is Reconciling with the Reconciled reason", func() {
			conditions := withCondition(healthyRequestConditions(),
				condition("Reconciled", metav1.ConditionUnknown, "WorksAwaitingDelivery", "Waiting for destination worker-1"))

			_, reconciling, _ := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("WorksAwaitingDelivery"))
		})
	})

	When("the health checks are waiting for records", func() {
		It("is Reconciling", func() {
			conditions := withCondition(healthyRequestConditions(),
				condition("HealthChecksSucceeded", metav1.ConditionUnknown, "WaitingForRecords", "Waiting for records"))

			_, reconciling, _ := kstatus.ConditionsForRequest(requestState(conditions))

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("WaitingForHealthRecords"))
		})
	})
})

var _ = Describe("ConditionsChanged", func() {
	var existing []metav1.Condition
	var ready, reconciling, stalled metav1.Condition

	BeforeEach(func() {
		ready, reconciling, stalled = kstatus.ConditionsForRequest(requestState(healthyRequestConditions()))
		existing = healthyRequestConditions()
		meta.SetStatusCondition(&existing, ready)
		meta.SetStatusCondition(&existing, reconciling)
		meta.SetStatusCondition(&existing, stalled)
	})

	It("is false when all three conditions are the same", func() {
		Expect(kstatus.ConditionsChanged(existing, ready, reconciling, stalled)).To(BeFalse())
	})

	It("is true when a condition is missing", func() {
		meta.RemoveStatusCondition(&existing, "Stalled")

		Expect(kstatus.ConditionsChanged(existing, ready, reconciling, stalled)).To(BeTrue())
	})

	It("is true when the status changes", func() {
		reconciling.Status = metav1.ConditionTrue

		Expect(kstatus.ConditionsChanged(existing, ready, reconciling, stalled)).To(BeTrue())
	})

	It("is true when the reason changes", func() {
		stalled.Reason = "WorksFailing"

		Expect(kstatus.ConditionsChanged(existing, ready, reconciling, stalled)).To(BeTrue())
	})

	It("is true when the message changes", func() {
		ready.Message = "Something else"

		Expect(kstatus.ConditionsChanged(existing, ready, reconciling, stalled)).To(BeTrue())
	})

	It("is true when the observedGeneration changes", func() {
		ready.ObservedGeneration = 4

		Expect(kstatus.ConditionsChanged(existing, ready, reconciling, stalled)).To(BeTrue())
	})
})
