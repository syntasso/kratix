package v1alpha1

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"

	"github.com/go-logr/logr"
	platformv1 "github.com/syntasso/kratix/api/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/conversion"
)

func (p *Promise) ConvertTo(hub conversion.Hub) error {
	v1Promise := hub.(*platformv1.Promise)
	v1Promise.ObjectMeta = *p.ObjectMeta.DeepCopy()
	delete(v1Promise.Annotations, V1SpecAnnotation)
	v1Promise.Spec = p.v1Spec()
	return nil
}

func (p *Promise) ConvertFrom(hub conversion.Hub) error {
	v1Promise := hub.(*platformv1.Promise)
	encodedV1Spec, err := encodeV1Spec(v1Promise.Spec)
	if err != nil {
		return err
	}

	p.ObjectMeta = *v1Promise.ObjectMeta.DeepCopy()
	if p.Annotations == nil {
		p.Annotations = map[string]string{}
	}
	p.Annotations[V1SpecAnnotation] = encodedV1Spec
	p.Spec = PromiseSpec{
		API: v1Promise.Spec.API.DeepCopy(),
		Workflows: Workflows{
			Resource: WorkflowTriggers{Configure: configurePipelinesFromV1Steps(v1Promise.Spec.Resource.Steps)},
		},
	}
	return nil
}

func (p *Promise) v1Spec() platformv1.PromiseSpec {
	encodedV1Spec, hasV1SpecAnnotation := p.Annotations[V1SpecAnnotation]
	if hasV1SpecAnnotation {
		v1Spec, err := decodeV1Spec(encodedV1Spec)
		if err == nil {
			return v1Spec
		}
	}
	return v1SpecFromV1alpha1Fields(p.Spec)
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

func v1SpecFromV1alpha1Fields(spec PromiseSpec) platformv1.PromiseSpec {
	v1Spec := platformv1.PromiseSpec{API: spec.API.DeepCopy()}
	pipelines, err := PipelinesFromUnstructured(spec.Workflows.Resource.Configure, logr.Discard())
	if err != nil {
		return v1Spec
	}

	for _, pipeline := range pipelines {
		var containers []platformv1.Container
		for _, container := range pipeline.Spec.Containers {
			containers = append(containers, platformv1.Container{Name: container.Name, Image: container.Image})
		}
		v1Spec.Resource.Steps = append(v1Spec.Resource.Steps, platformv1.Step{
			ID: pipeline.Name,
			Pipeline: &platformv1.PipelineStep{
				Configure: &platformv1.PipelineSpec{Containers: containers},
			},
		})
	}
	return v1Spec
}

func configurePipelinesFromV1Steps(steps []platformv1.Step) []unstructured.Unstructured {
	var pipelines []unstructured.Unstructured
	for _, step := range steps {
		if step.Pipeline == nil || step.Pipeline.Configure == nil {
			continue
		}

		var containers []any
		for _, container := range step.Pipeline.Configure.Containers {
			containers = append(containers, map[string]any{"name": container.Name, "image": container.Image})
		}
		pipelines = append(pipelines, unstructured.Unstructured{Object: map[string]any{
			"apiVersion": GroupVersion.String(),
			"kind":       "Pipeline",
			"metadata":   map[string]any{"name": step.ID},
			"spec":       map[string]any{"containers": containers},
		}})
	}
	return pipelines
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
