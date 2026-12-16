package conversion_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/conversion"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

type repoPromise struct {
	source  string
	promise *platformv1alpha1.Promise
}

var _ = Describe("Promise conversion of every v1alpha1 Promise in the repo", func() {
	promises := loadRepoPromises()

	It("covers dozens of Promises", func() {
		AddReportEntry("v1alpha1 Promises covered", len(promises), ReportEntryVisibilityAlways)
		Expect(len(promises)).To(BeNumerically(">=", 24))
	})

	entries := []TableEntry{}
	for _, p := range promises {
		entries = append(entries, Entry(p.source, p))
	}

	DescribeTable("gives back the same Promise after v1alpha1 -> v1 -> v1alpha1",
		func(p repoPromise) {
			original := p.promise.DeepCopy()

			v1Promise := &platformv1.Promise{}
			Expect(conversion.PromiseToV1(original, v1Promise)).To(Succeed())
			roundTripped := &platformv1alpha1.Promise{}
			Expect(conversion.PromiseFromV1(v1Promise, roundTripped)).To(Succeed())

			expectSameBehaviour(p.promise, roundTripped)
		},
		entries,
	)
})

func expectSameBehaviour(original, roundTripped *platformv1alpha1.Promise) {
	GinkgoHelper()

	Expect(roundTripped.Name).To(Equal(original.Name))
	Expect(roundTripped.Labels).To(Equal(original.Labels))
	annotations := map[string]string{}
	for k, v := range roundTripped.Annotations {
		if k != platformv1alpha1.V1SpecAnnotation {
			annotations[k] = v
		}
	}
	if original.Annotations == nil {
		Expect(annotations).To(BeEmpty())
	} else {
		Expect(annotations).To(Equal(original.Annotations))
	}

	got, want := roundTripped.Spec, original.Spec
	Expect(asJSON(got.API)).To(MatchJSON(asJSON(want.API)), "api")
	Expect(asJSON(got.RequiredPromises)).To(MatchJSON(asJSON(want.RequiredPromises)), "requiredPromises")
	Expect(asJSON(got.DestinationSelectors)).To(MatchJSON(asJSON(want.DestinationSelectors)), "destinationSelectors")
	Expect(asJSON(got.Dependencies)).To(MatchJSON(asJSON(want.Dependencies)), "dependencies")

	Expect(pipelinesJSON(got.Workflows.Promise.Configure)).To(MatchJSON(pipelinesJSON(want.Workflows.Promise.Configure)), "promise configure")
	Expect(pipelinesJSON(got.Workflows.Promise.Delete)).To(MatchJSON(pipelinesJSON(want.Workflows.Promise.Delete)), "promise delete")
	Expect(pipelinesJSON(got.Workflows.Resource.Configure)).To(MatchJSON(pipelinesJSON(want.Workflows.Resource.Configure)), "resource configure")
	Expect(pipelinesJSON(got.Workflows.Resource.Delete)).To(MatchJSON(pipelinesJSON(want.Workflows.Resource.Delete)), "resource delete")

	// workflows.config may come back in a different but equivalent shape, so compare what each side resolves to.
	Expect(roundTripped.PromiseWorkflowNamespace()).To(Equal(original.PromiseWorkflowNamespace()), "promise workflow namespace")
	for _, dryRun := range []bool{false, true} {
		Expect(roundTripped.ResourceWorkflowNamespaceFor("request-ns", dryRun)).To(
			Equal(original.ResourceWorkflowNamespaceFor("request-ns", dryRun)), "resource workflow namespace, dry run %t", dryRun)
	}
	Expect(roundTripped.Spec.Workflows.Config.SupportsDryRun()).To(Equal(original.Spec.Workflows.Config.SupportsDryRun()), "dry run supported")
	Expect(roundTripped.Spec.Workflows.Config.ReconciliationInterval).To(Equal(original.Spec.Workflows.Config.ReconciliationInterval), "reconciliation interval")
}

// pipelinesJSON compares pipelines by what Kratix reads from them, not by how the unstructured objects are laid out.
func pipelinesJSON(raw []unstructured.Unstructured) string {
	GinkgoHelper()
	pipelines, err := platformv1alpha1.PipelinesFromUnstructured(raw, logr.Discard())
	Expect(err).NotTo(HaveOccurred())
	type pipelineFields struct {
		Name        string                        `json:"name"`
		Labels      map[string]string             `json:"labels,omitempty"`
		Annotations map[string]string             `json:"annotations,omitempty"`
		Spec        platformv1alpha1.PipelineSpec `json:"spec"`
	}
	out := []pipelineFields{}
	for _, p := range pipelines {
		out = append(out, pipelineFields{Name: p.Name, Labels: p.Labels, Annotations: p.Annotations, Spec: p.Spec})
	}
	return asJSON(out)
}

func asJSON(v any) string {
	GinkgoHelper()
	b, err := json.Marshal(v)
	Expect(err).NotTo(HaveOccurred())
	return string(b)
}

func loadRepoPromises() []repoPromise {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		panic(err)
	}
	cmd := exec.Command("git", "ls-files", "*.yaml", "*.yml")
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		panic(fmt.Sprintf("listing repo YAML files: %v", err))
	}

	var promises []repoPromise
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		file := scanner.Text()
		content, err := os.ReadFile(filepath.Join(repoRoot, file))
		if err != nil || !bytes.Contains(content, []byte("platform.kratix.io/v1alpha1")) {
			continue
		}
		reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(content)))
		for i := 0; ; i++ {
			doc, err := reader.Read()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				break
			}
			if promise := v1alpha1Promise(doc); promise != nil {
				promises = append(promises, repoPromise{
					source:  fmt.Sprintf("%s#%d (%s)", file, i, promise.Name),
					promise: promise,
				})
			}
		}
	}
	return promises
}

// v1alpha1Promise returns nil for anything that is not a v1alpha1 Promise Kratix would accept,
// such as templated YAML or Promises with pipelines that do not parse.
func v1alpha1Promise(doc []byte) *platformv1alpha1.Promise {
	jsonDoc, err := yaml.YAMLToJSON(doc)
	if err != nil {
		return nil
	}
	var typeMeta struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
	}
	if json.Unmarshal(jsonDoc, &typeMeta) != nil ||
		typeMeta.APIVersion != "platform.kratix.io/v1alpha1" || typeMeta.Kind != "Promise" {
		return nil
	}
	promise := &platformv1alpha1.Promise{}
	if json.Unmarshal(jsonDoc, promise) != nil || strings.TrimSpace(promise.Name) == "" {
		return nil
	}
	workflows := promise.Spec.Workflows
	if _, err := platformv1alpha1.PipelinesFromUnstructured(workflows.Promise.Configure, logr.Discard()); err != nil {
		return nil
	}
	if _, err := platformv1alpha1.PipelinesFromUnstructured(workflows.Promise.Delete, logr.Discard()); err != nil {
		return nil
	}
	if _, err := platformv1alpha1.PipelinesFromUnstructured(workflows.Resource.Configure, logr.Discard()); err != nil {
		return nil
	}
	if _, err := platformv1alpha1.PipelinesFromUnstructured(workflows.Resource.Delete, logr.Discard()); err != nil {
		return nil
	}
	return promise
}
