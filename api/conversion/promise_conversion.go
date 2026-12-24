// Package conversion converts Promises between v1alpha1 and v1. It lives outside the
// API packages so that v1 can reuse the v1alpha1 types without an import cycle.
package conversion

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/go-logr/logr"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/expressions"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	webhookconversion "sigs.k8s.io/controller-runtime/pkg/webhook/conversion"
)

const dependenciesStepID = "dependencies"

// NewPromiseConverter converts Promises through v1, for the conversion webhook.
func NewPromiseConverter() func(*runtime.Scheme) (webhookconversion.Converter, error) {
	return webhookconversion.NewHubSpokeConverter(&platformv1.Promise{},
		webhookconversion.NewSpokeConverter(&platformv1alpha1.Promise{},
			func(_ context.Context, src *platformv1.Promise, dst *platformv1alpha1.Promise) error {
				return promiseFromV1(src, dst)
			},
			func(_ context.Context, src *platformv1alpha1.Promise, dst *platformv1.Promise) error {
				return promiseToV1(src, dst)
			},
		),
	)
}

// PromiseAsV1 returns the Promise in its v1 form, as the API server gives it to clients that read v1.
func PromiseAsV1(promise *platformv1alpha1.Promise) (*platformv1.Promise, error) {
	v1Promise := &platformv1.Promise{TypeMeta: metav1.TypeMeta{APIVersion: platformv1.SchemeGroupVersion.String(), Kind: "Promise"}}
	if err := promiseToV1(promise, v1Promise); err != nil {
		return nil, err
	}
	return v1Promise, nil
}

func promiseToV1(src *platformv1alpha1.Promise, dst *platformv1.Promise) error {
	spec, err := v1SpecOf(src)
	if err != nil {
		return err
	}

	dst.ObjectMeta = *src.ObjectMeta.DeepCopy()
	delete(dst.Annotations, platformv1alpha1.V1SpecAnnotation)
	dst.Spec = spec
	dst.Status = *src.Status.DeepCopy()
	return nil
}

// promiseFromV1 also keeps the whole v1 spec in an annotation, as v1alpha1 cannot hold all of it.
func promiseFromV1(src *platformv1.Promise, dst *platformv1alpha1.Promise) error {
	encodedV1Spec, err := encodeV1Spec(src.Spec)
	if err != nil {
		return err
	}
	spec, err := V1alpha1SpecFromV1(src.Spec)
	if err != nil {
		return err
	}

	dst.ObjectMeta = *src.ObjectMeta.DeepCopy()
	if dst.Annotations == nil {
		dst.Annotations = map[string]string{}
	}
	dst.Annotations[platformv1alpha1.V1SpecAnnotation] = encodedV1Spec
	dst.Spec = spec
	dst.Status = *src.Status.DeepCopy()
	return nil
}

// v1SpecOf prefers the annotation, so a Promise written as v1 reads back exactly as written.
func v1SpecOf(p *platformv1alpha1.Promise) (platformv1.PromiseSpec, error) {
	encodedV1Spec, hasV1SpecAnnotation := p.Annotations[platformv1alpha1.V1SpecAnnotation]
	if hasV1SpecAnnotation {
		spec, err := decodeV1Spec(encodedV1Spec)
		if err == nil {
			return spec, nil
		}
	}
	return v1SpecFromV1alpha1(p.Spec)
}

// V1SpecFromAnnotation returns the v1 spec of a Promise written as v1.
func V1SpecFromAnnotation(p *platformv1alpha1.Promise) (platformv1.PromiseSpec, error) {
	encodedV1Spec, ok := p.Annotations[platformv1alpha1.V1SpecAnnotation]
	if !ok {
		return platformv1.PromiseSpec{}, fmt.Errorf("promise has no %s annotation", platformv1alpha1.V1SpecAnnotation)
	}
	spec, err := decodeV1Spec(encodedV1Spec)
	if err != nil {
		return platformv1.PromiseSpec{}, fmt.Errorf("decoding %s annotation: %w", platformv1alpha1.V1SpecAnnotation, err)
	}
	return spec, nil
}

func v1SpecFromV1alpha1(spec platformv1alpha1.PromiseSpec) (platformv1.PromiseSpec, error) {
	v1Spec := platformv1.PromiseSpec{API: spec.API.DeepCopy()}

	for _, selector := range spec.DestinationSelectors {
		v1Spec.DestinationSelectors = append(v1Spec.DestinationSelectors, platformv1.DestinationSelector{
			MatchLabels: copyMap(selector.MatchLabels),
		})
	}

	for _, required := range spec.RequiredPromises {
		v1Required := platformv1.RequiredPromise{Name: required.Name}
		if required.Version != "" {
			v1Required.Version = &platformv1.VersionRule{Matches: []string{exactVersionPattern(required.Version)}}
		}
		v1Spec.RequiredPromises = append(v1Spec.RequiredPromises, v1Required)
	}

	config := spec.Workflows.Config
	v1Spec.Promise = platformv1.StepsSpec{
		StepDefaults: stepDefaultsFromConfig(config, config.Promise),
		DryRun:       dryRunFromConfig(config.DryRun),
	}
	v1Spec.Resource = platformv1.StepsSpec{
		StepDefaults: stepDefaultsFromConfig(config, config.Resource),
		DryRun:       dryRunFromConfig(config.DryRun),
	}

	if len(spec.Dependencies) > 0 {
		var manifests []runtime.RawExtension
		for _, dependency := range spec.Dependencies {
			raw, err := json.Marshal(expressions.EscapeLiterals(dependency.Object))
			if err != nil {
				return platformv1.PromiseSpec{}, fmt.Errorf("converting dependencies: %w", err)
			}
			manifests = append(manifests, runtime.RawExtension{Raw: raw})
		}
		v1Spec.Promise.Steps = append(v1Spec.Promise.Steps, platformv1.Step{ID: dependenciesStepID, Manifests: manifests})
	}

	promiseSteps, err := stepsFromWorkflows(spec.Workflows.Promise)
	if err != nil {
		return platformv1.PromiseSpec{}, fmt.Errorf("converting promise workflows: %w", err)
	}
	v1Spec.Promise.Steps = append(v1Spec.Promise.Steps, promiseSteps...)

	resourceSteps, err := stepsFromWorkflows(spec.Workflows.Resource)
	if err != nil {
		return platformv1.PromiseSpec{}, fmt.Errorf("converting resource workflows: %w", err)
	}
	v1Spec.Resource.Steps = resourceSteps
	return v1Spec, nil
}

// V1alpha1SpecFromV1 gives the v1alpha1 spec a Promise written as v1 is stored with.
func V1alpha1SpecFromV1(spec platformv1.PromiseSpec) (platformv1alpha1.PromiseSpec, error) {
	v1alpha1Spec := platformv1alpha1.PromiseSpec{API: spec.API.DeepCopy()}

	for _, selector := range spec.DestinationSelectors {
		v1alpha1Spec.DestinationSelectors = append(v1alpha1Spec.DestinationSelectors, platformv1alpha1.PromiseScheduling{
			MatchLabels: copyMap(selector.MatchLabels),
		})
	}

	for i, required := range spec.RequiredPromises {
		version, err := exactVersionFromRule(required.Version)
		if err != nil {
			return platformv1alpha1.PromiseSpec{}, fmt.Errorf("requiredPromises[%d] (%s): %w", i, required.Name, err)
		}
		v1alpha1Spec.RequiredPromises = append(v1alpha1Spec.RequiredPromises, platformv1alpha1.RequiredPromise{Name: required.Name, Version: version})
	}

	v1alpha1Spec.Workflows.Config = configFromV1(spec.Promise, spec.Resource)

	for _, step := range spec.Promise.Steps {
		for _, manifest := range step.Manifests {
			var object map[string]any
			// utiljson keeps whole numbers as int64, as unstructured objects expect.
			if err := utiljson.Unmarshal(manifest.Raw, &object); err != nil {
				return platformv1alpha1.PromiseSpec{}, fmt.Errorf("step %q: reading manifest: %w", step.ID, err)
			}
			// v1alpha1 has no expressions, so it needs no escapes.
			object, _ = expressions.UnescapeLiterals(object).(map[string]any)
			v1alpha1Spec.Dependencies = append(v1alpha1Spec.Dependencies, platformv1alpha1.Dependency{Unstructured: unstructured.Unstructured{Object: object}})
		}
	}

	var err error
	if v1alpha1Spec.Workflows.Promise, err = workflowsFromSteps(spec.Promise.Steps); err != nil {
		return platformv1alpha1.PromiseSpec{}, err
	}
	if v1alpha1Spec.Workflows.Resource, err = workflowsFromSteps(spec.Resource.Steps); err != nil {
		return platformv1alpha1.PromiseSpec{}, err
	}
	return v1alpha1Spec, nil
}

func exactVersionPattern(version string) string {
	return "^" + regexp.QuoteMeta(version) + "$"
}

func exactVersionFromRule(rule *platformv1.VersionRule) (string, error) {
	if rule == nil || (len(rule.Ranges) == 0 && len(rule.Matches) == 0) {
		return "", nil
	}
	if len(rule.Ranges) == 0 && len(rule.Matches) == 1 {
		pattern := rule.Matches[0]
		if strings.HasPrefix(pattern, "^") && strings.HasSuffix(pattern, "$") && len(pattern) > 2 {
			version := unquoteMeta(pattern[1 : len(pattern)-1])
			if exactVersionPattern(version) == pattern {
				return version, nil
			}
		}
	}
	return "", fmt.Errorf("version can only be one exact version, written as matches: [%q]", exactVersionPattern("<version>"))
}

func unquoteMeta(quoted string) string {
	var unquoted strings.Builder
	escaped := false
	for _, r := range quoted {
		if r == '\\' && !escaped {
			escaped = true
			continue
		}
		escaped = false
		unquoted.WriteRune(r)
	}
	return unquoted.String()
}

func stepDefaultsFromConfig(config platformv1alpha1.WorkflowConfig, typeConfig *platformv1alpha1.WorkflowTypeConfig) *platformv1.StepDefaults {
	namespace := config.PipelineNamespace
	if typeConfig != nil && typeConfig.PipelineNamespace != "" {
		namespace = typeConfig.PipelineNamespace
	}
	if namespace == "" && config.ReconciliationInterval == nil {
		return nil
	}
	return &platformv1.StepDefaults{Pipeline: &platformv1.PipelineDefaults{
		Namespace:              namespace,
		ReconciliationInterval: config.ReconciliationInterval.DeepCopy(),
	}}
}

func dryRunFromConfig(dryRun *platformv1alpha1.DryRunWorkflowConfig) *platformv1.DryRunConfig {
	if dryRun == nil {
		return nil
	}
	return &platformv1.DryRunConfig{Supported: dryRun.Supported, Namespace: dryRun.PipelineNamespace}
}

func pipelineDefaults(spec platformv1.StepsSpec) platformv1.PipelineDefaults {
	if spec.StepDefaults == nil || spec.StepDefaults.Pipeline == nil {
		return platformv1.PipelineDefaults{}
	}
	return *spec.StepDefaults.Pipeline
}

// configFromV1 keeps only what v1alpha1 can hold: a namespace per side, and one
// reconciliation interval and dry-run setting, taken from resource.
func configFromV1(promise, resource platformv1.StepsSpec) platformv1alpha1.WorkflowConfig {
	promiseDefaults, resourceDefaults := pipelineDefaults(promise), pipelineDefaults(resource)

	config := platformv1alpha1.WorkflowConfig{ReconciliationInterval: resourceDefaults.ReconciliationInterval.DeepCopy()}
	if promiseDefaults.Namespace == resourceDefaults.Namespace {
		config.PipelineNamespace = resourceDefaults.Namespace
	} else {
		if promiseDefaults.Namespace != "" {
			config.Promise = &platformv1alpha1.WorkflowTypeConfig{PipelineNamespace: promiseDefaults.Namespace}
		}
		if resourceDefaults.Namespace != "" {
			config.Resource = &platformv1alpha1.WorkflowTypeConfig{PipelineNamespace: resourceDefaults.Namespace}
		}
	}
	if resource.DryRun != nil {
		config.DryRun = &platformv1alpha1.DryRunWorkflowConfig{Supported: resource.DryRun.Supported, PipelineNamespace: resource.DryRun.Namespace}
	}
	return config
}

func stepsFromWorkflows(triggers platformv1alpha1.WorkflowTriggers) ([]platformv1.Step, error) {
	var steps []platformv1.Step
	for i, pipeline := range triggers.Configure {
		spec, metadata, err := pipelineFromUnstructured(pipeline)
		if err != nil {
			return nil, err
		}
		step := platformv1.Step{
			ID:       pipeline.GetName(),
			Pipeline: &platformv1.PipelineStep{Metadata: metadata, Configure: spec},
		}
		if i > 0 {
			step.Needs = []string{triggers.Configure[i-1].GetName()}
		}
		steps = append(steps, step)
	}

	for _, pipeline := range triggers.Delete {
		spec, metadata, err := pipelineFromUnstructured(pipeline)
		if err != nil {
			return nil, err
		}
		if step := configureStepWithoutDelete(steps, pipeline.GetName()); step != nil {
			step.Pipeline.Delete = spec
			continue
		}
		steps = append(steps, platformv1.Step{
			ID:       pipeline.GetName(),
			Pipeline: &platformv1.PipelineStep{Metadata: metadata, Delete: spec},
		})
	}
	return steps, nil
}

func configureStepWithoutDelete(steps []platformv1.Step, id string) *platformv1.Step {
	for i := range steps {
		pipeline := steps[i].Pipeline
		if steps[i].ID == id && pipeline != nil && pipeline.Configure != nil && pipeline.Delete == nil {
			return &steps[i]
		}
	}
	return nil
}

func pipelineFromUnstructured(pipeline unstructured.Unstructured) (*platformv1alpha1.PipelineSpec, *platformv1.PipelineMetadata, error) {
	// Checks the pipeline the same way the controllers read it.
	if _, err := platformv1alpha1.PipelinesFromUnstructured([]unstructured.Unstructured{pipeline}, logr.Discard()); err != nil {
		return nil, nil, err
	}

	// Read from the unstructured object, not the typed Pipeline, so fields that
	// were left out stay left out.
	spec := &platformv1alpha1.PipelineSpec{}
	if err := convertJSON(pipeline.Object["spec"], spec); err != nil {
		return nil, nil, fmt.Errorf("pipeline %q: %w", pipeline.GetName(), err)
	}

	var metadata *platformv1.PipelineMetadata
	if len(pipeline.GetLabels()) > 0 || len(pipeline.GetAnnotations()) > 0 {
		metadata = &platformv1.PipelineMetadata{Labels: pipeline.GetLabels(), Annotations: pipeline.GetAnnotations()}
	}
	return spec, metadata, nil
}

func workflowsFromSteps(steps []platformv1.Step) (platformv1alpha1.WorkflowTriggers, error) {
	var triggers platformv1alpha1.WorkflowTriggers
	for _, step := range stepsInV1alpha1Order(steps) {
		if step.Pipeline == nil {
			continue
		}
		if step.Pipeline.Configure != nil {
			pipeline, err := pipelineToUnstructured(step.ID, step.Pipeline.Metadata, step.Pipeline.Configure)
			if err != nil {
				return platformv1alpha1.WorkflowTriggers{}, err
			}
			triggers.Configure = append(triggers.Configure, pipeline)
		}
		if step.Pipeline.Delete != nil {
			pipeline, err := pipelineToUnstructured(step.ID, step.Pipeline.Metadata, step.Pipeline.Delete)
			if err != nil {
				return platformv1alpha1.WorkflowTriggers{}, err
			}
			triggers.Delete = append(triggers.Delete, pipeline)
		}
	}
	return triggers, nil
}

func stepsInV1alpha1Order(steps []platformv1.Step) []platformv1.Step {
	var orderedSteps []platformv1.Step
	alreadyOrderedStepIDs := map[string]bool{}
	for range steps {
		nextStep, found := findFirstStepWithAllNeedsAlreadyOrdered(steps, alreadyOrderedStepIDs)
		if !found {
			return append(orderedSteps, stepsNotYetOrdered(steps, alreadyOrderedStepIDs)...)
		}
		orderedSteps = append(orderedSteps, nextStep)
		alreadyOrderedStepIDs[nextStep.ID] = true
	}
	return orderedSteps
}

func findFirstStepWithAllNeedsAlreadyOrdered(
	steps []platformv1.Step, alreadyOrderedStepIDs map[string]bool,
) (platformv1.Step, bool) {
	for _, step := range steps {
		if alreadyOrderedStepIDs[step.ID] {
			continue
		}
		if allNeedsAlreadyOrdered(step, alreadyOrderedStepIDs) {
			return step, true
		}
	}
	return platformv1.Step{}, false
}

// A step can go next in the list when either:
//  1. it has no needs, or
//  2. every step it needs is already in the list.
func allNeedsAlreadyOrdered(step platformv1.Step, alreadyOrderedStepIDs map[string]bool) bool {
	for _, neededID := range step.Needs {
		if !alreadyOrderedStepIDs[neededID] {
			return false
		}
	}
	return true
}

func stepsNotYetOrdered(steps []platformv1.Step, alreadyOrderedStepIDs map[string]bool) []platformv1.Step {
	var notYetOrdered []platformv1.Step
	for _, step := range steps {
		if !alreadyOrderedStepIDs[step.ID] {
			notYetOrdered = append(notYetOrdered, step)
		}
	}
	return notYetOrdered
}

func pipelineToUnstructured(id string, metadata *platformv1.PipelineMetadata, spec *platformv1alpha1.PipelineSpec) (unstructured.Unstructured, error) {
	specObject, err := runtime.DefaultUnstructuredConverter.ToUnstructured(spec)
	if err != nil {
		return unstructured.Unstructured{}, fmt.Errorf("step %q: %w", id, err)
	}
	// jobOptions and rbac are structs, not pointers, so they come out as {} when not set.
	// Dropping them gives back a pipeline written without them as it was written.
	for _, field := range []string{"jobOptions", "rbac"} {
		if value, ok := specObject[field].(map[string]any); ok && len(value) == 0 {
			delete(specObject, field)
		}
	}

	pipeline := unstructured.Unstructured{Object: map[string]any{
		"apiVersion": platformv1alpha1.GroupVersion.String(),
		"kind":       "Pipeline",
		"metadata":   map[string]any{"name": id},
		"spec":       specObject,
	}}
	if metadata != nil {
		if len(metadata.Labels) > 0 {
			pipeline.SetLabels(metadata.Labels)
		}
		if len(metadata.Annotations) > 0 {
			pipeline.SetAnnotations(metadata.Annotations)
		}
	}
	return pipeline, nil
}

func convertJSON(from, to any) error {
	data, err := json.Marshal(from)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, to)
}

func copyMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func encodeV1Spec(spec platformv1.PromiseSpec) (string, error) {
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}

	var compressedSpec bytes.Buffer
	gzipWriter := gzip.NewWriter(&compressedSpec)
	if _, err := gzipWriter.Write(specJSON); err != nil {
		return "", err
	}
	if err := gzipWriter.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(compressedSpec.Bytes()), nil
}

func decodeV1Spec(encodedV1Spec string) (platformv1.PromiseSpec, error) {
	compressedSpec, err := base64.StdEncoding.DecodeString(encodedV1Spec)
	if err != nil {
		return platformv1.PromiseSpec{}, err
	}

	gzipReader, err := gzip.NewReader(bytes.NewReader(compressedSpec))
	if err != nil {
		return platformv1.PromiseSpec{}, err
	}
	specJSON, err := io.ReadAll(gzipReader)
	if err != nil {
		return platformv1.PromiseSpec{}, err
	}

	var v1Spec platformv1.PromiseSpec
	if err := json.Unmarshal(specJSON, &v1Spec); err != nil {
		return platformv1.PromiseSpec{}, err
	}
	return v1Spec, nil
}
