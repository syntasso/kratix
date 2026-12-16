package steps

import (
	"encoding/json"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type Phase string

const (
	PhasePending   Phase = "Pending"
	PhaseRunning   Phase = "Running"
	PhaseSucceeded Phase = "Succeeded"
	PhaseFailed    Phase = "Failed"
)

// StepStatus is one entry of the request's status.kratix.steps.
type StepStatus struct {
	ID                 string      `json:"id"`
	Hash               string      `json:"hash"`
	Job                string      `json:"job"`
	Phase              Phase       `json:"phase"`
	Message            string      `json:"message,omitempty"`
	LastTransitionTime metav1.Time `json:"lastTransitionTime"`
}

func (s StepStatus) hasFinished() bool {
	return s.Phase == PhaseSucceeded || s.Phase == PhaseFailed
}

// ReadStatus returns the request's status.kratix.steps.
func ReadStatus(request *unstructured.Unstructured) ([]StepStatus, error) {
	raw, found, err := unstructured.NestedFieldNoCopy(request.Object, "status", "kratix", "steps")
	if err != nil || !found {
		return nil, err
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var entries []StepStatus
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("reading status.kratix.steps: %w", err)
	}
	return entries, nil
}
