package steps

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	hashLength    = 10
	maxNameLength = 63
)

func inputHash(obj *unstructured.Unstructured, step Step) (string, error) {
	input := map[string]any{"spec": obj.Object["spec"], "generation": obj.GetGeneration(), "step": step}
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
