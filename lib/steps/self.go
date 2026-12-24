package steps

import (
	"errors"
	"fmt"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utiljson "k8s.io/apimachinery/pkg/util/json"

	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/expressions"
)

const maxFailureMessageLength = 1024

// renderManifests fills the step's manifests from the request. When it can't, the manifests are nil and
// the state says what the step waits for, or why it failed. An error means the manifests can't be read at all.
func (b desiredStateBuilder) renderManifests(step platformv1.Step, statusesOfEarlierSteps []platformv1alpha1.StepStatus,
) ([]map[string]any, stepState, error) {
	neededStepsNotYetSucceeded := findNeededStepsNotYetSucceeded(step, statusesOfEarlierSteps)
	if len(neededStepsNotYetSucceeded) > 0 {
		return nil, stepState{phase: platformv1alpha1.StepPhasePending, message: waitingForMessage(neededStepsNotYetSucceeded)}, nil
	}

	render := unescapeOnly
	if b.requestSelfType != nil {
		// One renderer for the whole step, as its manifests share the limits.
		render = b.requestSelfType.NewRenderer(b.obj.Object).Render
	}

	var rendered []map[string]any
	var waitingMessage string
	var failures []error
	for i, manifest := range step.Manifests {
		var object map[string]any
		// utiljson keeps whole numbers as int64, as unstructured objects expect.
		if err := utiljson.Unmarshal(manifest.Raw, &object); err != nil {
			return nil, stepState{}, fmt.Errorf("step %q: reading manifest: %w", step.ID, err)
		}
		filled, err := render(object)
		if err == nil {
			err = checkIdentity(filled)
		}
		var waiting expressions.WaitingError
		switch {
		case errors.As(err, &waiting):
			if waitingMessage == "" {
				waitingMessage = waiting.Error()
			}
		case err != nil:
			failures = append(failures, fmt.Errorf("manifests[%d]: %w", i, err))
		}
		rendered = append(rendered, filled)
	}

	if len(failures) > 0 {
		return nil, stepState{phase: platformv1alpha1.StepPhaseFailed, message: shorten(errors.Join(failures...).Error())}, nil
	}
	if waitingMessage != "" {
		return nil, stepState{phase: platformv1alpha1.StepPhasePending, message: waitingMessage}, nil
	}
	// A manifests step has succeeded as soon as its Work is written.
	return rendered, stepState{phase: platformv1alpha1.StepPhaseSucceeded, readyToStart: true}, nil
}

// CheckRequestManifests type-checks the expressions in a Promise's manifests steps for its requests, without
// evaluating any.
func CheckRequestManifests(promise *platformv1alpha1.Promise, requestSteps []platformv1.Step) error {
	selfType, err := buildRequestSelfType(promise)
	if err != nil {
		return err
	}
	var problems []error
	for _, step := range requestSteps {
		for i, manifest := range step.Manifests {
			var object map[string]any
			err := utiljson.Unmarshal(manifest.Raw, &object)
			if err == nil {
				err = selfType.Check(object)
			}
			if err != nil {
				problems = append(problems, fmt.Errorf("step %q: manifests[%d]: %w", step.ID, i, err))
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return errors.New(shorten(errors.Join(problems...).Error()))
}

// unescapeOnly is for a Promise's own manifests, whose expressions aren't evaluated yet.
func unescapeOnly(manifest map[string]any) (map[string]any, error) {
	unescaped, _ := expressions.UnescapeLiterals(manifest).(map[string]any)
	return unescaped, nil
}

// checkIdentity catches values that would only fail at the Destination. A field can be left out, as a List
// has no name.
func checkIdentity(manifest map[string]any) error {
	for _, path := range [][]string{{"apiVersion"}, {"kind"}, {"metadata", "name"}} {
		value, found, err := unstructured.NestedFieldNoCopy(manifest, path...)
		if err != nil {
			return err
		}
		if text, isText := value.(string); found && (!isText || text == "") {
			return fmt.Errorf("%s must be text and not empty", strings.Join(path, "."))
		}
	}
	return nil
}

func shorten(message string) string {
	const ending = "..."
	if len(message) <= maxFailureMessageLength {
		return message
	}
	return strings.ToValidUTF8(message[:maxFailureMessageLength-len(ending)], "") + ending
}

// buildRequestSelfType reads the storage version's schema, as that is the version Kratix reads requests in.
func buildRequestSelfType(promise *platformv1alpha1.Promise) (*expressions.SelfType, error) {
	gvk, crd, err := promise.GetAPI()
	if err != nil {
		return nil, err
	}
	var schema *apiextensionsv1.JSONSchemaProps
	for _, version := range crd.Spec.Versions {
		if version.Name == gvk.Version && version.Schema != nil {
			schema = version.Schema.OpenAPIV3Schema
		}
	}
	return expressions.NewSelfType(schema, crd.Spec.Scope == apiextensionsv1.NamespaceScoped)
}
