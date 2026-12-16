package v1alpha1

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/go-logr/logr"
	platformv1 "github.com/syntasso/kratix/api/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/controller-runtime/pkg/conversion"
)

const dependenciesStepID = "dependencies"

func (p *Promise) ConvertTo(hub conversion.Hub) error {
	v1Promise := hub.(*platformv1.Promise)
	spec, err := p.v1Spec()
	if err != nil {
		return err
	}
	var status platformv1.PromiseStatus
	if err := convertJSON(&p.Status, &status); err != nil {
		return fmt.Errorf("converting status: %w", err)
	}

	v1Promise.ObjectMeta = *p.ObjectMeta.DeepCopy()
	delete(v1Promise.Annotations, V1SpecAnnotation)
	v1Promise.Spec = spec
	v1Promise.Status = status
	return nil
}

func (p *Promise) ConvertFrom(hub conversion.Hub) error {
	v1Promise := hub.(*platformv1.Promise)
	encodedV1Spec, err := encodeV1Spec(v1Promise.Spec)
	if err != nil {
		return err
	}
	spec, err := V1alpha1SpecFromV1(v1Promise.Spec)
	if err != nil {
		return err
	}
	var status PromiseStatus
	if err := convertJSON(&v1Promise.Status, &status); err != nil {
		return fmt.Errorf("converting status: %w", err)
	}

	p.ObjectMeta = *v1Promise.ObjectMeta.DeepCopy()
	if p.Annotations == nil {
		p.Annotations = map[string]string{}
	}
	p.Annotations[V1SpecAnnotation] = encodedV1Spec
	p.Spec = spec
	p.Status = status
	return nil
}

// v1Spec prefers the annotation, so a Promise written as v1 reads back exactly as written.
func (p *Promise) v1Spec() (platformv1.PromiseSpec, error) {
	encodedV1Spec, hasV1SpecAnnotation := p.Annotations[V1SpecAnnotation]
	if hasV1SpecAnnotation {
		v1Spec, err := decodeV1Spec(encodedV1Spec)
		if err == nil {
			return v1Spec, nil
		}
	}
	return v1SpecFromV1alpha1(p.Spec)
}

// V1SpecFromAnnotation returns the v1 spec of a Promise written as v1.
func (p *Promise) V1SpecFromAnnotation() (platformv1.PromiseSpec, error) {
	encodedV1Spec, ok := p.Annotations[V1SpecAnnotation]
	if !ok {
		return platformv1.PromiseSpec{}, fmt.Errorf("promise has no %s annotation", V1SpecAnnotation)
	}
	spec, err := decodeV1Spec(encodedV1Spec)
	if err != nil {
		return platformv1.PromiseSpec{}, fmt.Errorf("decoding %s annotation: %w", V1SpecAnnotation, err)
	}
	return spec, nil
}

func v1SpecFromV1alpha1(spec PromiseSpec) (platformv1.PromiseSpec, error) {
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
	v1Spec.Promise = platformv1.ResourceSpec{
		StepDefaults: stepDefaultsFromConfig(config, config.Promise),
		DryRun:       dryRunFromConfig(config.DryRun),
	}
	v1Spec.Resource = platformv1.ResourceSpec{
		StepDefaults: stepDefaultsFromConfig(config, config.Resource),
		DryRun:       dryRunFromConfig(config.DryRun),
	}

	if len(spec.Dependencies) > 0 {
		var manifests []runtime.RawExtension
		for _, dependency := range spec.Dependencies {
			raw, err := json.Marshal(dependency.Object)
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
func V1alpha1SpecFromV1(spec platformv1.PromiseSpec) (PromiseSpec, error) {
	v1alpha1Spec := PromiseSpec{API: spec.API.DeepCopy()}

	for _, selector := range spec.DestinationSelectors {
		v1alpha1Spec.DestinationSelectors = append(v1alpha1Spec.DestinationSelectors, PromiseScheduling{
			MatchLabels: copyMap(selector.MatchLabels),
		})
	}

	for i, required := range spec.RequiredPromises {
		version, err := exactVersionFromRule(required.Version)
		if err != nil {
			return PromiseSpec{}, fmt.Errorf("requiredPromises[%d] (%s): %w", i, required.Name, err)
		}
		v1alpha1Spec.RequiredPromises = append(v1alpha1Spec.RequiredPromises, RequiredPromise{Name: required.Name, Version: version})
	}

	v1alpha1Spec.Workflows.Config = configFromV1(spec.Promise, spec.Resource)

	for _, step := range spec.Promise.Steps {
		for _, manifest := range step.Manifests {
			var object map[string]any
			// utiljson keeps whole numbers as int64, as unstructured objects expect.
			if err := utiljson.Unmarshal(manifest.Raw, &object); err != nil {
				return PromiseSpec{}, fmt.Errorf("step %q: reading manifest: %w", step.ID, err)
			}
			v1alpha1Spec.Dependencies = append(v1alpha1Spec.Dependencies, Dependency{Unstructured: unstructured.Unstructured{Object: object}})
		}
	}

	var err error
	if v1alpha1Spec.Workflows.Promise, err = workflowsFromSteps(spec.Promise.Steps); err != nil {
		return PromiseSpec{}, err
	}
	if v1alpha1Spec.Workflows.Resource, err = workflowsFromSteps(spec.Resource.Steps); err != nil {
		return PromiseSpec{}, err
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

func stepDefaultsFromConfig(config WorkflowConfig, typeConfig *WorkflowTypeConfig) *platformv1.StepDefaults {
	namespace := config.PipelineNamespace
	if typeConfig.pipelineNamespace() != "" {
		namespace = typeConfig.pipelineNamespace()
	}
	if namespace == "" && config.ReconciliationInterval == nil {
		return nil
	}
	return &platformv1.StepDefaults{Pipeline: &platformv1.PipelineDefaults{
		Namespace:              namespace,
		ReconciliationInterval: config.ReconciliationInterval.DeepCopy(),
	}}
}

func dryRunFromConfig(dryRun *DryRunWorkflowConfig) *platformv1.DryRunConfig {
	if dryRun == nil {
		return nil
	}
	return &platformv1.DryRunConfig{Supported: dryRun.Supported, Namespace: dryRun.PipelineNamespace}
}

func pipelineDefaults(spec platformv1.ResourceSpec) platformv1.PipelineDefaults {
	if spec.StepDefaults == nil || spec.StepDefaults.Pipeline == nil {
		return platformv1.PipelineDefaults{}
	}
	return *spec.StepDefaults.Pipeline
}

// configFromV1 keeps only what v1alpha1 can hold: a namespace per side, and one
// reconciliation interval and dry-run setting, taken from resource.
func configFromV1(promise, resource platformv1.ResourceSpec) WorkflowConfig {
	promiseDefaults, resourceDefaults := pipelineDefaults(promise), pipelineDefaults(resource)

	config := WorkflowConfig{ReconciliationInterval: resourceDefaults.ReconciliationInterval.DeepCopy()}
	if promiseDefaults.Namespace == resourceDefaults.Namespace {
		config.PipelineNamespace = resourceDefaults.Namespace
	} else {
		if promiseDefaults.Namespace != "" {
			config.Promise = &WorkflowTypeConfig{PipelineNamespace: promiseDefaults.Namespace}
		}
		if resourceDefaults.Namespace != "" {
			config.Resource = &WorkflowTypeConfig{PipelineNamespace: resourceDefaults.Namespace}
		}
	}
	if resource.DryRun != nil {
		config.DryRun = &DryRunWorkflowConfig{Supported: resource.DryRun.Supported, PipelineNamespace: resource.DryRun.Namespace}
	}
	return config
}

func stepsFromWorkflows(triggers WorkflowTriggers) ([]platformv1.Step, error) {
	var steps []platformv1.Step
	for _, pipeline := range triggers.Configure {
		spec, metadata, err := pipelineFromUnstructured(pipeline)
		if err != nil {
			return nil, err
		}
		steps = append(steps, platformv1.Step{
			ID:       pipeline.GetName(),
			Pipeline: &platformv1.PipelineStep{Metadata: metadata, Configure: spec},
		})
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

func pipelineFromUnstructured(pipeline unstructured.Unstructured) (*platformv1.PipelineSpec, *platformv1.PipelineMetadata, error) {
	// Checks the pipeline the same way the controllers read it.
	if _, err := PipelinesFromUnstructured([]unstructured.Unstructured{pipeline}, logr.Discard()); err != nil {
		return nil, nil, err
	}

	// Read from the unstructured object, not the typed Pipeline, so fields that
	// were left out stay left out.
	spec := &platformv1.PipelineSpec{}
	if err := convertJSON(pipeline.Object["spec"], spec); err != nil {
		return nil, nil, fmt.Errorf("pipeline %q: %w", pipeline.GetName(), err)
	}

	var metadata *platformv1.PipelineMetadata
	if len(pipeline.GetLabels()) > 0 || len(pipeline.GetAnnotations()) > 0 {
		metadata = &platformv1.PipelineMetadata{Labels: pipeline.GetLabels(), Annotations: pipeline.GetAnnotations()}
	}
	return spec, metadata, nil
}

func workflowsFromSteps(steps []platformv1.Step) (WorkflowTriggers, error) {
	var triggers WorkflowTriggers
	for _, step := range steps {
		if step.Pipeline == nil {
			continue
		}
		if step.Pipeline.Configure != nil {
			pipeline, err := pipelineToUnstructured(step.ID, step.Pipeline.Metadata, step.Pipeline.Configure)
			if err != nil {
				return WorkflowTriggers{}, err
			}
			triggers.Configure = append(triggers.Configure, pipeline)
		}
		if step.Pipeline.Delete != nil {
			pipeline, err := pipelineToUnstructured(step.ID, step.Pipeline.Metadata, step.Pipeline.Delete)
			if err != nil {
				return WorkflowTriggers{}, err
			}
			triggers.Delete = append(triggers.Delete, pipeline)
		}
	}
	return triggers, nil
}

func pipelineToUnstructured(id string, metadata *platformv1.PipelineMetadata, spec *platformv1.PipelineSpec) (unstructured.Unstructured, error) {
	specObject, err := runtime.DefaultUnstructuredConverter.ToUnstructured(spec)
	if err != nil {
		return unstructured.Unstructured{}, fmt.Errorf("step %q: %w", id, err)
	}

	pipeline := unstructured.Unstructured{Object: map[string]any{
		"apiVersion": GroupVersion.String(),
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
