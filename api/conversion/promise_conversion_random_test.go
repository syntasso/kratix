package conversion_test

import (
	"encoding/json"
	"fmt"
	"regexp"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/conversion"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/randfill"
)

const randomRoundTrips = 300

var _ = Describe("Promise conversion of random Promises", func() {
	It("gives back the same v1alpha1 Promise after v1alpha1 -> v1 -> v1alpha1", func() {
		filler := pipelineFiller(GinkgoRandomSeed())
		for i := range randomRoundTrips {
			original := randomV1alpha1Spec(filler)

			v1Promise := &platformv1.Promise{}
			Expect(conversion.PromiseToV1(&platformv1alpha1.Promise{Spec: original}, v1Promise)).To(Succeed())
			roundTripped, err := conversion.V1alpha1SpecFromV1(v1Promise.Spec)
			Expect(err).NotTo(HaveOccurred())

			expectSameV1alpha1Behaviour(original, roundTripped, fmt.Sprintf("round trip %d", i))
		}
	})

	It("gives back the same v1 Promise after v1 -> v1alpha1 -> v1, without the annotation", func() {
		filler := pipelineFiller(GinkgoRandomSeed())
		for i := range randomRoundTrips {
			original := randomV1Spec(filler)

			v1alpha1Spec, err := conversion.V1alpha1SpecFromV1(original)
			Expect(err).NotTo(HaveOccurred())
			roundTripped := &platformv1.Promise{}
			Expect(conversion.PromiseToV1(&platformv1alpha1.Promise{Spec: v1alpha1Spec}, roundTripped)).To(Succeed())

			Expect(mustJSON(roundTripped.Spec)).To(MatchJSON(mustJSON(original)), "round trip %d", i)
		}
	})
})

// pipelineFiller fills pipeline specs with values that survive JSON, which
// is how the API server hands them over.
func pipelineFiller(seed int64) *randfill.Filler {
	return randfill.NewWithSeed(seed).NilChance(0.3).NumElements(1, 2).Funcs(
		func(q *resource.Quantity, c randfill.Continue) {
			*q = resource.MustParse([]string{"100m", "1", "128Mi", "2Gi"}[c.Intn(4)])
		},
		func(d *metav1.Duration, c randfill.Continue) {
			d.Duration = time.Duration(c.Intn(1000)+1) * time.Second
		},
		func(v *corev1.Volume, c randfill.Continue) {
			v.Name = c.String(8)
			if c.Bool() {
				v.EmptyDir = &corev1.EmptyDirVolumeSource{}
			} else {
				v.ConfigMap = &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: c.String(8)}}
			}
		},
		func(e *corev1.EnvVar, c randfill.Continue) {
			e.Name = c.String(8)
			if c.Bool() {
				e.Value = c.String(8)
			} else {
				e.ValueFrom = &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: c.String(8)}, Key: c.String(8),
				}}
			}
		},
		func(s *corev1.SecurityContext, c randfill.Continue) {
			runAsNonRoot := c.Bool()
			s.RunAsNonRoot = &runAsNonRoot
			if c.Bool() {
				s.Capabilities = &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}
			}
		},
		func(m *map[string]string, c randfill.Continue) {
			if c.Bool() {
				*m = nil
				return
			}
			*m = map[string]string{c.String(8): c.String(8)}
		},
		func(s *[]string, c randfill.Continue) {
			if c.Bool() {
				*s = nil
				return
			}
			*s = []string{c.String(8)}
		},
	)
}

func randomPipelineSpec(filler *randfill.Filler) *platformv1alpha1.PipelineSpec {
	spec := &platformv1alpha1.PipelineSpec{}
	filler.Fill(spec)
	return spec
}

func randomNames(prefix string, n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("%s-%d", prefix, i)
	}
	return names
}

func randomMetadata(filler *randfill.Filler) *platformv1.PipelineMetadata {
	var labels, annotations map[string]string
	filler.Fill(&labels)
	filler.Fill(&annotations)
	if labels == nil && annotations == nil {
		return nil
	}
	return &platformv1.PipelineMetadata{Labels: labels, Annotations: annotations}
}

// randomSteps keeps to what v1alpha1 can hold: configure steps first, then
// delete-only steps, with unique ids.
func randomSteps(filler *randfill.Filler, prefix string) []platformv1.Step {
	var count int
	filler.Fill(&count)
	count = abs(count) % 4

	var steps []platformv1.Step
	for i, id := range randomNames(prefix, count) {
		pipeline := &platformv1.PipelineStep{Metadata: randomMetadata(filler), Configure: randomPipelineSpec(filler)}
		if i%2 == 0 {
			pipeline.Delete = randomPipelineSpec(filler)
		}
		steps = append(steps, platformv1.Step{ID: id, Pipeline: pipeline})
	}
	var deleteOnly bool
	filler.Fill(&deleteOnly)
	if deleteOnly {
		steps = append(steps, platformv1.Step{ID: prefix + "-delete-only", Pipeline: &platformv1.PipelineStep{
			Metadata: randomMetadata(filler),
			Delete:   randomPipelineSpec(filler),
		}})
	}
	return steps
}

func randomRaw(filler *randfill.Filler) runtime.RawExtension {
	var name string
	var replicas int64
	filler.Fill(&name)
	filler.Fill(&replicas)
	return runtime.RawExtension{Raw: mustJSON(map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": name}, "data": map[string]any{"replicas": replicas},
	})}
}

func randomV1Spec(filler *randfill.Filler) platformv1.PromiseSpec {
	spec := platformv1.PromiseSpec{API: &runtime.RawExtension{Raw: []byte(`{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition"}`)}}

	var selectorLabels map[string]string
	filler.Fill(&selectorLabels)
	if selectorLabels != nil {
		spec.DestinationSelectors = []platformv1.DestinationSelector{{MatchLabels: selectorLabels}, {}}
	}

	var versions []string
	filler.Fill(&versions)
	for i, version := range versions {
		required := platformv1.RequiredPromise{Name: fmt.Sprintf("required-%d", i)}
		if version != "" {
			required.Version = &platformv1.VersionRule{Matches: []string{"^" + regexp.QuoteMeta(version) + "$"}}
		}
		spec.RequiredPromises = append(spec.RequiredPromises, required)
	}

	// v1alpha1 has one interval and one dry-run setting, so both sides share them.
	var interval *metav1.Duration
	var dryRun *platformv1.DryRunConfig
	var promiseNamespace, resourceNamespace string
	filler.Fill(&interval)
	filler.Fill(&dryRun)
	filler.Fill(&promiseNamespace)
	if randomBool(filler) {
		resourceNamespace = promiseNamespace
	} else {
		filler.Fill(&resourceNamespace)
	}
	spec.Promise.StepDefaults = stepDefaults(promiseNamespace, interval)
	spec.Resource.StepDefaults = stepDefaults(resourceNamespace, interval)
	spec.Promise.DryRun = dryRun.DeepCopy()
	spec.Resource.DryRun = dryRun.DeepCopy()

	if randomBool(filler) {
		spec.Promise.Steps = append(spec.Promise.Steps, platformv1.Step{
			ID:        "dependencies",
			Manifests: []runtime.RawExtension{randomRaw(filler), randomRaw(filler)},
		})
	}
	spec.Promise.Steps = append(spec.Promise.Steps, randomSteps(filler, "promise")...)
	spec.Resource.Steps = randomSteps(filler, "resource")
	return spec
}

func stepDefaults(namespace string, interval *metav1.Duration) *platformv1.StepDefaults {
	if namespace == "" && interval == nil {
		return nil
	}
	return &platformv1.StepDefaults{Pipeline: &platformv1.PipelineDefaults{Namespace: namespace, ReconciliationInterval: interval.DeepCopy()}}
}

// randomV1alpha1Spec builds pipelines from random v1 pipeline specs, so they hold every field.
func randomV1alpha1Spec(filler *randfill.Filler) platformv1alpha1.PromiseSpec {
	var spec platformv1alpha1.PromiseSpec
	spec.API = &runtime.RawExtension{Raw: []byte(`{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition"}`)}

	var selectorLabels map[string]string
	filler.Fill(&selectorLabels)
	if selectorLabels != nil {
		spec.DestinationSelectors = []platformv1alpha1.PromiseScheduling{{MatchLabels: selectorLabels}}
	}

	var versions []string
	filler.Fill(&versions)
	for i, version := range versions {
		spec.RequiredPromises = append(spec.RequiredPromises, platformv1alpha1.RequiredPromise{Name: fmt.Sprintf("required-%d", i), Version: version})
	}

	filler.Fill(&spec.Workflows.Config.PipelineNamespace)
	filler.Fill(&spec.Workflows.Config.Promise)
	filler.Fill(&spec.Workflows.Config.Resource)
	filler.Fill(&spec.Workflows.Config.ReconciliationInterval)
	filler.Fill(&spec.Workflows.Config.DryRun)

	if randomBool(filler) {
		for range 2 {
			var dependency map[string]any
			Expect(json.Unmarshal(randomRaw(filler).Raw, &dependency)).To(Succeed())
			normalised := unstructured.Unstructured{}
			Expect(normalised.UnmarshalJSON(mustJSON(dependency))).To(Succeed())
			spec.Dependencies = append(spec.Dependencies, platformv1alpha1.Dependency{Unstructured: normalised})
		}
	}

	spec.Workflows.Promise = randomWorkflows(filler, "promise")
	spec.Workflows.Resource = randomWorkflows(filler, "resource")
	return spec
}

// randomWorkflows keeps to what v1 can hold: names shared by configure and
// delete are in the same order in both, delete-only names come last, and
// both pipelines of a name have the same labels and annotations.
func randomWorkflows(filler *randfill.Filler, prefix string) platformv1alpha1.WorkflowTriggers {
	var triggers platformv1alpha1.WorkflowTriggers
	for _, step := range randomSteps(filler, prefix) {
		if step.Pipeline.Configure != nil {
			triggers.Configure = append(triggers.Configure, v1alpha1Pipeline(step.ID, step.Pipeline.Metadata, step.Pipeline.Configure))
		}
		if step.Pipeline.Delete != nil {
			triggers.Delete = append(triggers.Delete, v1alpha1Pipeline(step.ID, step.Pipeline.Metadata, step.Pipeline.Delete))
		}
	}
	return triggers
}

func v1alpha1Pipeline(name string, metadata *platformv1.PipelineMetadata, spec *platformv1alpha1.PipelineSpec) unstructured.Unstructured {
	pipeline := platformv1alpha1.Pipeline{
		APIVersion: "platform.kratix.io/v1alpha1",
		Kind:       "Pipeline",
		ObjectMeta: metav1.ObjectMeta{Name: name},
	}
	if metadata != nil {
		pipeline.Labels = metadata.Labels
		pipeline.Annotations = metadata.Annotations
	}
	Expect(json.Unmarshal(mustJSON(spec), &pipeline.Spec)).To(Succeed())

	object := map[string]any{}
	Expect(json.Unmarshal(mustJSON(pipeline), &object)).To(Succeed())
	delete(object["metadata"].(map[string]any), "creationTimestamp")
	normalised := unstructured.Unstructured{}
	Expect(normalised.UnmarshalJSON(mustJSON(object))).To(Succeed())
	return normalised
}

func expectSameV1alpha1Behaviour(original, roundTripped platformv1alpha1.PromiseSpec, description string) {
	GinkgoHelper()
	Expect(roundTripped.API).To(Equal(original.API), description)
	Expect(roundTripped.DestinationSelectors).To(Equal(original.DestinationSelectors), description)
	Expect(roundTripped.RequiredPromises).To(Equal(original.RequiredPromises), description)
	Expect(mustJSON(roundTripped.Dependencies)).To(MatchJSON(mustJSON(original.Dependencies)), description)

	for _, triggers := range [][2]platformv1alpha1.WorkflowTriggers{
		{original.Workflows.Promise, roundTripped.Workflows.Promise},
		{original.Workflows.Resource, roundTripped.Workflows.Resource},
	} {
		Expect(parsedPipelines(triggers[1].Configure)).To(Equal(parsedPipelines(triggers[0].Configure)), description)
		Expect(parsedPipelines(triggers[1].Delete)).To(Equal(parsedPipelines(triggers[0].Delete)), description)
	}

	originalConfig, roundTrippedConfig := original.Workflows.Config, roundTripped.Workflows.Config
	Expect(promiseNamespace(roundTrippedConfig)).To(Equal(promiseNamespace(originalConfig)), description)
	Expect(resourceNamespace(roundTrippedConfig)).To(Equal(resourceNamespace(originalConfig)), description)
	Expect(roundTrippedConfig.ReconciliationInterval).To(Equal(originalConfig.ReconciliationInterval), description)
	Expect(roundTrippedConfig.DryRun).To(Equal(originalConfig.DryRun), description)
}

func parsedPipelines(pipelines []unstructured.Unstructured) []platformv1alpha1.Pipeline {
	GinkgoHelper()
	parsed, err := platformv1alpha1.PipelinesFromUnstructured(pipelines, logr.Discard())
	Expect(err).NotTo(HaveOccurred())
	for i := range parsed {
		normalised := platformv1alpha1.Pipeline{}
		Expect(json.Unmarshal(mustJSON(parsed[i]), &normalised)).To(Succeed())
		Expect(apiequality.Semantic.DeepEqual(normalised, parsed[i])).To(BeTrue())
		parsed[i] = normalised
	}
	return parsed
}

func promiseNamespace(config platformv1alpha1.WorkflowConfig) string {
	if config.Promise != nil && config.Promise.PipelineNamespace != "" {
		return config.Promise.PipelineNamespace
	}
	return config.PipelineNamespace
}

func resourceNamespace(config platformv1alpha1.WorkflowConfig) string {
	if config.Resource != nil && config.Resource.PipelineNamespace != "" {
		return config.Resource.PipelineNamespace
	}
	return config.PipelineNamespace
}

func randomBool(filler *randfill.Filler) bool {
	var b bool
	filler.Fill(&b)
	return b
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func mustJSON(value any) []byte {
	GinkgoHelper()
	data, err := json.Marshal(value)
	Expect(err).NotTo(HaveOccurred())
	return data
}
