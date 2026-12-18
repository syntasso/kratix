package steps

import (
	"encoding/json"
	"fmt"

	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ReadStatus returns obj's status.kratix.steps.
func ReadStatus(obj *unstructured.Unstructured) ([]platformv1alpha1.StepStatus, error) {
	raw, found, err := unstructured.NestedFieldNoCopy(obj.Object, "status", "kratix", "steps")
	if err != nil || !found {
		return nil, err
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var entries []platformv1alpha1.StepStatus
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("reading status.kratix.steps: %w", err)
	}
	return entries, nil
}
