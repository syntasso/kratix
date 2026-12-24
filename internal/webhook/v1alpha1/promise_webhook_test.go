package v1alpha1_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	v1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	"github.com/syntasso/kratix/api/conversion"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/ptr"
	kratixWebhook "github.com/syntasso/kratix/internal/webhook/v1alpha1"
)

func RawExtension(a interface{}) *runtime.RawExtension {
	b, err := json.Marshal(a)
	Expect(err).NotTo(HaveOccurred())
	return &runtime.RawExtension{Raw: b}
}

var _ = Describe("PromiseWebhook", func() {
	var baseCRD, newCRD *v1.CustomResourceDefinition
	var oldPromise *platformv1alpha1.Promise
	var fakeClient client.Client
	var validator *kratixWebhook.PromiseCustomValidator
	var fakeClientSet *fake.Clientset

	ctx := context.TODO()
	newPromise := func() *platformv1alpha1.Promise {
		return &platformv1alpha1.Promise{
			TypeMeta: metav1.TypeMeta{
				Kind:       "Promise",
				APIVersion: platformv1alpha1.GroupVersion.Group + "/" + platformv1alpha1.GroupVersion.Version,
			},
			ObjectMeta: metav1.ObjectMeta{
				Name: "mypromise",
			},
			Spec: platformv1alpha1.PromiseSpec{
				API: RawExtension(newCRD),
			},
		}
	}

	BeforeEach(func() {
		fakeClientSet = fake.NewSimpleClientset()
		err := platformv1alpha1.AddToScheme(scheme.Scheme)
		Expect(err).NotTo(HaveOccurred())
		fakeClient = clientfake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
		kratixWebhook.SetClientSet(fakeClientSet)
		kratixWebhook.SetClient(fakeClient)
		validator = &kratixWebhook.PromiseCustomValidator{}

		baseCRD = &v1.CustomResourceDefinition{
			TypeMeta: metav1.TypeMeta{
				Kind:       "CustomResourceDefinition",
				APIVersion: "v1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name: "mycrds.group.example",
			},
			Spec: v1.CustomResourceDefinitionSpec{
				Group: "group.example",
				Scope: v1.NamespaceScoped,
				Names: v1.CustomResourceDefinitionNames{
					Plural:   "mycrds",
					Singular: "mycrd",
					Kind:     "MyCRD",
				},
				Versions: []v1.CustomResourceDefinitionVersion{
					{
						Name: "v1",
					},
				},
			},
		}
		oldPromise = &platformv1alpha1.Promise{
			ObjectMeta: metav1.ObjectMeta{
				Name: "mypromise",
			},
			Spec: platformv1alpha1.PromiseSpec{
				API: RawExtension(baseCRD),
			},
		}

		newCRD = &v1.CustomResourceDefinition{}
		*newCRD = *baseCRD
	})
	Context("spec.api", func() {
		When("updating Immutable fields", func() {
			It("returns list of errors containing all changed fields", func() {
				newCRD.Name = "mynewcrds.group.example"
				newCRD.Kind = "NotACRD"
				newCRD.APIVersion = "v2"
				newCRD.Spec.Names.Kind = "NewKind"
				newP := newPromise()

				warnings, err := validator.ValidateUpdate(ctx, newP, oldPromise)
				Expect(warnings).To(BeEmpty())
				Expect(err.Error()).To(SatisfyAll(
					ContainSubstring("spec.api.metadata.name"),
					ContainSubstring("spec.api.kind"),
					ContainSubstring("spec.api.apiVersion"),
					ContainSubstring("spec.api.spec.names"),
				))
			})
		})

		When("the promise has no API", func() {
			It("returns no error", func() {
				promise := &platformv1alpha1.Promise{
					ObjectMeta: metav1.ObjectMeta{
						Name: "mypromise",
					},
					Spec: platformv1alpha1.PromiseSpec{
						API: nil,
					},
				}
				warnings, err := validator.ValidateCreate(ctx, promise)
				Expect(warnings).To(BeEmpty())
				Expect(err).NotTo(HaveOccurred())
			})
		})

		When("the CRD already exists and is owned by another Promise", func() {
			var existing *v1.CustomResourceDefinition

			BeforeEach(func() {
				existing = baseCRD.DeepCopy()
			})

			seed := func(labels map[string]string) {
				existing.Labels = labels
				_, err := fakeClientSet.ApiextensionsV1().CustomResourceDefinitions().Create(ctx, existing, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
			}

			It("rejects a different Promise providing the same CRD", func() {
				seed(map[string]string{platformv1alpha1.PromiseNameLabel: "promise-a"})
				promise := newPromise()
				promise.Name = "promise-b"
				_, err := validator.ValidateCreate(ctx, promise)
				Expect(err).To(MatchError(ContainSubstring("promise-a")))
			})

			It("admits the owning Promise", func() {
				seed(map[string]string{platformv1alpha1.PromiseNameLabel: "promise-a"})
				promise := newPromise()
				promise.Name = "promise-a"
				_, err := validator.ValidateCreate(ctx, promise)
				Expect(err).NotTo(HaveOccurred())
				_, err = validator.ValidateUpdate(ctx, promise, promise)
				Expect(err).NotTo(HaveOccurred())
			})

			It("admits an update to a Promise that already had an API but does not own the CRD", func() {
				seed(map[string]string{platformv1alpha1.PromiseNameLabel: "promise-a"})
				promise := newPromise()
				promise.Name = "promise-b"
				_, err := validator.ValidateUpdate(ctx, promise, promise)
				Expect(err).NotTo(HaveOccurred())
			})

			It("rejects an update that adds an API already provided by another Promise", func() {
				seed(map[string]string{platformv1alpha1.PromiseNameLabel: "promise-a"})
				promise := newPromise()
				promise.Name = "promise-b"
				old := promise.DeepCopy()
				old.Spec.API = nil
				_, err := validator.ValidateUpdate(ctx, old, promise)
				Expect(err).To(MatchError(ContainSubstring("promise-a")))
			})

			It("admits a Promise when the existing CRD has no owner label", func() {
				seed(nil)
				promise := newPromise()
				promise.Name = "promise-b"
				_, err := validator.ValidateCreate(ctx, promise)
				Expect(err).NotTo(HaveOccurred())
			})
		})

		When("the scope is set to cluster scoped", func() {
			It("returns an error saying kratix support namespaced CRD only", func() {
				baseCRD.Spec.Scope = v1.ClusterScoped
				promise := &platformv1alpha1.Promise{
					ObjectMeta: metav1.ObjectMeta{
						Name: "mypromise",
					},
					Spec: platformv1alpha1.PromiseSpec{
						API: RawExtension(baseCRD),
					},
				}

				_, err := validator.ValidateCreate(ctx, promise)
				Expect(err).To(MatchError("promise api needs to be namespace scoped; spec.api.spec.scope cannot be: Cluster"))
			})
		})
	})

	Describe("Pipeline", func() {
		var promise *platformv1alpha1.Promise

		BeforeEach(func() {
			promise = newPromise()
		})

		When("the pipeline is not of kind 'Pipeline' or apiGroup 'platform.kratix.io'", func() {
			It("returns an error", func() {
				objMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "test"}})
				Expect(err).NotTo(HaveOccurred())
				unstructuredPipeline := &unstructured.Unstructured{Object: objMap}
				unstructuredPipeline.SetAPIVersion("v1")
				unstructuredPipeline.SetKind("ConfigMap")
				promise.Spec.Workflows.Resource.Configure = []unstructured.Unstructured{*unstructuredPipeline}
				_, err = validator.ValidateCreate(ctx, promise)
				Expect(err).To(MatchError(ContainSubstring(`unsupported pipeline "test" with APIVersion "ConfigMap/v1"`)))
			})
		})

		When("multiple pipelines within the same workflow and action have the same name", func() {
			It("errors", func() {
				promise = newPromise()
				pipeline := platformv1alpha1.Pipeline{
					ObjectMeta: metav1.ObjectMeta{
						Name: "foo",
					},
				}
				objMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&pipeline)
				Expect(err).NotTo(HaveOccurred())
				unstructuredPipeline := &unstructured.Unstructured{Object: objMap}
				unstructuredPipeline.SetAPIVersion("platform.kratix.io/v1alpha1")
				unstructuredPipeline.SetKind("Pipeline")
				promise.Spec.Workflows.Resource.Configure = []unstructured.Unstructured{*unstructuredPipeline, *unstructuredPipeline}
				_, err = validator.ValidateCreate(ctx, promise)
				Expect(err).To(MatchError("duplicate pipeline name \"foo\" in workflow \"resource\" action \"configure\""))
			})
		})

		Context("Name", func() {
			var maxLimit int
			BeforeEach(func() {
				maxLimit = 60 - len(promise.Name+"-resource-configure-")
			})

			It("returns an error it is too long", func() {
				pipeline := platformv1alpha1.Pipeline{
					ObjectMeta: metav1.ObjectMeta{
						Name: randomishString(maxLimit + 1),
					},
				}
				objMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&pipeline)
				Expect(err).NotTo(HaveOccurred())
				unstructuredPipeline := &unstructured.Unstructured{Object: objMap}
				unstructuredPipeline.SetAPIVersion("platform.kratix.io/v1alpha1")
				unstructuredPipeline.SetKind("Pipeline")
				promise.Spec.Workflows.Resource.Configure = []unstructured.Unstructured{*unstructuredPipeline}
				_, err = validator.ValidateCreate(ctx, promise)
				Expect(err).To(MatchError("resource.configure pipeline with name \"" + pipeline.GetName() + "\" is too long. " +
					"The name is used when generating resources for the pipeline,including the ServiceAccount which follows the format of " +
					"\"mypromise-resource-configure-" + pipeline.GetName() + "\", which cannot be longer than 60 characters in total"))
			})

			It("succeeds when it is within the character limit", func() {
				pipeline := platformv1alpha1.Pipeline{
					ObjectMeta: metav1.ObjectMeta{
						Name: randomishString(maxLimit),
					},
				}
				objMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&pipeline)
				Expect(err).NotTo(HaveOccurred())
				unstructuredPipeline := &unstructured.Unstructured{Object: objMap}
				unstructuredPipeline.SetAPIVersion("platform.kratix.io/v1alpha1")
				unstructuredPipeline.SetKind("Pipeline")
				promise.Spec.Workflows.Resource.Configure = []unstructured.Unstructured{*unstructuredPipeline}
				_, err = validator.ValidateCreate(ctx, promise)
				Expect(err).NotTo(HaveOccurred())
			})
		})

		DescribeTable("validates the provided labels", func(key, val, expectedErr string) {
			pipeline := platformv1alpha1.Pipeline{
				ObjectMeta: metav1.ObjectMeta{
					Name: "pipeline-name",
					Labels: map[string]string{
						key: val,
					},
				},
			}
			setPipeline(promise, pipeline)
			warnings, err := validator.ValidateCreate(ctx, promise)
			Expect(warnings).To(BeEmpty())
			if expectedErr != "" {
				Expect(err).To(MatchError(ContainSubstring(expectedErr)))
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
		},
			Entry("by not erroring for valid labels", "app.kubernetes.io/name", "test-label-123", ""),
			Entry("by erroring for non-conforming label values", "labelKey", "a bad label", `invalid label value "a bad label"`),
			Entry("by erroring for non-conforming label keys", "invalid key", "valid-value", `invalid label key "invalid key"`),
		)

		When("the pipeline has invalid fields", func() {
			It("errors", func() {
				promise = newPromise()
				promise.Spec.Workflows.Resource.Configure = []unstructured.Unstructured{
					{
						Object: map[string]interface{}{
							"apiVersion": "platform.kratix.io/v1alpha1",
							"kind":       "Pipeline",
							"metadata": map[string]interface{}{
								"namespace": "default",
								"name":      "pipeline1",
							},
							"spec": map[string]interface{}{
								"containers": []map[string]interface{}{
									{
										"name":         "promise-configure",
										"image":        "my-registry.io/configure",
										"non-existing": true,
									},
								},
							},
						},
					},
				}
				_, err := validator.ValidateCreate(ctx, promise)
				Expect(err).To(MatchError("failed parsing resource.configure pipeline: failed unmarshalling pipeline pipeline1: json: unknown field \"non-existing\""))
			})
		})

	})

	Context("spec.workflows.config.dryRun.pipelineNamespace", func() {
		var promise *platformv1alpha1.Promise
		var jobNamespaces []string

		BeforeEach(func() {
			jobNamespaces = nil
			fakeClient = clientfake.NewClientBuilder().WithScheme(scheme.Scheme).
				WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kratix-platform-system"}}).
				WithInterceptorFuncs(interceptor.Funcs{Create: rejectJobsInMissingNamespaces(&jobNamespaces)}).
				Build()
			kratixWebhook.SetClient(fakeClient)

			promise = newPromise()
			setPipeline(promise, platformv1alpha1.Pipeline{ObjectMeta: metav1.ObjectMeta{Name: "configure"}})
		})

		When("the dry-run pipeline namespace does not exist", func() {
			It("rejects the Promise, naming the pipeline and the dry-run check", func() {
				promise.Spec.Workflows.Config.DryRun = &platformv1alpha1.DryRunWorkflowConfig{Supported: true, PipelineNamespace: "missing"}

				_, err := validator.ValidateCreate(ctx, promise)

				Expect(err).To(MatchError(SatisfyAll(
					ContainSubstring("resource.configure pipeline with name configure failed to generate dry-run Job definition"),
					ContainSubstring(`namespaces "missing" not found`),
				)))
			})

			It("rejects the update too", func() {
				promise.Spec.Workflows.Config.DryRun = &platformv1alpha1.DryRunWorkflowConfig{Supported: true, PipelineNamespace: "missing"}

				_, err := validator.ValidateUpdate(ctx, oldPromise, promise)

				Expect(err).To(MatchError(ContainSubstring(`namespaces "missing" not found`)))
			})
		})

		When("the dry-run pipeline namespace exists", func() {
			It("accepts the Promise after checking the dry-run Job in that namespace", func() {
				Expect(fakeClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "dry-ns"}})).To(Succeed())
				promise.Spec.Workflows.Config.DryRun = &platformv1alpha1.DryRunWorkflowConfig{Supported: true, PipelineNamespace: "dry-ns"}

				_, err := validator.ValidateCreate(ctx, promise)

				Expect(err).NotTo(HaveOccurred())
				Expect(jobNamespaces).To(ConsistOf("kratix-platform-system", "dry-ns"))
			})
		})

		When("the dry-run pipeline namespace is not set", func() {
			It("checks only the live Jobs", func() {
				promise.Spec.Workflows.Config.DryRun = &platformv1alpha1.DryRunWorkflowConfig{Supported: true}

				_, err := validator.ValidateCreate(ctx, promise)

				Expect(err).NotTo(HaveOccurred())
				Expect(jobNamespaces).To(ConsistOf("kratix-platform-system"))
			})
		})
	})

	Context("spec.workflows.config.reconciliationInterval", func() {
		DescribeTable("validates the interval on create",
			func(interval *metav1.Duration, expectErr bool) {
				promise := newPromise()
				promise.Spec.Workflows.Config.ReconciliationInterval = interval
				warnings, err := validator.ValidateCreate(ctx, promise)
				Expect(warnings).To(BeEmpty())
				if expectErr {
					Expect(err).To(MatchError(ContainSubstring("spec.workflows.config.reconciliationInterval")))
				} else {
					Expect(err).NotTo(HaveOccurred())
				}
			},
			Entry("accepts an unset interval", nil, false),
			Entry("accepts exactly one minute", &metav1.Duration{Duration: time.Minute}, false),
			Entry("rejects just under one minute", &metav1.Duration{Duration: time.Minute - time.Second}, true),
			Entry("rejects zero", &metav1.Duration{Duration: 0}, true),
			Entry("rejects negative", &metav1.Duration{Duration: -time.Minute}, true),
		)

		It("enforces the same rule on update", func() {
			promise := newPromise()
			promise.Spec.Workflows.Config.ReconciliationInterval = &metav1.Duration{Duration: 30 * time.Second}
			_, err := validator.ValidateUpdate(ctx, oldPromise, promise)
			Expect(err).To(MatchError(ContainSubstring("spec.workflows.config.reconciliationInterval")))
		})

		It("names the field and the one-minute floor in the rejection message", func() {
			promise := newPromise()
			promise.Spec.Workflows.Config.ReconciliationInterval = &metav1.Duration{Duration: 0}
			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).To(MatchError(`spec.workflows.config.reconciliationInterval: Invalid value: "0s": must be at least 1m0s`))
		})

		It("rejects unparseable duration strings at decode time, before any webhook runs", func() {
			var d metav1.Duration
			err := json.Unmarshal([]byte(`"not-a-duration"`), &d)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("spec.jobOptions.ttlSecondsAfterFinished", func() {
		pipelineWithTTL := func(ttlSecondsAfterFinished *int32) platformv1alpha1.Pipeline {
			return platformv1alpha1.Pipeline{
				ObjectMeta: metav1.ObjectMeta{Name: "pipeline-name"},
				Spec: platformv1alpha1.PipelineSpec{
					JobOptions: platformv1alpha1.JobOptions{TTLSecondsAfterFinished: ttlSecondsAfterFinished},
				},
			}
		}

		It("accepts an unset TTL", func() {
			promise := newPromise()
			setPipeline(promise, pipelineWithTTL(nil))

			warnings, err := validator.ValidateCreate(ctx, promise)

			Expect(warnings).To(BeEmpty())
			Expect(err).NotTo(HaveOccurred())
		})

		It("accepts a TTL exactly at the minimum", func() {
			promise := newPromise()
			setPipeline(promise, pipelineWithTTL(ptr.To(platformv1alpha1.MinimumJobTTLSecondsAfterFinished)))

			warnings, err := validator.ValidateCreate(ctx, promise)

			Expect(warnings).To(BeEmpty())
			Expect(err).NotTo(HaveOccurred())
		})

		It("names the field, the value and the minimum when the TTL is too low", func() {
			promise := newPromise()
			setPipeline(promise, pipelineWithTTL(ptr.To(int32(60))))

			_, err := validator.ValidateCreate(ctx, promise)

			Expect(err).To(MatchError(`spec.jobOptions.ttlSecondsAfterFinished: Invalid value: 60: must be at least 120, in pipeline "pipeline-name" in workflow "resource" action "configure"`))
		})

		It("enforces the same rule on update", func() {
			promise := newPromise()
			setPipeline(promise, pipelineWithTTL(ptr.To(int32(60))))

			_, err := validator.ValidateUpdate(ctx, oldPromise, promise)

			Expect(err).To(MatchError(ContainSubstring("spec.jobOptions.ttlSecondsAfterFinished")))
		})
	})

	Context("metadata.annotations[kratix.io/reconciliation-interval]", func() {
		It("rejects a value below the floor on create", func() {
			promise := newPromise()
			promise.Annotations = map[string]string{
				platformv1alpha1.ReconciliationIntervalAnnotation: "30s",
			}
			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).To(MatchError(ContainSubstring("must be at least 1m0s")))
		})

		It("rejects an unparseable value with a distinguishable message", func() {
			promise := newPromise()
			promise.Annotations = map[string]string{
				platformv1alpha1.ReconciliationIntervalAnnotation: "soon",
			}
			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).To(MatchError(ContainSubstring("must be a valid duration")))
		})

		It("accepts a value exactly at the floor", func() {
			promise := newPromise()
			promise.Annotations = map[string]string{
				platformv1alpha1.ReconciliationIntervalAnnotation: "1m",
			}
			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).NotTo(HaveOccurred())
		})

		It("accepts a promise without the annotation", func() {
			promise := newPromise()
			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).NotTo(HaveOccurred())
		})

		When("updating a Promise", func() {
			It("accepts an update that leaves an existing out-of-policy value untouched", func() {
				oldPromise := newPromise()
				oldPromise.Annotations = map[string]string{
					platformv1alpha1.ReconciliationIntervalAnnotation: "30s",
				}
				promise := newPromise()
				promise.Annotations = map[string]string{
					platformv1alpha1.ReconciliationIntervalAnnotation: "30s",
				}
				_, err := validator.ValidateUpdate(ctx, oldPromise, promise)
				Expect(err).NotTo(HaveOccurred())
			})

			It("rejects an update that changes an out-of-policy value to a different out-of-policy value", func() {
				oldPromise := newPromise()
				oldPromise.Annotations = map[string]string{
					platformv1alpha1.ReconciliationIntervalAnnotation: "30s",
				}
				promise := newPromise()
				promise.Annotations = map[string]string{
					platformv1alpha1.ReconciliationIntervalAnnotation: "10s",
				}
				_, err := validator.ValidateUpdate(ctx, oldPromise, promise)
				Expect(err).To(MatchError(ContainSubstring("must be at least 1m0s")))
			})

			It("still rejects a create with an out-of-policy value", func() {
				promise := newPromise()
				promise.Annotations = map[string]string{
					platformv1alpha1.ReconciliationIntervalAnnotation: "30s",
				}
				_, err := validator.ValidateCreate(ctx, promise)
				Expect(err).To(MatchError(ContainSubstring("must be at least 1m0s")))
			})
		})
	})

	Context("a Promise written as platform.kratix.io/v1", func() {
		const v1Spec = `
promise:
  steps:
    - id: install
      pipeline:
        configure:
          containers:
            - name: install
              image: ghcr.io/acme/install:1.0
resource:
  steps:
    - id: provision
      pipeline:
        configure:
          containers:
            - name: provision
              image: ghcr.io/acme/provision:1.0
        delete:
          containers:
            - name: backup
              image: ghcr.io/acme/backup:1.0
`
		v1WrittenPromiseWithSpec := func(spec platformv1.PromiseSpec) *platformv1alpha1.Promise {
			v1Promise := &platformv1.Promise{ObjectMeta: metav1.ObjectMeta{Name: "mypromise"}, Spec: spec}
			if spec.API == nil {
				v1Promise.Spec.API = RawExtension(newCRD)
			}
			promise := &platformv1alpha1.Promise{TypeMeta: metav1.TypeMeta{APIVersion: platformv1alpha1.GroupVersion.String(), Kind: "Promise"}}
			Expect(convertPromiseFromV1(v1Promise, promise)).To(Succeed())
			return promise
		}

		v1WrittenPromise := func(specYAML string) *platformv1alpha1.Promise {
			var spec platformv1.PromiseSpec
			Expect(yaml.UnmarshalStrict([]byte(specYAML), &spec)).To(Succeed())
			return v1WrittenPromiseWithSpec(spec)
		}

		It("admits it on create and update when its spec is what the v1 spec gives", func() {
			promise := v1WrittenPromise(v1Spec)

			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).NotTo(HaveOccurred())

			_, err = validator.ValidateUpdate(ctx, promise, promise)
			Expect(err).NotTo(HaveOccurred())
		})

		It("admits it after its v1alpha1 spec goes through JSON, as it does in the API server", func() {
			promise := v1WrittenPromise(v1Spec)
			promiseJSON, err := json.Marshal(promise)
			Expect(err).NotTo(HaveOccurred())
			decoded := &platformv1alpha1.Promise{}
			Expect(json.Unmarshal(promiseJSON, decoded)).To(Succeed())

			_, err = validator.ValidateCreate(ctx, decoded)
			Expect(err).NotTo(HaveOccurred())
		})

		When("its v1alpha1 spec is changed", func() {
			var promise *platformv1alpha1.Promise

			BeforeEach(func() {
				promise = v1WrittenPromise(v1Spec)
				promise.Spec.RequiredPromises = []platformv1alpha1.RequiredPromise{{Name: "kafka"}}
			})

			It("refuses the create, saying to edit it as v1", func() {
				_, err := validator.ValidateCreate(ctx, promise)
				Expect(err).To(MatchError(ContainSubstring("this Promise is written as platform.kratix.io/v1; edit it as v1")))
			})

			It("refuses the update", func() {
				old := v1WrittenPromise(v1Spec)
				_, err := validator.ValidateUpdate(ctx, old, promise)
				Expect(err).To(MatchError(ContainSubstring("this Promise is written as platform.kratix.io/v1; edit it as v1")))
			})
		})

		It("refuses it when the v1 spec annotation cannot be read", func() {
			promise := v1WrittenPromise(v1Spec)
			promise.Annotations[platformv1alpha1.V1SpecAnnotation] = "not-a-spec"

			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).To(MatchError(ContainSubstring(platformv1alpha1.V1SpecAnnotation)))
		})

		DescribeTable("refuses rbac.permissions on any pipeline, naming the step",
			func(specYAML, expectedErr string) {
				promise := v1WrittenPromise(specYAML)

				_, err := validator.ValidateCreate(ctx, promise)
				Expect(err).To(MatchError(ContainSubstring(expectedErr)))

				_, err = validator.ValidateUpdate(ctx, promise, promise)
				Expect(err).To(MatchError(ContainSubstring(expectedErr)))
			},
			Entry("promise configure", `
promise:
  steps:
    - id: install
      pipeline:
        configure:
          containers: [{name: a, image: a}]
          rbac:
            permissions: [{apiGroups: [""], resources: [secrets], verbs: [get]}]
`, `step "install" in spec.promise.steps sets pipeline.configure.rbac.permissions`),
			Entry("promise delete", `
promise:
  steps:
    - id: uninstall
      pipeline:
        delete:
          containers: [{name: a, image: a}]
          rbac:
            permissions: [{apiGroups: [""], resources: [secrets], verbs: [get]}]
`, `step "uninstall" in spec.promise.steps sets pipeline.delete.rbac.permissions`),
			Entry("resource configure", `
resource:
  steps:
    - id: provision
      pipeline:
        configure:
          containers: [{name: a, image: a}]
          rbac:
            permissions: [{apiGroups: [""], resources: [secrets], verbs: [get]}]
`, `step "provision" in spec.resource.steps sets pipeline.configure.rbac.permissions`),
			Entry("resource delete", `
resource:
  steps:
    - id: teardown
      pipeline:
        delete:
          containers: [{name: a, image: a}]
          rbac:
            permissions: [{apiGroups: [""], resources: [secrets], verbs: [get]}]
`, `step "teardown" in spec.resource.steps sets pipeline.delete.rbac.permissions`),
		)

		DescribeTable("refuses steps Kratix can't run, naming the problem",
			func(spec platformv1.PromiseSpec, expectedErr string) {
				promise := v1WrittenPromiseWithSpec(spec)

				_, err := validator.ValidateCreate(ctx, promise)
				Expect(err).To(MatchError(ContainSubstring(expectedErr)))

				_, err = validator.ValidateUpdate(ctx, promise, promise)
				Expect(err).To(MatchError(ContainSubstring(expectedErr)))
			},
			Entry("a step that needs a missing step",
				resourceSteps(pipelineStep("db", "network")),
				`spec.resource.steps: step "db" needs "network", which is not a step here`),
			Entry("a loop",
				resourceSteps(pipelineStep("network", "db"), pipelineStep("db", "network")),
				`spec.resource.steps: steps need each other in a loop: network -> db -> network`),
			Entry("a step that needs itself",
				promiseSteps(pipelineStep("install", "install")),
				`spec.promise.steps: steps need each other in a loop: install -> install`),
			Entry("a reserved id",
				resourceSteps(pipelineStep("self")),
				`spec.resource.steps: step "self" has a reserved id; self, promise, each and global are reserved`),
			Entry("two steps with the same id",
				resourceSteps(pipelineStep("db"), manifestsStep("db")),
				`spec.resource.steps: more than one step has the id "db"`),
			Entry("a step with both a pipeline and manifests",
				resourceSteps(platformv1.Step{ID: "db", Pipeline: pipelineStep("db").Pipeline, Manifests: manifestsStep("db").Manifests}),
				`spec.resource.steps: step "db" has both a pipeline and manifests`),
			Entry("a step with neither a pipeline nor manifests",
				promiseSteps(platformv1.Step{ID: "install"}),
				`spec.promise.steps: step "install" has neither a pipeline nor manifests`),
			Entry("a pipeline with neither configure nor delete",
				resourceSteps(platformv1.Step{ID: "db", Pipeline: &platformv1.PipelineStep{}}),
				`spec.resource.steps: step "db" has a pipeline with neither configure nor delete`),
		)

		DescribeTable("refuses expressions in a request's manifests that can't work, naming the problem",
			func(data, expectedErr string) {
				promise := v1WrittenPromiseWithSpec(specWithManifestData(data))

				_, err := validator.ValidateCreate(ctx, promise)
				Expect(err).To(MatchError(expectedErr))

				_, err = validator.ValidateUpdate(ctx, v1WrittenPromiseWithSpec(specWithManifestData(`{}`)), promise)
				Expect(err).To(MatchError(expectedErr))
			},
			Entry("a field the API doesn't have", `{"size":"${self.spec.sise}"}`,
				`spec.resource.steps: step "config": manifests[0]: data.size: expression "self.spec.sise": undefined field 'sise'`),
			Entry("a field only another version has", `{"size":"${self.spec.oldSize}"}`,
				`spec.resource.steps: step "config": manifests[0]: data.size: expression "self.spec.oldSize": undefined field 'oldSize'`),
			Entry("an expression in a key", `{"${self.metadata.name}":"a"}`,
				`spec.resource.steps: step "config": manifests[0]: data: key "${self.metadata.name}": expressions can only be used in values`),
		)

		It("accepts expressions that read the spec, metadata and undeclared status fields", func() {
			promise := v1WrittenPromiseWithSpec(specWithManifestData(
				`{"size":"${string(self.spec.size)}","name":"${self.metadata.name}","host":"${self.status.host}","literal":"$${NOT_CEL}"}`))

			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).NotTo(HaveOccurred())
		})

		DescribeTable("refuses expressions in the Promise's own manifests that can't work, naming the problem",
			func(expression, expectedErr string) {
				promise := v1WrittenPromiseWithSpec(promiseSteps(platformv1.Step{ID: "crds", Manifests: []runtime.RawExtension{
					{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"a"},"data":{"a":"` + expression + `"}}`)},
				}}))
				_, err := validator.ValidateCreate(ctx, promise)
				Expect(err).To(MatchError(expectedErr))

				v1Promise, err := conversion.PromiseAsV1(promise)
				Expect(err).NotTo(HaveOccurred())
				v1Promise.Spec.API = nil
				withoutAPI := &platformv1alpha1.Promise{TypeMeta: promise.TypeMeta}
				Expect(convertPromiseFromV1(v1Promise, withoutAPI)).To(Succeed())
				_, err = validator.ValidateCreate(ctx, withoutAPI)
				Expect(err).To(MatchError(expectedErr))
			},
			Entry("a field v1 Promises don't have", "${self.spec.workflows}",
				`spec.promise.steps: step "crds": manifests[0]: data.a: expression "self.spec.workflows": undefined field 'workflows'`),
			Entry("the namespace, as Promises don't have one", "${self.metadata.namespace}",
				`spec.promise.steps: step "crds": manifests[0]: data.a: expression "self.metadata.namespace": undefined field 'namespace'`),
		)

		It("accepts expressions in the Promise's own manifests that read the Promise", func() {
			promise := v1WrittenPromiseWithSpec(promiseSteps(platformv1.Step{ID: "crds", Manifests: []runtime.RawExtension{
				{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"${self.metadata.name}"},` +
					`"data":{"group":"${self.spec.api.spec.group}","version":"${self.status.version}"}}`)},
			}}))

			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).NotTo(HaveOccurred())
		})

		It("accepts a v1alpha1 Promise with a literal ${ in its dependencies once it is written as v1", func() {
			v1alpha1Promise := newPromise()
			v1alpha1Promise.Spec.Dependencies = platformv1alpha1.Dependencies{{Unstructured: unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "scripts"},
				"data": map[string]any{"run.sh": "echo ${var:=default}"},
			}}}}
			v1Promise, err := conversion.PromiseAsV1(v1alpha1Promise)
			Expect(err).NotTo(HaveOccurred())
			promise := &platformv1alpha1.Promise{TypeMeta: metav1.TypeMeta{APIVersion: platformv1alpha1.GroupVersion.String(), Kind: "Promise"}}
			Expect(convertPromiseFromV1(v1Promise, promise)).To(Succeed())

			_, err = validator.ValidateUpdate(ctx, v1alpha1Promise, promise)
			Expect(err).NotTo(HaveOccurred())
			Expect(promise.Spec.Dependencies).To(Equal(v1alpha1Promise.Spec.Dependencies))
		})

		Describe("a Promise stored when its v1 spec gave other v1alpha1 fields", func() {
			var old *platformv1alpha1.Promise

			BeforeEach(func() {
				old = v1WrittenPromiseWithSpec(promiseSteps(platformv1.Step{ID: "config", Manifests: []runtime.RawExtension{
					{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"a"},"data":{"home":"$${HOME}"}}`)},
				}}))
				old.Spec.Dependencies[0].Object["data"] = map[string]any{"home": "$${HOME}"} // from before v1 had escapes
				old.Finalizers = []string{"kratix.io/example"}
			})

			It("can still be updated while its spec stays the same, so it can be deleted", func() {
				promise := old.DeepCopy()
				promise.Finalizers = nil

				_, err := validator.ValidateUpdate(ctx, old, promise)
				Expect(err).NotTo(HaveOccurred())
			})

			It("refuses a change to the v1alpha1 fields alone", func() {
				promise := old.DeepCopy()
				promise.Spec.RequiredPromises = []platformv1alpha1.RequiredPromise{{Name: "kafka"}}

				_, err := validator.ValidateUpdate(ctx, old, promise)
				Expect(err).To(MatchError(ContainSubstring("edit it as v1")))
			})
		})

		It("checks every manifest of a step", func() {
			spec := specWithManifestData(`{}`)
			spec.Resource.Steps[0].Manifests = append(spec.Resource.Steps[0].Manifests, runtime.RawExtension{Raw: []byte(`{"data":"${self.spec.sise}"}`)})

			_, err := validator.ValidateCreate(ctx, v1WrittenPromiseWithSpec(spec))
			Expect(err).To(MatchError(ContainSubstring("manifests[1]: data: ")))
		})

		It("accepts a Promise without an API, as it has no requests", func() {
			spec := specWithManifestData(`{"size":"${self.spec.sise}"}`)
			spec.API = nil
			promise := &platformv1alpha1.Promise{TypeMeta: metav1.TypeMeta{APIVersion: platformv1alpha1.GroupVersion.String(), Kind: "Promise"}}
			Expect(convertPromiseFromV1(&platformv1.Promise{ObjectMeta: metav1.ObjectMeta{Name: "mypromise"}, Spec: spec}, promise)).To(Succeed())

			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).NotTo(HaveOccurred())
		})

		It("shortens a long refusal", func() {
			promise := v1WrittenPromiseWithSpec(specWithManifestData(`{"size":"` + strings.Repeat("${self.spec.sise}", 1000) + `"}`))

			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).To(MatchError(HaveSuffix("...")))
			Expect(len(err.Error())).To(BeNumerically("<", 1100))
		})

		It("lets a stored Promise be updated when only the compression of its v1 spec differs", func() {
			old := v1WrittenPromiseWithSpec(specWithManifestData(`{"size":"${self.spec.sise}"}`))
			promise := old.DeepCopy()
			compressed, err := base64.StdEncoding.DecodeString(old.Annotations[platformv1alpha1.V1SpecAnnotation])
			Expect(err).NotTo(HaveOccurred())
			reader, err := gzip.NewReader(bytes.NewReader(compressed))
			Expect(err).NotTo(HaveOccurred())
			plain, err := io.ReadAll(reader)
			Expect(err).NotTo(HaveOccurred())
			var stored bytes.Buffer
			writer, err := gzip.NewWriterLevel(&stored, gzip.NoCompression)
			Expect(err).NotTo(HaveOccurred())
			_, err = writer.Write(plain)
			Expect(err).NotTo(HaveOccurred())
			Expect(writer.Close()).To(Succeed())
			promise.Annotations[platformv1alpha1.V1SpecAnnotation] = base64.StdEncoding.EncodeToString(stored.Bytes())
			Expect(promise.Annotations).NotTo(Equal(old.Annotations))

			_, err = validator.ValidateUpdate(ctx, old, promise)
			Expect(err).NotTo(HaveOccurred())
		})

		It("lets a stored Promise with a bad expression be updated while its v1 spec stays the same, so it can be deleted", func() {
			old := v1WrittenPromiseWithSpec(specWithManifestData(`{"size":"${self.spec.sise}"}`))
			old.Finalizers = []string{"kratix.io/example"}
			promise := old.DeepCopy()
			promise.Finalizers = nil

			_, err := validator.ValidateUpdate(ctx, old, promise)
			Expect(err).NotTo(HaveOccurred())
		})

		It("accepts steps with valid needs", func() {
			promise := v1WrittenPromiseWithSpec(resourceSteps(pipelineStep("network"), manifestsStep("db", "network")))

			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).NotTo(HaveOccurred())
		})

		It("accepts multiple steps with valid delete pipelines", func() {
			promise := v1WrittenPromiseWithSpec(resourceSteps(pipelineStepWithDelete("network"), pipelineStepWithDelete("db")))

			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).NotTo(HaveOccurred())
		})

		It("admits rbac.serviceAccount", func() {
			promise := v1WrittenPromise(`
resource:
  steps:
    - id: provision
      pipeline:
        configure:
          containers: [{name: a, image: a}]
          rbac:
            serviceAccount: my-sa
`)
			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).NotTo(HaveOccurred())
		})

		It("still admits rbac.permissions on a Promise written as v1alpha1", func() {
			promise := newPromise()
			setPipeline(promise, platformv1alpha1.Pipeline{
				ObjectMeta: metav1.ObjectMeta{Name: "provision"},
				Spec: platformv1alpha1.PipelineSpec{
					Containers: []platformv1alpha1.Container{{Name: "a", Image: "a"}},
					RBAC: platformv1alpha1.RBAC{Permissions: []platformv1alpha1.Permission{{
						PolicyRule: rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}},
					}}},
				},
			})

			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("metadata.annotations size", func() {
		withAnnotationsOfSize := func(promise *platformv1alpha1.Promise, size int) {
			promise.Annotations = map[string]string{"big": strings.Repeat("a", size-len("big"))}
		}

		It("admits annotations of exactly 256 KiB", func() {
			promise := newPromise()
			withAnnotationsOfSize(promise, 262144)

			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).NotTo(HaveOccurred())
		})

		It("refuses annotations over 256 KiB on create and update, saying how big they are", func() {
			promise := newPromise()
			withAnnotationsOfSize(promise, 262145)

			_, err := validator.ValidateCreate(ctx, promise)
			Expect(err).To(MatchError(ContainSubstring("262145 bytes")))
			Expect(err).To(MatchError(ContainSubstring("262144")))

			_, err = validator.ValidateUpdate(ctx, oldPromise, promise)
			Expect(err).To(MatchError(ContainSubstring("262145 bytes")))
		})
	})

	When("Required Promises", func() {
		When("the required promise revision cannot be found", func() {
			It("returns warnings", func() {
				err := fakeClient.Create(context.TODO(), &platformv1alpha1.Promise{
					ObjectMeta: metav1.ObjectMeta{
						Name: "kafka",
					},
					Status: platformv1alpha1.PromiseStatus{
						Version: "v1.0.0",
					},
				})
				Expect(err).NotTo(HaveOccurred())
				promise := &platformv1alpha1.Promise{
					ObjectMeta: metav1.ObjectMeta{
						Name: "mypromise",
					},
					Spec: platformv1alpha1.PromiseSpec{
						API: nil,
						RequiredPromises: []platformv1alpha1.RequiredPromise{
							{
								Name:    "redis",
								Version: "v1.0.0",
							},
							{
								Name:    "kafka",
								Version: "v1.2.0",
							},
						},
					},
				}

				warnings, err := validator.ValidateCreate(ctx, promise)
				Expect(err).NotTo(HaveOccurred())
				Expect(warnings).To(ConsistOf(
					`Required Promise "redis" at version "v1.0.0" not installed`,
					`Required Promise "kafka" installed, but no revision found at version "v1.2.0"`,
					`Promise will not be available until the above issue(s) is resolved`,
				))

				warnings, err = validator.ValidateCreate(ctx, promise)
				Expect(err).NotTo(HaveOccurred())
				Expect(warnings).To(ConsistOf(
					`Required Promise "redis" at version "v1.0.0" not installed`,
					`Required Promise "kafka" installed, but no revision found at version "v1.2.0"`,
					`Promise will not be available until the above issue(s) is resolved`,
				))
			})
		})

		When("there are multiple revisions and the required revision is found", func() {
			It("returns no warnings", func() {
				kafka := &platformv1alpha1.Promise{
					ObjectMeta: metav1.ObjectMeta{Name: "kafka"},
					Status:     platformv1alpha1.PromiseStatus{Version: "v2.0.0"},
				}
				Expect(fakeClient.Create(context.TODO(), kafka)).To(Succeed())
				Expect(fakeClient.Create(context.TODO(), platformv1alpha1.NewPromiseRevision(kafka, "v1.2.0"))).To(Succeed())
				Expect(fakeClient.Create(context.TODO(), platformv1alpha1.NewPromiseRevision(kafka, "v2.0.0"))).To(Succeed())

				promise := &platformv1alpha1.Promise{
					ObjectMeta: metav1.ObjectMeta{Name: "mypromise"},
					Spec: platformv1alpha1.PromiseSpec{
						RequiredPromises: []platformv1alpha1.RequiredPromise{
							{Name: "kafka", Version: "v1.2.0"},
						},
					},
				}

				warnings, err := validator.ValidateCreate(ctx, promise)
				Expect(err).NotTo(HaveOccurred())
				Expect(warnings).To(BeEmpty())
			})
		})

		When("a requirement pins no version and the promise is installed", func() {
			It("returns no warnings", func() {
				kafka := &platformv1alpha1.Promise{
					ObjectMeta: metav1.ObjectMeta{Name: "kafka"},
					Status:     platformv1alpha1.PromiseStatus{Version: "i-am-a-random-version"},
				}
				Expect(fakeClient.Create(context.TODO(), kafka)).To(Succeed())

				promise := &platformv1alpha1.Promise{
					ObjectMeta: metav1.ObjectMeta{Name: "mypromise"},
					Spec: platformv1alpha1.PromiseSpec{
						RequiredPromises: []platformv1alpha1.RequiredPromise{{Name: "kafka"}},
					},
				}

				warnings, err := validator.ValidateCreate(ctx, promise)
				Expect(err).NotTo(HaveOccurred())
				Expect(warnings).To(BeEmpty())
			})
		})

		When("the dependencies are installed at the defined versions", func() {
			It("returns no errors", func() {
				kafka := &platformv1alpha1.Promise{
					ObjectMeta: metav1.ObjectMeta{
						Name: "kafka",
					},
					Status: platformv1alpha1.PromiseStatus{

						Version: "v1.2.0",
					},
				}
				err := fakeClient.Create(context.TODO(), kafka)
				Expect(err).NotTo(HaveOccurred())
				Expect(fakeClient.Create(context.TODO(), platformv1alpha1.NewPromiseRevision(kafka, "v1.2.0"))).To(Succeed())
				promise := &platformv1alpha1.Promise{
					ObjectMeta: metav1.ObjectMeta{
						Name: "mypromise",
					},
					Spec: platformv1alpha1.PromiseSpec{
						API: nil,
						RequiredPromises: []platformv1alpha1.RequiredPromise{
							{
								Name:    "kafka",
								Version: "v1.2.0",
							},
						},
					},
				}

				warnings, err := validator.ValidateCreate(ctx, promise)
				Expect(err).NotTo(HaveOccurred())
				Expect(warnings).To(BeEmpty())

				warnings, err = validator.ValidateUpdate(ctx, promise, promise)
				Expect(err).NotTo(HaveOccurred())
				Expect(warnings).To(BeEmpty())
			})
		})
	})
})

// rejectJobsInMissingNamespaces fails a Job create in a namespace that does not exist, as the API server does
// and the fake client does not. It records the namespace of every Job it lets through.
func rejectJobsInMissingNamespaces(jobNamespaces *[]string) func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
	return func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if _, ok := obj.(*batchv1.Job); ok {
			err := c.Get(ctx, client.ObjectKey{Name: obj.GetNamespace()}, &corev1.Namespace{})
			if err != nil {
				return err
			}
			*jobNamespaces = append(*jobNamespaces, obj.GetNamespace())
		}
		return c.Create(ctx, obj, opts...)
	}
}

func randomishString(length int) string {
	bufLen := 1 + length>>1 // half of length plus 1
	buf := make([]byte, bufLen)
	for i := range bufLen {
		buf[i] = byte(rand.IntN(255))
	}
	return fmt.Sprintf("%x", buf)[:length]
}

func setPipeline(promise *platformv1alpha1.Promise, pipeline platformv1alpha1.Pipeline) {
	objMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&pipeline)
	Expect(err).NotTo(HaveOccurred())
	unstructuredPipeline := unstructured.Unstructured{Object: objMap}
	unstructuredPipeline.SetAPIVersion("platform.kratix.io/v1alpha1")
	unstructuredPipeline.SetKind("Pipeline")
	promise.Spec.Workflows.Resource.Configure = []unstructured.Unstructured{unstructuredPipeline}
}

func convertPromiseFromV1(src *platformv1.Promise, dst *platformv1alpha1.Promise) error {
	promiseScheme := runtime.NewScheme()
	if err := platformv1alpha1.AddToScheme(promiseScheme); err != nil {
		return err
	}
	if err := platformv1.AddToScheme(promiseScheme); err != nil {
		return err
	}
	converter, err := conversion.NewPromiseConverter()(promiseScheme)
	if err != nil {
		return err
	}
	src = src.DeepCopy()
	src.TypeMeta = metav1.TypeMeta{APIVersion: platformv1.SchemeGroupVersion.String(), Kind: "Promise"}
	dst.TypeMeta = metav1.TypeMeta{APIVersion: platformv1alpha1.GroupVersion.String(), Kind: "Promise"}
	return converter.ConvertObject(context.Background(), src, dst)
}

func resourceSteps(steps ...platformv1.Step) platformv1.PromiseSpec {
	return platformv1.PromiseSpec{Resource: platformv1.StepsSpec{Steps: steps}}
}

func specWithManifestData(data string) platformv1.PromiseSpec {
	spec := resourceSteps(platformv1.Step{ID: "config", Manifests: []runtime.RawExtension{
		{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"config"},"data":` + data + `}`)},
	}})
	versionSchema := func(field string) string {
		return `"schema":{"openAPIV3Schema":{"type":"object","properties":{"spec":{"type":"object","properties":{"` + field + `":{"type":"integer"}}}}}}`
	}
	spec.API = &runtime.RawExtension{Raw: []byte(`{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition",` +
		`"metadata":{"name":"databases.acme.org"},"spec":{"group":"acme.org","scope":"Namespaced",` +
		`"names":{"kind":"Database","plural":"databases","singular":"database"},"versions":[` +
		`{"name":"v1alpha1","served":true,"storage":false,` + versionSchema("oldSize") + `},` +
		`{"name":"v1","served":true,"storage":true,` + versionSchema("size") + `}]}}`)}
	return spec
}

func promiseSteps(steps ...platformv1.Step) platformv1.PromiseSpec {
	return platformv1.PromiseSpec{Promise: platformv1.StepsSpec{Steps: steps}}
}

func pipelineStep(id string, needs ...string) platformv1.Step {
	return platformv1.Step{ID: id, Needs: needs, Pipeline: &platformv1.PipelineStep{
		Configure: &platformv1alpha1.PipelineSpec{Containers: []platformv1alpha1.Container{{Name: "a", Image: "a"}}},
	}}
}

func pipelineStepWithDelete(id string) platformv1.Step {
	step := pipelineStep(id)
	step.Pipeline.Delete = step.Pipeline.Configure
	return step
}

func manifestsStep(id string, needs ...string) platformv1.Step {
	return platformv1.Step{ID: id, Needs: needs, Manifests: []runtime.RawExtension{
		{Raw: []byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"dbs"}}`)},
	}}
}
