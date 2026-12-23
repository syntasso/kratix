package steps

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	hashLength    = 10
	maxNameLength = 63
)

func inputHash(obj *unstructured.Unstructured, step platformv1.Step, action platformv1alpha1.Action,
	hashesOfNeededSteps map[string]string,
) (string, error) {
	input := map[string]any{
		"name":       obj.GetName(),
		"namespace":  obj.GetNamespace(),
		"spec":       obj.Object["spec"],
		"generation": obj.GetGeneration(),
		"step":       step,
		"action":     action,
	}
	if len(hashesOfNeededSteps) > 0 {
		input["hashesOfNeededSteps"] = hashesOfNeededSteps
	}
	data, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:hashLength], nil
}

// manifestsStepHash covers everything its Work is built from, so it changes whenever the Work does.
// renderedManifests is nil when the step has no Work to write.
func manifestsStepHash(workflowSteps WorkflowSteps, step platformv1.Step, obj *unstructured.Unstructured,
	renderedManifests []map[string]any, hashesOfNeededSteps map[string]string,
) (string, error) {
	input := map[string]any{
		"name":                 obj.GetName(),
		"namespace":            obj.GetNamespace(),
		"step":                 step,
		"destinationSelectors": workflowSteps.Promise.Spec.DestinationSelectors,
		"renderedManifests":    renderedManifests,
	}
	if len(hashesOfNeededSteps) > 0 {
		input["hashesOfNeededSteps"] = hashesOfNeededSteps
	}
	data, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:hashLength], nil
}

// jobName shortens the object and step part, never the hash, so the name always says which input it ran.
func jobName(objName, stepID, hash string) string {
	prefix := objName + "-" + stepID
	if limit := maxNameLength - len(hash) - 1; len(prefix) > limit {
		prefix = strings.TrimRight(prefix[:limit], "-.")
	}
	return prefix + "-" + hash
}
