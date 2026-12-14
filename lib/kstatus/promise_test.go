package kstatus_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/syntasso/kratix/lib/kstatus"
)

func healthyPromiseConditions() []metav1.Condition {
	return []metav1.Condition{
		condition("ConfigureWorkflowCompleted", metav1.ConditionTrue, "PipelinesExecutedSuccessfully", ""),
		condition("RequirementsFulfilled", metav1.ConditionTrue, "RequirementsInstalled", "Requirements fulfilled"),
		condition("WorksSucceeded", metav1.ConditionTrue, "WorksSucceeded", "All works associated with this promise are ready"),
		condition("Reconciled", metav1.ConditionTrue, "Reconciled", "Reconciled"),
		condition("Available", metav1.ConditionTrue, "PromiseAvailable", "Ready to fulfil resource requests"),
	}
}

func promiseState(conditions []metav1.Condition) kstatus.PromiseState {
	return kstatus.PromiseState{Generation: 2, ObservedGeneration: 2, Conditions: conditions}
}

var _ = Describe("ConditionsForPromise", func() {
	When("everything is good", func() {
		It("is Ready at the current generation and neither Reconciling nor Stalled", func() {
			ready, reconciling, stalled := kstatus.ConditionsForPromise(promiseState(healthyPromiseConditions()))

			Expect(ready.Type).To(Equal("Ready"))
			Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			Expect(ready.Reason).To(Equal("ReconciliationSucceeded"))
			Expect(ready.ObservedGeneration).To(Equal(int64(2)))
			Expect(reconciling.Type).To(Equal("Reconciling"))
			Expect(reconciling.Status).To(Equal(metav1.ConditionFalse))
			Expect(reconciling.Reason).To(Equal("ReconciliationSucceeded"))
			Expect(reconciling.Message).To(Equal("Reconciliation succeeded"))
			Expect(reconciling.ObservedGeneration).To(Equal(int64(2)))
			Expect(stalled.Type).To(Equal("Stalled"))
			Expect(stalled.Status).To(Equal(metav1.ConditionFalse))
			Expect(stalled.Reason).To(Equal("ReconciliationSucceeded"))
			Expect(stalled.Message).To(Equal("Reconciliation succeeded"))
			Expect(stalled.ObservedGeneration).To(Equal(int64(2)))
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
			conditions := withCondition(healthyPromiseConditions(), oldReady)

			ready, reconciling, stalled := kstatus.ConditionsForPromise(kstatus.PromiseState{
				Generation:         2,
				ObservedGeneration: 1,
				Conditions:         conditions,
			})

			Expect(ready).To(Equal(oldReady))
			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("LatestGenerationNotObserved"))
			Expect(stalled.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	When("reconciliation is paused", func() {
		It("is Reconciling, not Stalled", func() {
			conditions := withCondition(healthyPromiseConditions(),
				condition("Reconciled", metav1.ConditionUnknown, "PausedReconciliation", "Paused"))

			_, reconciling, stalled := kstatus.ConditionsForPromise(promiseState(conditions))

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("Paused"))
			Expect(stalled.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	When("the workflow is suspended", func() {
		It("is Reconciling", func() {
			conditions := withCondition(healthyPromiseConditions(),
				condition("Reconciled", metav1.ConditionUnknown, "WorkflowSuspended", "Suspended"))

			_, reconciling, _ := kstatus.ConditionsForPromise(promiseState(conditions))

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("WorkflowSuspended"))
		})
	})

	When("the configure workflow has failed", func() {
		It("is Stalled with a message that names the pipeline", func() {
			conditions := []metav1.Condition{
				condition("ConfigureWorkflowCompleted", metav1.ConditionFalse, "ConfigureWorkflowFailed", "A Configure Pipeline has failed: install-operator"),
				condition("Reconciled", metav1.ConditionFalse, "ConfigureWorkflowFailed", "Failing"),
			}

			ready, reconciling, stalled := kstatus.ConditionsForPromise(promiseState(conditions))

			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal("ConfigureWorkflowFailed"))
			Expect(stalled.Message).To(ContainSubstring("install-operator"))
			Expect(reconciling.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal("ConfigureWorkflowFailed"))
		})
	})

	When("the configure workflow is still running", func() {
		It("is Reconciling", func() {
			conditions := withCondition(healthyPromiseConditions(),
				condition("ConfigureWorkflowCompleted", metav1.ConditionFalse, "PipelinesInProgress", "Pipelines are still in progress"))

			_, reconciling, _ := kstatus.ConditionsForPromise(promiseState(conditions))

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("WorkflowRunning"))
		})
	})

	When("a required Promise is missing or at the wrong version", func() {
		It("is Stalled and not Ready", func() {
			conditions := withCondition(healthyPromiseConditions(),
				condition("RequirementsFulfilled", metav1.ConditionFalse, "RequirementsNotInstalled", "Requirements not fulfilled"))

			ready, reconciling, stalled := kstatus.ConditionsForPromise(promiseState(conditions))

			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal("RequirementsNotInstalled"))
			Expect(reconciling.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	When("a required Promise is installed but not yet available", func() {
		It("is Reconciling", func() {
			conditions := withCondition(healthyPromiseConditions(),
				condition("RequirementsFulfilled", metav1.ConditionFalse, "RequirementsNotAvailable", "Requirements not fulfilled"))

			_, reconciling, stalled := kstatus.ConditionsForPromise(promiseState(conditions))

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("RequirementsNotFulfilled"))
			Expect(stalled.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	When("some Works are failing", func() {
		It("is Stalled with the WorksSucceeded reason", func() {
			conditions := withCondition(healthyPromiseConditions(),
				condition("WorksSucceeded", metav1.ConditionFalse, "WorksFailing", "Some works associated with this promise failed: [operator]"))

			_, _, stalled := kstatus.ConditionsForPromise(promiseState(conditions))

			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal("WorksFailing"))
			Expect(stalled.Message).To(Equal("Some works associated with this promise failed: [operator]"))
		})
	})

	When("the Works are pending", func() {
		It("is Reconciling", func() {
			conditions := withCondition(healthyPromiseConditions(),
				condition("WorksSucceeded", metav1.ConditionUnknown, "WorksPending", "Some works associated with this promise are not ready: [operator]"))

			_, reconciling, _ := kstatus.ConditionsForPromise(promiseState(conditions))

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("WorksPending"))
		})
	})

	When("the Promise is not Available", func() {
		It("is Reconciling", func() {
			conditions := withCondition(healthyPromiseConditions(),
				condition("Available", metav1.ConditionFalse, "PromiseUnavailable", "Cannot fulfil resource requests"))

			_, reconciling, _ := kstatus.ConditionsForPromise(promiseState(conditions))

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("PromiseUnavailable"))
		})
	})

	When("Reconciled is not True yet", func() {
		It("is Reconciling even when an old WorksSucceeded is True", func() {
			conditions := withCondition(healthyPromiseConditions(),
				condition("Reconciled", metav1.ConditionUnknown, "WorkflowPending", "Pending"))

			ready, reconciling, _ := kstatus.ConditionsForPromise(promiseState(conditions))

			Expect(reconciling.Status).To(Equal(metav1.ConditionTrue))
			Expect(reconciling.Reason).To(Equal("WaitingForReconciliation"))
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	When("the spec changed while paused", func() {
		It("says Paused", func() {
			conditions := withCondition(healthyPromiseConditions(),
				condition("Reconciled", metav1.ConditionUnknown, "PausedReconciliation", "Paused"))

			_, reconciling, _ := kstatus.ConditionsForPromise(kstatus.PromiseState{
				Generation:         4,
				ObservedGeneration: 3,
				Conditions:         conditions,
			})

			Expect(reconciling.Reason).To(Equal("Paused"))
		})
	})
})
