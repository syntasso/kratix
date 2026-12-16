package steps

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	hashLength    = 10
	maxNameLength = 63
)

func inputHash(obj *unstructured.Unstructured, step Step, action platformv1alpha1.Action) (string, error) {
	input := map[string]any{"spec": obj.Object["spec"], "generation": obj.GetGeneration(), "step": step}
	// Configure leaves it out, so its hash matches the one requests already record in status.
	if action != platformv1alpha1.WorkflowActionConfigure {
		input["action"] = action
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
