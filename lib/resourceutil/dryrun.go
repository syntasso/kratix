package resourceutil

import (
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/telemetry"
)

// MergeDryRunLabels overlays request labels without changing ownership or triggering reconciliation.
func MergeDryRunLabels(current, proposed map[string]string) map[string]string {
	for key, value := range proposed {
		switch key {
		case v1alpha1.PromiseNameLabel, v1alpha1.DryRunLabel, v1alpha1.DryRunOwnerLabel, v1alpha1.DryRunOwnerNamespaceLabel,
			PauseReconciliationLabel, ManualReconciliationLabel, WorkflowRunFromStartLabel, v1alpha1.WorkflowSuspendedLabel:
			continue
		}
		if current == nil {
			current = make(map[string]string)
		}
		current[key] = value
	}
	return current
}

// MergeDryRunAnnotations overlays request annotations without copying lookup or tracing state.
func MergeDryRunAnnotations(current, proposed map[string]string) map[string]string {
	for key, value := range proposed {
		switch key {
		case v1alpha1.DryRunResourceNameAnnotation, v1alpha1.DryRunResourceNamespaceAnnotation,
			telemetry.TraceParentAnnotation, telemetry.TraceStateAnnotation, telemetry.TraceTimestampAnnotation, telemetry.TraceGenerationAnnotation:
			continue
		}
		if current == nil {
			current = make(map[string]string)
		}
		current[key] = value
	}
	return current
}
