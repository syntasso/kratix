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

func inputHash(request *unstructured.Unstructured, step Step) (string, error) {
	input, err := json.Marshal(map[string]any{
		"spec": request.Object["spec"], "generation": request.GetGeneration(), "step": step,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(input)
	return hex.EncodeToString(sum[:])[:hashLength], nil
}

// jobName shortens the request and step part, never the hash, so the name always says which input it ran.
func jobName(requestName, stepID, hash string) string {
	prefix := requestName + "-" + stepID
	if limit := maxNameLength - len(hash) - 1; len(prefix) > limit {
		prefix = strings.TrimRight(prefix[:limit], "-.")
	}
	return prefix + "-" + hash
}
