package conversion_test

import (
	"encoding/json"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/conversion"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

var _ = Describe("Promise conversion", func() {
	var promiseAPI *runtime.RawExtension

	BeforeEach(func() {
		promiseAPI = &runtime.RawExtension{Raw: []byte(`{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"name":"postgreses.acme.org"}}`)}
	})

	v1PromiseWithOnePipelineStep := func() *platformv1.Promise {
		return &platformv1.Promise{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "postgres",
				Labels:      map[string]string{"team": "platform"},
				Annotations: map[string]string{"owner": "team-platform"},
			},
			Spec: platformv1.PromiseSpec{
				API: promiseAPI,
				Resource: platformv1.ResourceSpec{
					Steps: []platformv1.Step{{
						ID: "db",
						Pipeline: &platformv1.PipelineStep{
							Configure: &platformv1alpha1.PipelineSpec{
								Containers: []platformv1alpha1.Container{{Name: "provision", Image: "ghcr.io/acme/pg-provision:1.4"}},
							},
						},
					}},
				},
			},
		}
	}

	Describe("from v1 to v1alpha1", func() {
		It("turns each resource configure step into a configure pipeline named after the step", func() {
			v1alpha1Promise := &platformv1alpha1.Promise{}
			Expect(conversion.PromiseFromV1(v1PromiseWithOnePipelineStep(), v1alpha1Promise)).To(Succeed())

			Expect(v1alpha1Promise.Name).To(Equal("postgres"))
			Expect(v1alpha1Promise.Labels).To(Equal(map[string]string{"team": "platform"}))
			Expect(v1alpha1Promise.Annotations).To(HaveKeyWithValue("owner", "team-platform"))
			Expect(v1alpha1Promise.Spec.API).To(Equal(promiseAPI))

			pipelines, err := platformv1alpha1.PipelinesFromUnstructured(v1alpha1Promise.Spec.Workflows.Resource.Configure, logr.Discard())
			Expect(err).NotTo(HaveOccurred())
			Expect(pipelines).To(HaveLen(1))
			Expect(pipelines[0].Name).To(Equal("db"))
			Expect(pipelines[0].Spec.Containers).To(ConsistOf(platformv1alpha1.Container{
				Name:  "provision",
				Image: "ghcr.io/acme/pg-provision:1.4",
			}))
		})

		It("keeps the whole v1 spec in an annotation", func() {
			v1alpha1Promise := &platformv1alpha1.Promise{}
			Expect(conversion.PromiseFromV1(v1PromiseWithOnePipelineStep(), v1alpha1Promise)).To(Succeed())

			Expect(v1alpha1Promise.Annotations).To(HaveKeyWithValue(platformv1alpha1.V1SpecAnnotation, Not(BeEmpty())))
		})
	})

	Describe("V1SpecFromAnnotation", func() {
		It("gives back the v1 spec kept in the annotation", func() {
			original := v1PromiseWithOnePipelineStep()
			v1alpha1Promise := &platformv1alpha1.Promise{}
			Expect(conversion.PromiseFromV1(original, v1alpha1Promise)).To(Succeed())

			spec, err := conversion.V1SpecFromAnnotation(v1alpha1Promise)
			Expect(err).NotTo(HaveOccurred())
			Expect(spec).To(Equal(original.Spec))
		})

		It("errors when the Promise has no annotation", func() {
			_, err := conversion.V1SpecFromAnnotation(&platformv1alpha1.Promise{})
			Expect(err).To(MatchError(ContainSubstring(platformv1alpha1.V1SpecAnnotation)))
		})
	})

	Describe("from v1alpha1 to v1", func() {
		It("gives back the v1 Promise it was converted from, without the annotation", func() {
			original := v1PromiseWithOnePipelineStep()
			v1alpha1Promise := &platformv1alpha1.Promise{}
			Expect(conversion.PromiseFromV1(original, v1alpha1Promise)).To(Succeed())

			roundTripped := &platformv1.Promise{}
			Expect(conversion.PromiseToV1(v1alpha1Promise, roundTripped)).To(Succeed())

			Expect(roundTripped.ObjectMeta).To(Equal(original.ObjectMeta))
			Expect(roundTripped.Spec).To(Equal(original.Spec))
		})

		It("shows the configure pipelines of a v1alpha1 Promise as steps", func() {
			pipeline := unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "platform.kratix.io/v1alpha1",
				"kind":       "Pipeline",
				"metadata":   map[string]any{"name": "instance-configure"},
				"spec": map[string]any{"containers": []any{
					map[string]any{"name": "create-deployment", "image": "ghcr.io/syntasso/kratix-pipeline-utility:v0.0.1"},
				}},
			}}
			v1alpha1Promise := &platformv1alpha1.Promise{
				ObjectMeta: metav1.ObjectMeta{Name: "app"},
				Spec: platformv1alpha1.PromiseSpec{
					API: promiseAPI,
					Workflows: platformv1alpha1.Workflows{
						Resource: platformv1alpha1.WorkflowTriggers{Configure: []unstructured.Unstructured{pipeline}},
					},
				},
			}

			v1Promise := &platformv1.Promise{}
			Expect(conversion.PromiseToV1(v1alpha1Promise, v1Promise)).To(Succeed())

			Expect(v1Promise.Name).To(Equal("app"))
			Expect(v1Promise.Spec.API).To(Equal(promiseAPI))
			Expect(v1Promise.Spec.Resource.Steps).To(ConsistOf(platformv1.Step{
				ID: "instance-configure",
				Pipeline: &platformv1.PipelineStep{
					Configure: &platformv1alpha1.PipelineSpec{
						Containers: []platformv1alpha1.Container{{Name: "create-deployment", Image: "ghcr.io/syntasso/kratix-pipeline-utility:v0.0.1"}},
					},
				},
			}))
		})

		It("falls back to the v1alpha1 fields when the annotation can't be read", func() {
			v1alpha1Promise := &platformv1alpha1.Promise{}
			Expect(conversion.PromiseFromV1(v1PromiseWithOnePipelineStep(), v1alpha1Promise)).To(Succeed())
			v1alpha1Promise.Annotations[platformv1alpha1.V1SpecAnnotation] = "edited by hand"

			v1Promise := &platformv1.Promise{}
			Expect(conversion.PromiseToV1(v1alpha1Promise, v1Promise)).To(Succeed())

			Expect(v1Promise.Annotations).NotTo(HaveKey(platformv1alpha1.V1SpecAnnotation))
			Expect(v1Promise.Spec).To(Equal(v1PromiseWithOnePipelineStep().Spec))
		})
	})

	Describe("each v1alpha1 field", func() {
		pipeline := func(name string, labels map[string]string, containerName string) unstructured.Unstructured {
			object := map[string]any{
				"apiVersion": "platform.kratix.io/v1alpha1",
				"kind":       "Pipeline",
				"metadata":   map[string]any{"name": name},
				"spec": map[string]any{"containers": []any{
					map[string]any{"name": containerName, "image": "ghcr.io/acme/" + containerName + ":1.0"},
				}},
			}
			if labels != nil {
				labelsAny := map[string]any{}
				for k, v := range labels {
					labelsAny[k] = v
				}
				object["metadata"].(map[string]any)["labels"] = labelsAny
			}
			return unstructured.Unstructured{Object: object}
		}

		pipelineStep := func(containerName string) *platformv1alpha1.PipelineSpec {
			return &platformv1alpha1.PipelineSpec{Containers: []platformv1alpha1.Container{{Name: containerName, Image: "ghcr.io/acme/" + containerName + ":1.0"}}}
		}

		toV1 := func(spec platformv1alpha1.PromiseSpec) platformv1.PromiseSpec {
			GinkgoHelper()
			v1Promise := &platformv1.Promise{}
			Expect(conversion.PromiseToV1(&platformv1alpha1.Promise{Spec: spec}, v1Promise)).To(Succeed())
			return v1Promise.Spec
		}

		fromV1 := func(spec platformv1.PromiseSpec) platformv1alpha1.PromiseSpec {
			GinkgoHelper()
			v1alpha1Spec, err := conversion.V1alpha1SpecFromV1(spec)
			Expect(err).NotTo(HaveOccurred())
			return v1alpha1Spec
		}

		It("keeps destinationSelectors", func() {
			selectors := []platformv1alpha1.PromiseScheduling{{MatchLabels: map[string]string{"env": "dev"}}, {MatchLabels: map[string]string{"tier": "db"}}}

			v1Spec := toV1(platformv1alpha1.PromiseSpec{DestinationSelectors: selectors})
			Expect(v1Spec.DestinationSelectors).To(Equal([]platformv1.DestinationSelector{
				{MatchLabels: map[string]string{"env": "dev"}}, {MatchLabels: map[string]string{"tier": "db"}},
			}))
			Expect(fromV1(v1Spec).DestinationSelectors).To(Equal(selectors))
		})

		Describe("requiredPromises", func() {
			It("turns a version into a rule that matches only that version, and back", func() {
				required := []platformv1alpha1.RequiredPromise{{Name: "postgres", Version: "v1.2.0+build"}, {Name: "redis"}}

				v1Spec := toV1(platformv1alpha1.PromiseSpec{RequiredPromises: required})
				Expect(v1Spec.RequiredPromises).To(Equal([]platformv1.RequiredPromise{
					{Name: "postgres", Version: &platformv1.VersionRule{Matches: []string{`^v1\.2\.0\+build$`}}},
					{Name: "redis"},
				}))
				Expect(fromV1(v1Spec).RequiredPromises).To(Equal(required))
			})

			DescribeTable("refuses a version rule v1alpha1 can't hold",
				func(rule platformv1.VersionRule) {
					_, err := conversion.V1alpha1SpecFromV1(platformv1.PromiseSpec{
						RequiredPromises: []platformv1.RequiredPromise{{Name: "postgres", Version: &rule}},
					})
					Expect(err).To(MatchError(ContainSubstring("requiredPromises[0] (postgres)")))
				},
				Entry("a semver range", platformv1.VersionRule{Ranges: []string{"^1.2"}}),
				Entry("a pattern that matches more than one version", platformv1.VersionRule{Matches: []string{"v1.*"}}),
				Entry("two patterns", platformv1.VersionRule{Matches: []string{"^v1$", "^v2$"}}),
				Entry("an unquoted pattern", platformv1.VersionRule{Matches: []string{"^v1.2$"}}),
			)
		})

		It("turns dependencies into the first promise step, and every manifests step back into dependencies", func() {
			configMap := platformv1alpha1.Dependency{Unstructured: unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "a"}, "data": map[string]any{"replicas": int64(3)},
			}}}
			namespace := platformv1alpha1.Dependency{Unstructured: unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "b"},
			}}}

			v1Spec := toV1(platformv1alpha1.PromiseSpec{
				Dependencies: platformv1alpha1.Dependencies{configMap, namespace},
				Workflows: platformv1alpha1.Workflows{Promise: platformv1alpha1.WorkflowTriggers{
					Configure: []unstructured.Unstructured{pipeline("install", nil, "install")},
				}},
			})
			Expect(v1Spec.Promise.Steps).To(HaveLen(2))
			Expect(v1Spec.Promise.Steps[0].ID).To(Equal("dependencies"))
			Expect(v1Spec.Promise.Steps[0].Manifests).To(HaveLen(2))
			Expect(v1Spec.Promise.Steps[0].Manifests[0].Raw).To(MatchJSON(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"a"},"data":{"replicas":3}}`))
			Expect(v1Spec.Promise.Steps[1].ID).To(Equal("install"))

			v1Spec.Promise.Steps = append(v1Spec.Promise.Steps, platformv1.Step{
				ID:        "more",
				Manifests: []runtime.RawExtension{{Raw: []byte(`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"c"}}`)}},
			})
			dependencies := fromV1(v1Spec).Dependencies
			Expect(dependencies).To(HaveLen(3))
			Expect(dependencies[0]).To(Equal(configMap))
			Expect(dependencies[1]).To(Equal(namespace))
			Expect(dependencies[2].GetKind()).To(Equal("Secret"))
		})

		Describe("pipelines", func() {
			It("joins a configure and a delete pipeline of the same name into one step, configure steps first", func() {
				workflows := platformv1alpha1.WorkflowTriggers{
					Configure: []unstructured.Unstructured{pipeline("a", nil, "a-configure"), pipeline("b", nil, "b-configure")},
					Delete:    []unstructured.Unstructured{pipeline("b", nil, "b-delete"), pipeline("c", nil, "c-delete")},
				}

				v1Spec := toV1(platformv1alpha1.PromiseSpec{Workflows: platformv1alpha1.Workflows{Resource: workflows, Promise: workflows}})
				for _, side := range []platformv1.ResourceSpec{v1Spec.Promise, v1Spec.Resource} {
					Expect(side.Steps).To(Equal([]platformv1.Step{
						{ID: "a", Pipeline: &platformv1.PipelineStep{Configure: pipelineStep("a-configure")}},
						{ID: "b", Pipeline: &platformv1.PipelineStep{Configure: pipelineStep("b-configure"), Delete: pipelineStep("b-delete")}},
						{ID: "c", Pipeline: &platformv1.PipelineStep{Delete: pipelineStep("c-delete")}},
					}))
				}

				back := fromV1(v1Spec)
				Expect(back.Workflows.Resource).To(Equal(workflows))
				Expect(back.Workflows.Promise).To(Equal(workflows))
			})

			It("gives back delete pipelines in step order, which can differ from the order they were written in", func() {
				v1Spec := toV1(platformv1alpha1.PromiseSpec{Workflows: platformv1alpha1.Workflows{Resource: platformv1alpha1.WorkflowTriggers{
					Configure: []unstructured.Unstructured{pipeline("a", nil, "a"), pipeline("b", nil, "b")},
					Delete:    []unstructured.Unstructured{pipeline("c", nil, "c"), pipeline("b", nil, "b"), pipeline("a", nil, "a")},
				}}})

				var deleteNames []string
				for _, p := range fromV1(v1Spec).Workflows.Resource.Delete {
					deleteNames = append(deleteNames, p.GetName())
				}
				Expect(deleteNames).To(Equal([]string{"a", "b", "c"}))
			})

			It("keeps every pipeline spec field, and the pipeline's labels and annotations on the step", func() {
				object := map[string]any{
					"apiVersion": "platform.kratix.io/v1alpha1",
					"kind":       "Pipeline",
					"metadata": map[string]any{
						"name":        "full",
						"labels":      map[string]any{"cost-centre": "platform"},
						"annotations": map[string]any{"owner": "team-db"},
					},
					"spec": map[string]any{
						"containers": []any{map[string]any{
							"name": "c", "image": "i", "args": []any{"a"}, "command": []any{"sh"},
							"env":             []any{map[string]any{"name": "E", "value": "v"}},
							"envFrom":         []any{map[string]any{"secretRef": map[string]any{"name": "s"}}},
							"volumeMounts":    []any{map[string]any{"name": "v", "mountPath": "/v"}},
							"imagePullPolicy": "Always",
							"securityContext": map[string]any{"runAsNonRoot": true},
							"resources":       map[string]any{"limits": map[string]any{"cpu": "100m"}},
						}},
						"imagePullSecrets": []any{map[string]any{"name": "pull"}},
						"jobOptions":       map[string]any{"backoffLimit": int64(2), "ttlSecondsAfterFinished": int64(60)},
						"nodeSelector":     map[string]any{"pool": "pipelines"},
						"rbac": map[string]any{
							"serviceAccount": "sa",
							"permissions": []any{map[string]any{
								"resourceNamespace": "*", "apiGroups": []any{""}, "resources": []any{"secrets"}, "verbs": []any{"get"},
							}},
						},
						"restartPolicy": "Never",
						"tolerations":   []any{map[string]any{"key": "k", "operator": "Exists"}},
						"volumes":       []any{map[string]any{"name": "v", "emptyDir": map[string]any{}}},
					},
				}
				full := unstructured.Unstructured{Object: object}

				v1Spec := toV1(platformv1alpha1.PromiseSpec{Workflows: platformv1alpha1.Workflows{Resource: platformv1alpha1.WorkflowTriggers{
					Configure: []unstructured.Unstructured{full},
				}}})
				step := v1Spec.Resource.Steps[0]
				Expect(step.Pipeline.Metadata).To(Equal(&platformv1.PipelineMetadata{
					Labels:      map[string]string{"cost-centre": "platform"},
					Annotations: map[string]string{"owner": "team-db"},
				}))
				Expect(step.Pipeline.Configure.RBAC.Permissions[0].ResourceNamespace).To(Equal("*"))
				Expect(step.Pipeline.Configure.Volumes[0].EmptyDir).NotTo(BeNil())

				Expect(fromV1(v1Spec).Workflows.Resource.Configure).To(Equal([]unstructured.Unstructured{full}))
			})

			It("gives a step's delete pipeline the configure pipeline's labels and annotations", func() {
				v1Spec := toV1(platformv1alpha1.PromiseSpec{Workflows: platformv1alpha1.Workflows{Resource: platformv1alpha1.WorkflowTriggers{
					Configure: []unstructured.Unstructured{pipeline("a", map[string]string{"from": "configure"}, "a")},
					Delete:    []unstructured.Unstructured{pipeline("a", map[string]string{"from": "delete"}, "a")},
				}}})

				Expect(fromV1(v1Spec).Workflows.Resource.Delete[0].GetLabels()).To(Equal(map[string]string{"from": "configure"}))
			})

			It("refuses a pipeline the controllers could not read", func() {
				bad := pipeline("a", nil, "a")
				bad.Object["spec"].(map[string]any)["unknownField"] = true

				err := conversion.PromiseToV1(&platformv1alpha1.Promise{Spec: platformv1alpha1.PromiseSpec{Workflows: platformv1alpha1.Workflows{
					Resource: platformv1alpha1.WorkflowTriggers{Configure: []unstructured.Unstructured{bad}},
				}}}, &platformv1.Promise{})
				Expect(err).To(MatchError(ContainSubstring("unknownField")))
			})
		})

		Describe("workflows.config", func() {
			hour := &metav1.Duration{Duration: time.Hour}
			minute := &metav1.Duration{Duration: time.Minute}

			defaults := func(namespace string, interval *metav1.Duration) *platformv1.StepDefaults {
				return &platformv1.StepDefaults{Pipeline: &platformv1.PipelineDefaults{Namespace: namespace, ReconciliationInterval: interval}}
			}

			DescribeTable("becomes stepDefaults and dryRun under promise and resource, and comes back the same",
				func(config platformv1alpha1.WorkflowConfig, promise, resource platformv1.ResourceSpec) {
					v1Spec := toV1(platformv1alpha1.PromiseSpec{Workflows: platformv1alpha1.Workflows{Config: config}})
					Expect(v1Spec.Promise).To(Equal(promise))
					Expect(v1Spec.Resource).To(Equal(resource))
					Expect(fromV1(v1Spec).Workflows.Config).To(Equal(config))
				},
				Entry("nothing set", platformv1alpha1.WorkflowConfig{}, platformv1.ResourceSpec{}, platformv1.ResourceSpec{}),
				Entry("one namespace and interval for every pipeline",
					platformv1alpha1.WorkflowConfig{PipelineNamespace: "pipelines", ReconciliationInterval: hour},
					platformv1.ResourceSpec{StepDefaults: defaults("pipelines", hour)},
					platformv1.ResourceSpec{StepDefaults: defaults("pipelines", hour)}),
				Entry("a namespace per side",
					platformv1alpha1.WorkflowConfig{
						Promise:  &platformv1alpha1.WorkflowTypeConfig{PipelineNamespace: "promise-ns"},
						Resource: &platformv1alpha1.WorkflowTypeConfig{PipelineNamespace: "resource-ns"},
					},
					platformv1.ResourceSpec{StepDefaults: defaults("promise-ns", nil)},
					platformv1.ResourceSpec{StepDefaults: defaults("resource-ns", nil)}),
				Entry("a namespace for promise pipelines only",
					platformv1alpha1.WorkflowConfig{Promise: &platformv1alpha1.WorkflowTypeConfig{PipelineNamespace: "promise-ns"}},
					platformv1.ResourceSpec{StepDefaults: defaults("promise-ns", nil)},
					platformv1.ResourceSpec{}),
				Entry("dry run",
					platformv1alpha1.WorkflowConfig{DryRun: &platformv1alpha1.DryRunWorkflowConfig{Supported: true, PipelineNamespace: "dry-runs"}},
					platformv1.ResourceSpec{DryRun: &platformv1.DryRunConfig{Supported: true, Namespace: "dry-runs"}},
					platformv1.ResourceSpec{DryRun: &platformv1.DryRunConfig{Supported: true, Namespace: "dry-runs"}}),
			)

			It("may come back written differently, with each side running in the same namespace", func() {
				config := platformv1alpha1.WorkflowConfig{
					PipelineNamespace: "shared",
					Resource:          &platformv1alpha1.WorkflowTypeConfig{PipelineNamespace: "resource-ns"},
				}

				back := fromV1(toV1(platformv1alpha1.PromiseSpec{Workflows: platformv1alpha1.Workflows{Config: config}})).Workflows.Config
				Expect(back).To(Equal(platformv1alpha1.WorkflowConfig{
					Promise:  &platformv1alpha1.WorkflowTypeConfig{PipelineNamespace: "shared"},
					Resource: &platformv1alpha1.WorkflowTypeConfig{PipelineNamespace: "resource-ns"},
				}))
			})

			It("takes resource's interval and dry run when the sides differ, as v1alpha1 has one of each", func() {
				back := fromV1(platformv1.PromiseSpec{
					Promise: platformv1.ResourceSpec{
						StepDefaults: defaults("", hour),
						DryRun:       &platformv1.DryRunConfig{Supported: false},
					},
					Resource: platformv1.ResourceSpec{
						StepDefaults: defaults("", minute),
						DryRun:       &platformv1.DryRunConfig{Supported: true},
					},
				}).Workflows.Config
				Expect(back.ReconciliationInterval).To(Equal(minute))
				Expect(back.DryRun).To(Equal(&platformv1alpha1.DryRunWorkflowConfig{Supported: true}))
			})
		})

		It("copies the status both ways, including fields written by workflows", func() {
			now := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
			status := platformv1alpha1.PromiseStatus{
				Conditions:         []metav1.Condition{{Type: "Available", Status: metav1.ConditionTrue, Reason: "PromiseAvailable", LastTransitionTime: now}},
				Version:            "v1.0.0",
				ObservedGeneration: 3,
				Kind:               "Database",
				APIVersion:         "acme.org/v1",
				Status:             "Available",
				Message:            "ready",
				Kratix: platformv1alpha1.KratixPromiseStatus{
					Kind: "Database", Workflows: platformv1alpha1.WorkflowStatuses{"configure": {Pipelines: []platformv1alpha1.WorkflowPipelineStatus{{Name: "install", Attempts: 1, LastTransitionTime: now}}}},
					ResourcesLastReconciledAtGeneration: 2,
				},
				RequiredPromises:  []platformv1alpha1.RequiredPromiseStatus{{Name: "redis", Version: "v1", State: "Available"}},
				RequiredBy:        []platformv1alpha1.RequiredBy{{Promise: platformv1alpha1.PromiseSummary{Name: "app", Version: "v2"}, RequiredVersion: "v1"}},
				LastAvailableTime: &now,
				Custom:            map[string]apiextensionsv1.JSON{"endpoint": {Raw: []byte(`"db.acme.org"`)}},
			}

			v1Promise := &platformv1.Promise{}
			Expect(conversion.PromiseToV1(&platformv1alpha1.Promise{Status: status}, v1Promise)).To(Succeed())
			Expect(v1Promise.Status.Kratix.Workflows["configure"].Pipelines[0].Name).To(Equal("install"))
			Expect(v1Promise.Status.Custom).To(HaveKeyWithValue("endpoint", apiextensionsv1.JSON{Raw: []byte(`"db.acme.org"`)}))

			back := &platformv1alpha1.Promise{}
			Expect(conversion.PromiseFromV1(v1Promise, back)).To(Succeed())
			wantJSON, err := json.Marshal(&status)
			Expect(err).NotTo(HaveOccurred())
			Expect(json.Marshal(&back.Status)).To(MatchJSON(wantJSON))
		})

		It("stores a Promise written as v1 with the v1alpha1 spec worked out from it", func() {
			v1Promise := &platformv1.Promise{Spec: platformv1.PromiseSpec{
				DestinationSelectors: []platformv1.DestinationSelector{{MatchLabels: map[string]string{"env": "dev"}}},
				Resource: platformv1.ResourceSpec{Steps: []platformv1.Step{
					{ID: "db", Pipeline: &platformv1.PipelineStep{Configure: pipelineStep("db"), Delete: pipelineStep("db-delete")}},
				}},
			}}

			stored := &platformv1alpha1.Promise{}
			Expect(conversion.PromiseFromV1(v1Promise, stored)).To(Succeed())
			Expect(stored.Spec).To(Equal(fromV1(v1Promise.Spec)))
			Expect(stored.Spec.Workflows.Resource.Delete).To(HaveLen(1))

			readBack := &platformv1.Promise{}
			Expect(conversion.PromiseToV1(stored, readBack)).To(Succeed())
			Expect(readBack.Spec).To(Equal(v1Promise.Spec))
		})
	})
})
