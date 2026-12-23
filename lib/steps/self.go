package steps

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/yaml"

	"github.com/syntasso/kratix/api/conversion"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/config/crd/bases"
	"github.com/syntasso/kratix/lib/expressions"
)

const maxFailureMessageLength = 1024

// renderManifests fills the step's manifests from the request, or from the Promise for its own steps. When it can't, the manifests are nil and
// the state says what the step waits for, or why it failed. An error means the manifests can't be read at all.
func (b desiredStateBuilder) renderManifests(step platformv1.Step, statusesOfEarlierSteps []platformv1alpha1.StepStatus,
) ([]map[string]any, stepState, error) {
	neededStepsNotYetSucceeded := findNeededStepsNotYetSucceeded(step, statusesOfEarlierSteps)
	if len(neededStepsNotYetSucceeded) > 0 {
		return nil, stepState{phase: platformv1alpha1.StepPhasePending, message: waitingForMessage(neededStepsNotYetSucceeded)}, nil
	}

	// One renderer for the whole step, as its manifests share the limits.
	renderer := b.selfType.NewRenderer(b.self)

	var rendered []map[string]any
	var waitingMessage string
	var failures []error
	for i, manifest := range step.Manifests {
		var object map[string]any
		// utiljson keeps whole numbers as int64, as unstructured objects expect.
		if err := utiljson.Unmarshal(manifest.Raw, &object); err != nil {
			return nil, stepState{}, fmt.Errorf("step %q: reading manifest: %w", step.ID, err)
		}
		filled, err := renderer.Render(object)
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

// CheckManifests type-checks the expressions in the manifests steps of the Promise's workflowType, without
// evaluating any.
func CheckManifests(promise *platformv1alpha1.Promise, workflowType platformv1alpha1.Type, workflowSteps []platformv1.Step) error {
	selfType, err := selfTypeFor(promise, workflowType)
	if err != nil {
		return err
	}
	var problems []error
	for _, step := range workflowSteps {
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

func selfTypeFor(promise *platformv1alpha1.Promise, workflowType platformv1alpha1.Type) (*expressions.SelfType, error) {
	if workflowType == platformv1alpha1.WorkflowTypePromise {
		return promiseSelfType()
	}
	return buildRequestSelfType(promise)
}

// selfFor gives the Promise's own steps the Promise in its v1 form, as that is how its author wrote it.
func selfFor(workflowSteps WorkflowSteps, obj *unstructured.Unstructured) (map[string]any, error) {
	if workflowSteps.WorkflowType != platformv1alpha1.WorkflowTypePromise {
		return obj.Object, nil
	}
	v1Promise, err := conversion.PromiseAsV1(workflowSteps.Promise)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(v1Promise)
	if err != nil {
		return nil, err
	}
	var self map[string]any
	if err := utiljson.Unmarshal(data, &self); err != nil {
		return nil, err
	}
	return self, nil
}

// promiseSelfType is built once, as every Promise has the same schema.
var promiseSelfType = sync.OnceValues(func() (*expressions.SelfType, error) {
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(bases.PromiseCRD, &crd); err != nil {
		return nil, fmt.Errorf("reading the Promise CRD: %w", err)
	}
	for _, version := range crd.Spec.Versions {
		if version.Name == platformv1.SchemeGroupVersion.Version {
			return expressions.NewSelfType(version.Schema.OpenAPIV3Schema, false)
		}
	}
	return nil, errors.New("the Promise CRD has no v1 version")
})

// buildRequestSelfType reads the storage version's schema, as that is the version Kratix reads requests in. It
// takes the API from the v1 spec, like the steps, as promise.Spec can be from the older revision a request uses.
func buildRequestSelfType(promise *platformv1alpha1.Promise) (*expressions.SelfType, error) {
	v1Spec, err := conversion.V1SpecFromAnnotation(promise)
	if err != nil {
		return nil, err
	}
	writtenPromise := platformv1alpha1.Promise{Spec: platformv1alpha1.PromiseSpec{API: v1Spec.API}}
	gvk, crd, err := writtenPromise.GetAPI()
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
