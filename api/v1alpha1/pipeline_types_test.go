package v1alpha1_test

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gstruct"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/ptr"
	"github.com/syntasso/kratix/internal/telemetry"
	"github.com/syntasso/kratix/lib/hash"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Pipeline", func() {
	var (
		pipeline                     *v1alpha1.Pipeline
		promise                      *v1alpha1.Promise
		promiseCrd                   *apiextensionsv1.CustomResourceDefinition
		resourceRequest              *unstructured.Unstructured
		globalDefaultSecurityContext *corev1.SecurityContext
		defaultKratixSecurityContext = &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr.False(),
			RunAsNonRoot:             ptr.True(),
			Privileged:               ptr.False(),
			Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{"ALL"},
			},
			SeccompProfile: &corev1.SeccompProfile{
				Type: "RuntimeDefault",
			},
		}
	)

	BeforeEach(func() {
		secretRef := &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "secretName"}}

		pipeline = &v1alpha1.Pipeline{
			ObjectMeta: metav1.ObjectMeta{
				Name: "pipelineName",
				Labels: map[string]string{
					"user-provided-label": "label-value",
				},
				Annotations: map[string]string{
					"user-provided-annotation": "annotation-value",
				},
			},
			Spec: v1alpha1.PipelineSpec{
				Containers: []v1alpha1.Container{
					{
						Name:            "container-0",
						Image:           "container-0-image",
						Args:            []string{"arg1", "arg2"},
						Command:         []string{"command1", "command2"},
						Env:             []corev1.EnvVar{{Name: "env1", Value: "value1"}},
						EnvFrom:         []corev1.EnvFromSource{{Prefix: "prefix1", SecretRef: secretRef}},
						VolumeMounts:    []corev1.VolumeMount{{Name: "customVolume", MountPath: "/mount/path"}},
						ImagePullPolicy: "Always",
						SecurityContext: &corev1.SecurityContext{
							Privileged: ptr.To(true),
						},
					},
					{Name: "container-1", Image: "container-1-image"},
				},
				ImagePullSecrets: []corev1.LocalObjectReference{{Name: "imagePullSecret"}},
				NodeSelector:     map[string]string{"customNodeSelector": "nodeValue"},
				Tolerations:      []corev1.Toleration{{Key: "customToleration", Operator: "Equal", Value: "nodeValue", Effect: "NoSchedule"}},
				Volumes:          []corev1.Volume{{Name: "customVolume", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
			},
		}

		globalDefaultSecurityContext = &corev1.SecurityContext{
			Privileged: ptr.To(false),
		}
		v1alpha1.DefaultUserProvidedContainersSecurityContext = globalDefaultSecurityContext
		v1alpha1.DefaultImagePullPolicy = ""
		v1alpha1.DefaultRestartPolicy = corev1.RestartPolicyOnFailure
		v1alpha1.DefaultJobBackoffLimit = nil
		v1alpha1.KratixConfigJobTTLSecondsAfterFinished = nil
		v1alpha1.DefaultResourceRequirements = &corev1.ResourceRequirements{
			Requests: corev1.ResourceList{ //nolint:exhaustive
				corev1.ResourceCPU:              resource.MustParse("100m"),
				corev1.ResourceMemory:           resource.MustParse("128Mi"),
				corev1.ResourceEphemeralStorage: resource.MustParse("128Mi"),
			},
			Limits: corev1.ResourceList{ //nolint:exhaustive
				corev1.ResourceCPU:              resource.MustParse("200m"),
				corev1.ResourceMemory:           resource.MustParse("256Mi"),
				corev1.ResourceEphemeralStorage: resource.MustParse("256Mi"),
			},
		}
		promiseCrd = &apiextensionsv1.CustomResourceDefinition{
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{
				Group: "promise.crd.group",
				Names: apiextensionsv1.CustomResourceDefinitionNames{
					Singular: "promiseCrd",
					Plural:   "promiseCrdPlural",
				},
				Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
					{Name: "v1"},
				},
			},
		}

		rawCrd, err := json.Marshal(promiseCrd)
		Expect(err).ToNot(HaveOccurred())
		promise = &v1alpha1.Promise{
			TypeMeta: metav1.TypeMeta{
				APIVersion: "fake.promise.group/v1",
				Kind:       "Promise",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name: "promiseName",
			},
			Spec: v1alpha1.PromiseSpec{
				DestinationSelectors: []v1alpha1.PromiseScheduling{
					{MatchLabels: map[string]string{"label": "value"}},
					{MatchLabels: map[string]string{"another-label": "another-value"}},
				},
				API: &runtime.RawExtension{Raw: rawCrd},
			},
		}

		resourceRequest = &unstructured.Unstructured{
			Object: map[string]interface{}{
				"apiVersion": "promise.crd.group/v1",
				"kind":       "promisecrd",
				"metadata": map[string]interface{}{
					"name":      "resourceName",
					"namespace": "a-namespace",
				},
			},
		}
	})

	Describe("Pipeline Factory Constructors", func() {
		Describe("ForPromise", func() {
			It("sets the appropriate fields", func() {
				f := pipeline.ForPromise(promise, v1alpha1.WorkflowActionConfigure)
				Expect(f).ToNot(BeNil())
				Expect(f.ID).To(Equal(promise.GetName() + "-promise-configure-pipelineName"))
				Expect(f.Promise).To(Equal(promise))
				Expect(f.ResourceRequest).To(BeNil())
				Expect(f.Pipeline).To(Equal(pipeline))
				Expect(f.Namespace).To(Equal(v1alpha1.SystemNamespace))
				Expect(f.WorkflowAction).To(Equal(v1alpha1.WorkflowActionConfigure))
				Expect(f.WorkflowType).To(Equal(v1alpha1.WorkflowTypePromise))
				Expect(f.ClusterScoped).To(BeTrue())
				Expect(f.ResourceWorkflow).To(BeFalse())
				Expect(f.CRDPlural).To(Equal("promises"))
			})

			When("promise workflow config pipelineNamespace is set", func() {
				It("uses that namespace", func() {
					promise.Spec.Workflows.Config.PipelineNamespace = "whale"
					f := pipeline.ForPromise(promise, v1alpha1.WorkflowActionConfigure)
					Expect(f).ToNot(BeNil())
					Expect(f.Namespace).To(Equal("whale"))
				})
			})

			When("the Promise pipelineNamespace is set", func() {
				It("uses that namespace", func() {
					promise.Spec.Workflows.Config.Promise = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: "dolphin"}
					f := pipeline.ForPromise(promise, v1alpha1.WorkflowActionConfigure)
					Expect(f.Namespace).To(Equal("dolphin"))
				})
			})

			When("only the resource pipelineNamespace is set", func() {
				It("uses the system namespace", func() {
					promise.Spec.Workflows.Config.Resource = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: "dolphin"}
					f := pipeline.ForPromise(promise, v1alpha1.WorkflowActionConfigure)
					Expect(f.Namespace).To(Equal(v1alpha1.SystemNamespace))
				})
			})
		})

		Describe("ForResource", func() {
			It("sets the appropriate fields", func() {
				f := pipeline.ForResource(promise, "v1.0.0", v1alpha1.WorkflowActionConfigure, resourceRequest, false)
				Expect(f).ToNot(BeNil())
				Expect(f.ID).To(Equal(promise.GetName() + "-resource-configure-pipelineName"))
				Expect(f.Promise).To(Equal(promise))
				Expect(f.ResourceRequest).To(Equal(resourceRequest))
				Expect(f.Pipeline).To(Equal(pipeline))
				Expect(f.Namespace).To(Equal(resourceRequest.GetNamespace()))
				Expect(f.WorkflowAction).To(Equal(v1alpha1.WorkflowActionConfigure))
				Expect(f.WorkflowType).To(Equal(v1alpha1.WorkflowTypeResource))
				Expect(f.ClusterScoped).To(BeFalse())
				Expect(f.ResourceWorkflow).To(BeTrue())
				Expect(f.CRDPlural).To(Equal("promiseCrdPlural"))
				Expect(f.PromiseVersion).To(Equal("v1.0.0"))
			})

			It("sets ClusterScoped to true if the promise API is cluster scoped", func() {
				promiseCrd.Spec.Scope = apiextensionsv1.ClusterScoped
				rawCrd, err := json.Marshal(promiseCrd)
				Expect(err).ToNot(HaveOccurred())
				promise.Spec.API = &runtime.RawExtension{Raw: rawCrd}

				f := pipeline.ForResource(promise, "v1.0.0", v1alpha1.WorkflowActionConfigure, resourceRequest, false)
				Expect(f.ClusterScoped).To(BeTrue())
			})

			When("promise workflow config pipelineNamespace is set", func() {
				It("uses that namespace", func() {
					promise.Spec.Workflows.Config.PipelineNamespace = "whale"
					f := pipeline.ForResource(promise, "v1.0.0", v1alpha1.WorkflowActionConfigure, resourceRequest, false)
					Expect(f).ToNot(BeNil())
					Expect(f.Namespace).To(Equal("whale"))
				})
			})

			When("the resource pipelineNamespace is set", func() {
				It("uses that namespace", func() {
					promise.Spec.Workflows.Config.Resource = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: "dolphin"}
					f := pipeline.ForResource(promise, "v1.0.0", v1alpha1.WorkflowActionConfigure, resourceRequest, false)
					Expect(f.Namespace).To(Equal("dolphin"))
				})
			})

			When("only the Promise pipelineNamespace is set", func() {
				It("uses the request namespace", func() {
					promise.Spec.Workflows.Config.Promise = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: "dolphin"}
					f := pipeline.ForResource(promise, "v1.0.0", v1alpha1.WorkflowActionConfigure, resourceRequest, false)
					Expect(f.Namespace).To(Equal(resourceRequest.GetNamespace()))
				})
			})
		})
	})

	Describe("PipelineFactory", func() {
		var factory *v1alpha1.PipelineFactory

		BeforeEach(func() {
			resourceRequest.SetNamespace("factoryNamespace")
			factory = &v1alpha1.PipelineFactory{
				ID:              "factoryID",
				Namespace:       "factoryNamespace",
				Promise:         promise,
				WorkflowAction:  "fakeAction",
				WorkflowType:    "fakeType",
				ResourceRequest: resourceRequest,
				Pipeline:        pipeline,
			}
		})

		Describe("Resources()", func() {
			When("generating for promise workflows", func() {
				BeforeEach(func() {
					factory.CRDPlural = "promises"
					factory.WorkflowType = "promise"
				})

				When("building for configure action", func() {
					It("returns a list of resources", func() {
						factory.WorkflowAction = v1alpha1.WorkflowActionConfigure
						env := []corev1.EnvVar{{Name: "env1", Value: "value1"}}
						resources, err := factory.Resources(env)
						Expect(err).ToNot(HaveOccurred())
						Expect(resources.Name).To(Equal(pipeline.GetName()))

						roles := resources.Shared.Roles
						bindings := resources.Shared.RoleBindings
						clusterRoles := resources.Shared.ClusterRoles
						clusterRoleBindings := resources.Shared.ClusterRoleBindings
						serviceAccount := resources.Shared.ServiceAccount
						configMap := resources.Shared.ConfigMap
						job := resources.Job

						objs := resources.GetObjects()
						Expect(objs).To(HaveLen(4))
						Expect(objs).To(ContainElements(
							serviceAccount, &clusterRoles[0], &clusterRoleBindings[0], configMap,
						))
						Expect(roles).To(BeEmpty())
						Expect(bindings).To(BeEmpty())

						Expect(serviceAccount.GetName()).To(Equal("factoryID"))
						Expect(resources.Job.Name).To(HavePrefix("kratix-%s-%s", promise.GetName(), pipeline.GetName()))

						job.Name = resources.Job.Name
						Expect(resources.Job).To(Equal(job))

						matchClusterRolesAndBindings(clusterRoles, clusterRoleBindings, factory, serviceAccount)

						Expect(configMap).ToNot(BeNil())
						matchConfigureConfigMap(configMap, factory)

						Expect(resources.WorkflowType).To(Equal(factory.WorkflowType))
						Expect(resources.WorkflowAction).To(Equal(factory.WorkflowAction))
					})
				})

				When("building for delete action", func() {
					It("should return a list of resources", func() {
						factory.WorkflowAction = v1alpha1.WorkflowActionDelete
						env := []corev1.EnvVar{{Name: "env1", Value: "value1"}}
						resources, err := factory.Resources(env)
						Expect(err).ToNot(HaveOccurred())
						Expect(resources.Name).To(Equal(pipeline.GetName()))

						roles := resources.Shared.Roles
						bindings := resources.Shared.RoleBindings
						clusterRoles := resources.Shared.ClusterRoles
						clusterRoleBindings := resources.Shared.ClusterRoleBindings
						serviceAccount := resources.Shared.ServiceAccount
						configMap := resources.Shared.ConfigMap
						job := resources.Job

						objs := resources.GetObjects()
						Expect(objs).To(HaveLen(3))
						Expect(objs).To(ContainElements(
							serviceAccount, &clusterRoles[0], &clusterRoleBindings[0],
						))
						Expect(roles).To(BeEmpty())
						Expect(bindings).To(BeEmpty())

						Expect(resources.Job.Name).To(HavePrefix("kratix-%s-%s", promise.GetName(), pipeline.GetName()))
						job.Name = resources.Job.Name
						Expect(resources.Job).To(Equal(job))

						matchClusterRolesAndBindings(clusterRoles, clusterRoleBindings, factory, serviceAccount)
						Expect(configMap).To(BeNil())

						Expect(resources.WorkflowType).To(Equal(factory.WorkflowType))
						Expect(resources.WorkflowAction).To(Equal(factory.WorkflowAction))
					})
				})
			})

			When("generating for resource workflows", func() {
				BeforeEach(func() {
					factory.ResourceWorkflow = true
					factory.WorkflowType = "resource"
					factory.CRDPlural = "promiseCrdPlural"
				})

				DescribeTable("generates the appropriate resources for action", func(action v1alpha1.Action, expectedNumObjects int, expectedConfigMap bool, expectedClusterRoles bool) {
					factory.WorkflowAction = action
					env := []corev1.EnvVar{{Name: "env1", Value: "value1"}}
					resources, err := factory.Resources(env)
					Expect(err).ToNot(HaveOccurred())
					Expect(resources.Name).To(Equal(pipeline.GetName()))

					roles := resources.Shared.Roles
					bindings := resources.Shared.RoleBindings
					clusterRoles := resources.Shared.ClusterRoles
					clusterRoleBindings := resources.Shared.ClusterRoleBindings
					serviceAccount := resources.Shared.ServiceAccount
					configMap := resources.Shared.ConfigMap
					job := resources.Job

					objs := resources.GetObjects()
					Expect(objs).To(HaveLen(expectedNumObjects))
					Expect(objs).To(ContainElements(
						serviceAccount, &roles[0], &bindings[0],
					))
					if expectedClusterRoles {
						Expect(objs).To(ContainElements(
							&clusterRoles[0], &clusterRoleBindings[0],
						))
						matchClusterRolesAndBindings(clusterRoles, clusterRoleBindings, factory, serviceAccount)
					} else {
						Expect(clusterRoles).To(BeEmpty())
						Expect(clusterRoleBindings).To(BeEmpty())
					}

					Expect(resources.Job.Name).To(HavePrefix("kratix-%s-%s-%s", promise.GetName(), resourceRequest.GetName(), pipeline.GetName()))
					job.Name = resources.Job.Name
					Expect(resources.Job).To(Equal(job))

					matchResourceRolesAndBindings(roles, bindings, factory, serviceAccount, promiseCrd)
					if expectedConfigMap {
						matchConfigureConfigMap(configMap, factory)
					} else {
						Expect(configMap).To(BeNil())
					}

					Expect(resources.WorkflowType).To(Equal(factory.WorkflowType))
					Expect(resources.WorkflowAction).To(Equal(factory.WorkflowAction))
				},
					Entry("Configure", v1alpha1.WorkflowActionConfigure, 4, true, false),
					Entry("Delete", v1alpha1.WorkflowActionDelete, 3, false, false),
				)

				When("the pipeline namespace is different from the resource namespace", func() {
					It("should create a cluster role and role binding for the specific namespace", func() {
						factory.Namespace = "specific-namespace"
						factory.ResourceRequest.SetNamespace("resource-namespace")

						resources, err := factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
						Expect(resources.Name).To(Equal(pipeline.GetName()))

						Expect(resources.Shared.ClusterRoles).To(HaveLen(1))
						Expect(resources.Shared.ClusterRoles[0].Rules).To(ConsistOf(
							rbacv1.PolicyRule{
								Verbs:     []string{"get", "list", "update", "create", "patch"},
								APIGroups: []string{"promise.crd.group"},
								Resources: []string{"promiseCrdPlural", "promiseCrdPlural/status"},
							},
						))
					})
				})
			})
		})

		Describe("Job", func() {
			var resources v1alpha1.PipelineJobResources
			BeforeEach(func() {
				var err error
				factory.WorkflowAction = "configure"
				factory.CRDPlural = "promises"
				resources, err = factory.Resources(nil)
				Expect(err).ToNot(HaveOccurred())
			})

			Describe("Job Spec", func() {
				var serviceAccount *corev1.ServiceAccount

				BeforeEach(func() {
					var err error
					serviceAccount = resources.Shared.ServiceAccount
					Expect(err).ToNot(HaveOccurred())
				})

				When("building a job for a promise pipeline", func() {
					When("building a job for the configure action", func() {
						It("returns a job with the appropriate spec", func() {
							job := resources.Job
							Expect(job).ToNot(BeNil())

							Expect(job.GetName()).To(HavePrefix("kratix-%s-%s", promise.GetName(), pipeline.GetName()))
							Expect(job.GetNamespace()).To(Equal(factory.Namespace))
							for _, definedLabels := range []map[string]string{job.GetLabels(), job.Spec.Template.GetLabels()} {
								Expect(definedLabels).To(SatisfyAll(
									HaveKeyWithValue(v1alpha1.PromiseNameLabel, promise.GetName()),
									HaveKeyWithValue(v1alpha1.WorkflowTypeLabel, string(factory.WorkflowType)),
									HaveKeyWithValue(v1alpha1.WorkflowActionLabel, string(factory.WorkflowAction)),
									HaveKeyWithValue(v1alpha1.PipelineNameLabel, pipeline.GetName()),
									HaveKeyWithValue(v1alpha1.KratixResourceHashLabel, promiseHash(promise)),
									HaveKeyWithValue(v1alpha1.ManagedByLabel, v1alpha1.ManagedByLabelValue),
									Not(HaveKey(v1alpha1.ResourceNameLabel)),
									Not(HaveKey(v1alpha1.ResourceNamespaceLabel)),
								))
							}
							podSpec := job.Spec.Template.Spec
							Expect(podSpec.ServiceAccountName).To(Equal(serviceAccount.GetName()))
							Expect(podSpec.ImagePullSecrets).To(ConsistOf(pipeline.Spec.ImagePullSecrets))
							Expect(podSpec.InitContainers).To(HaveLen(4))
							var initContainerNames []string
							var initContainerImages []string
							for _, container := range podSpec.InitContainers {
								initContainerNames = append(initContainerNames, container.Name)
								initContainerImages = append(initContainerImages, container.Image)
							}
							Expect(initContainerNames).To(Equal([]string{
								"reader",
								pipeline.Spec.Containers[0].Name,
								pipeline.Spec.Containers[1].Name,
								"work-writer",
							}))

							Expect(podSpec.InitContainers[0].SecurityContext).To(Equal(defaultKratixSecurityContext))
							Expect(podSpec.InitContainers[len(podSpec.InitContainers)-1].SecurityContext).To(Equal(defaultKratixSecurityContext))
							Expect(podSpec.Containers[0].SecurityContext).To(Equal(defaultKratixSecurityContext))
							Expect(initContainerImages).To(Equal([]string{
								pipelineAdapterImage,
								pipeline.Spec.Containers[0].Image,
								pipeline.Spec.Containers[1].Image,
								pipelineAdapterImage,
							}))
							Expect(podSpec.Containers).To(HaveLen(1))
							Expect(podSpec.Containers[0].Name).To(Equal("status-writer"))
							Expect(podSpec.RestartPolicy).To(Equal(corev1.RestartPolicyOnFailure))
							Expect(podSpec.Volumes).To(HaveLen(5))
							var volumeNames []string
							for _, volume := range podSpec.Volumes {
								volumeNames = append(volumeNames, volume.Name)
							}
							Expect(volumeNames).To(ConsistOf(
								"promise-scheduling",
								"shared-input", "shared-output", "shared-metadata",
								pipeline.Spec.Volumes[0].Name,
							))
							Expect(podSpec.NodeSelector).To(HaveLen(1))
							Expect(podSpec.NodeSelector["customNodeSelector"]).To(Equal("nodeValue"))
							Expect(podSpec.Tolerations).To(HaveLen(1))
							Expect(podSpec.Tolerations[0].Key).To(Equal("customToleration"))
						})
					})

					When("building a job for the delete action", func() {
						BeforeEach(func() {
							factory.WorkflowAction = v1alpha1.WorkflowActionDelete
							var err error
							resources, err = factory.Resources(nil)
							Expect(err).ToNot(HaveOccurred())
						})

						It("returns a job with the appropriate spec", func() {
							job := resources.Job
							Expect(job).ToNot(BeNil())

							podSpec := job.Spec.Template.Spec
							Expect(podSpec.InitContainers).To(HaveLen(3))
							var initContainerNames []string
							for _, container := range podSpec.InitContainers {
								initContainerNames = append(initContainerNames, container.Name)
							}
							Expect(initContainerNames).To(Equal([]string{"reader", pipeline.Spec.Containers[0].Name, pipeline.Spec.Containers[1].Name}))
							Expect(podSpec.Containers).To(HaveLen(1))
							Expect(podSpec.Containers[0].Name).To(Equal("status-writer"))
						})

						It("includes a status-writer so the pipeline can signal a wait before works are deleted", func() {
							var containerNames []string
							for _, c := range resources.Job.Spec.Template.Spec.Containers {
								containerNames = append(containerNames, c.Name)
							}
							Expect(containerNames).To(ContainElement("status-writer"))
						})
					})
				})

				When("building a job for a resource pipeline", func() {
					When("building a job for the configure action", func() {
						BeforeEach(func() {
							factory.ResourceWorkflow = true
							var err error
							resources, err = factory.Resources(nil)
							Expect(err).ToNot(HaveOccurred())
						})

						It("returns a job with the appropriate spec", func() {
							job := resources.Job
							Expect(job).ToNot(BeNil())

							Expect(job.GetName()).To(HavePrefix("kratix-%s-%s-%s", promise.GetName(), resourceRequest.GetName(), pipeline.GetName()))
							podTemplate := job.Spec.Template
							Expect(job.GetNamespace()).To(Equal(factory.Namespace))
							for _, definedLabels := range []map[string]string{job.GetLabels(), podTemplate.GetLabels()} {
								Expect(definedLabels).To(SatisfyAll(
									HaveKeyWithValue(v1alpha1.PromiseNameLabel, promise.GetName()),
									HaveKeyWithValue(v1alpha1.WorkflowTypeLabel, string(factory.WorkflowType)),
									HaveKeyWithValue(v1alpha1.WorkflowActionLabel, string(factory.WorkflowAction)),
									HaveKeyWithValue(v1alpha1.PipelineNameLabel, pipeline.GetName()),
									HaveKeyWithValue(v1alpha1.KratixResourceHashLabel, combinedHash(promiseHash(promise), resourceHash(resourceRequest))),
									HaveKeyWithValue(v1alpha1.ManagedByLabel, v1alpha1.ManagedByLabelValue),
									HaveKeyWithValue(v1alpha1.ResourceNameLabel, resourceRequest.GetName()),
									Not(HaveKey(v1alpha1.ResourceNamespaceLabel)),
								))
							}

							By("injecting the pipeline labels and annotations into the templated pod", func() {
								for key, val := range pipeline.GetLabels() {
									Expect(podTemplate.GetLabels()).To(HaveKeyWithValue(key, val))
								}
								for key, val := range pipeline.GetAnnotations() {
									Expect(podTemplate.GetAnnotations()).To(HaveKeyWithValue(key, val))
								}
							})

							podSpec := podTemplate.Spec
							Expect(podSpec.ServiceAccountName).To(Equal(serviceAccount.GetName()))
							Expect(podSpec.ImagePullSecrets).To(ConsistOf(pipeline.Spec.ImagePullSecrets))
							Expect(podSpec.InitContainers).To(HaveLen(4))
							var initContainerNames []string
							var initContainerImages []string
							for _, container := range podSpec.InitContainers {
								initContainerNames = append(initContainerNames, container.Name)
								initContainerImages = append(initContainerImages, container.Image)
							}
							Expect(initContainerNames).To(Equal([]string{
								"reader",
								pipeline.Spec.Containers[0].Name,
								pipeline.Spec.Containers[1].Name,
								"work-writer",
							}))
							Expect(initContainerImages).To(Equal([]string{
								pipelineAdapterImage,
								pipeline.Spec.Containers[0].Image,
								pipeline.Spec.Containers[1].Image,
								pipelineAdapterImage,
							}))
							Expect(podSpec.Containers).To(HaveLen(1))
							Expect(podSpec.Containers[0].Name).To(Equal("status-writer"))
							Expect(podSpec.RestartPolicy).To(Equal(corev1.RestartPolicyOnFailure))
							Expect(podSpec.Volumes).To(HaveLen(5))
							var volumeNames []string
							for _, volume := range podSpec.Volumes {
								volumeNames = append(volumeNames, volume.Name)
							}
							Expect(volumeNames).To(ConsistOf(
								"promise-scheduling",
								"shared-input", "shared-output", "shared-metadata",
								pipeline.Spec.Volumes[0].Name,
							))
							Expect(podSpec.NodeSelector).To(HaveLen(1))
							Expect(podSpec.NodeSelector["customNodeSelector"]).To(Equal("nodeValue"))
							Expect(podSpec.Tolerations).To(HaveLen(1))
							Expect(podSpec.Tolerations[0].Key).To(Equal("customToleration"))
						})
					})

					When("building a job for the delete action", func() {
						BeforeEach(func() {
							factory.WorkflowAction = v1alpha1.WorkflowActionDelete
							var err error
							resources, err = factory.Resources(nil)
							Expect(err).ToNot(HaveOccurred())
						})

						It("returns a job with the appropriate spec", func() {
							job := resources.Job
							Expect(job).ToNot(BeNil())

							podTemplate := job.Spec.Template
							By("injecting the pipeline labels and annotations into the templated pod", func() {
								for key, val := range pipeline.GetLabels() {
									Expect(podTemplate.GetLabels()).To(HaveKeyWithValue(key, val))
								}
								for key, val := range pipeline.GetAnnotations() {
									Expect(podTemplate.GetAnnotations()).To(HaveKeyWithValue(key, val))
								}
							})

							podSpec := podTemplate.Spec
							Expect(podSpec.InitContainers).To(HaveLen(3))
							var initContainerNames []string
							for _, container := range podSpec.InitContainers {
								initContainerNames = append(initContainerNames, container.Name)
							}
							Expect(initContainerNames).To(Equal([]string{"reader", pipeline.Spec.Containers[0].Name, pipeline.Spec.Containers[1].Name}))
							Expect(podSpec.Containers).To(HaveLen(1))
							Expect(podSpec.Containers[0].Name).To(Equal("status-writer"))
						})

						It("includes a status-writer so the pipeline can signal a wait before works are deleted", func() {
							var containerNames []string
							for _, c := range resources.Job.Spec.Template.Spec.Containers {
								containerNames = append(containerNames, c.Name)
							}
							Expect(containerNames).To(ContainElement("status-writer"))
						})
					})
				})
			})

			Describe("BackoffLimit", func() {
				When("a global default backoff limit is set", func() {
					BeforeEach(func() {
						v1alpha1.DefaultJobBackoffLimit = ptr.To(int32(4))
					})

					It("sets the job backoff limit to the global default", func() {
						resources, err := factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
						Expect(resources.Job.Spec.BackoffLimit).ToNot(BeNil())
						Expect(*resources.Job.Spec.BackoffLimit).To(Equal(int32(4)))
					})
				})

				When("the pipeline specifies a backoff limit", func() {
					BeforeEach(func() {
						pipeline.Spec.JobOptions.BackoffLimit = ptr.To(int32(2))
					})

					It("uses the pipeline value", func() {
						resources, err := factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
						Expect(resources.Job.Spec.BackoffLimit).ToNot(BeNil())
						Expect(*resources.Job.Spec.BackoffLimit).To(Equal(int32(2)))
					})
				})

				When("both global and pipeline backoff limits are set", func() {
					BeforeEach(func() {
						v1alpha1.DefaultJobBackoffLimit = ptr.To(int32(5))
						pipeline.Spec.JobOptions.BackoffLimit = ptr.To(int32(1))
					})

					It("gives precedence to the pipeline value", func() {
						resources, err := factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
						Expect(resources.Job.Spec.BackoffLimit).ToNot(BeNil())
						Expect(*resources.Job.Spec.BackoffLimit).To(Equal(int32(1)))
					})
				})

				When("no backoff limit is specified", func() {
					BeforeEach(func() {
						v1alpha1.DefaultJobBackoffLimit = nil
						pipeline.Spec.JobOptions.BackoffLimit = nil
					})

					It("should not set the job backoff limit", func() {
						resources, err := factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
						Expect(resources.Job.Spec.BackoffLimit).To(BeNil())
					})
				})
			})

			Describe("TTLSecondsAfterFinished", func() {
				It("uses the Kratix Config value", func() {
					v1alpha1.KratixConfigJobTTLSecondsAfterFinished = ptr.To(int32(600))

					resources, err := factory.Resources(nil)

					Expect(err).ToNot(HaveOccurred())
					Expect(resources.Job.Spec.TTLSecondsAfterFinished).To(PointTo(Equal(int32(600))))
				})

				It("uses the pipeline value instead of the Kratix Config value", func() {
					v1alpha1.KratixConfigJobTTLSecondsAfterFinished = ptr.To(int32(600))
					pipeline.Spec.JobOptions.TTLSecondsAfterFinished = ptr.To(int32(300))

					resources, err := factory.Resources(nil)

					Expect(err).ToNot(HaveOccurred())
					Expect(resources.Job.Spec.TTLSecondsAfterFinished).To(PointTo(Equal(int32(300))))
				})

				It("leaves the value unset when no TTL is configured", func() {
					resources, err := factory.Resources(nil)

					Expect(err).ToNot(HaveOccurred())
					Expect(resources.Job.Spec.TTLSecondsAfterFinished).To(BeNil())
				})
			})

			Describe("RestartPolicy", func() {
				When("a global default restart policy is set", func() {
					BeforeEach(func() {
						v1alpha1.DefaultRestartPolicy = corev1.RestartPolicyNever
					})

					It("sets the job restart policy to the global default", func() {
						resources, err := factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
						Expect(resources.Job.Spec.Template.Spec.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
					})
				})

				When("the pipeline specifies a restart policy", func() {
					BeforeEach(func() {
						pipeline.Spec.RestartPolicy = corev1.RestartPolicyAlways
					})

					It("uses the pipeline value", func() {
						resources, err := factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
						Expect(resources.Job.Spec.Template.Spec.RestartPolicy).To(Equal(corev1.RestartPolicyAlways))
					})
				})

				When("both global and pipeline restart policies are set", func() {
					BeforeEach(func() {
						v1alpha1.DefaultRestartPolicy = corev1.RestartPolicyNever
						pipeline.Spec.RestartPolicy = corev1.RestartPolicyAlways
					})

					It("gives precedence to the pipeline value", func() {
						resources, err := factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
						Expect(resources.Job.Spec.Template.Spec.RestartPolicy).To(Equal(corev1.RestartPolicyAlways))
					})
				})

				When("no restart policy is specified", func() {
					It("falls back to the previous default restart policy", func() {
						resources, err := factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
						Expect(resources.Job.Spec.Template.Spec.RestartPolicy).To(Equal(corev1.RestartPolicyOnFailure))
					})
				})
			})

			Describe("Owner references", func() {
				When("building a job for a promise workflow", func() {
					BeforeEach(func() {
						promise.SetUID("promise-uid")
						var err error
						resources, err = factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
					})

					It("sets the promise as the owner reference on the job", func() {
						Expect(resources.Job.GetOwnerReferences()).To(HaveLen(1))
						ownerRef := resources.Job.GetOwnerReferences()[0]
						Expect(string(ownerRef.UID)).To(Equal("promise-uid"))
						Expect(ownerRef.Name).To(Equal(promise.GetName()))
						Expect(ownerRef.Kind).To(Equal("Promise"))
					})
				})

				When("building a job for a resource workflow", func() {
					BeforeEach(func() {
						resourceRequest.SetUID("resource-uid")
						factory.ResourceWorkflow = true
						var err error
						resources, err = factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
					})

					It("sets the resource request as the owner reference on the job", func() {
						Expect(resources.Job.GetOwnerReferences()).To(HaveLen(1))
						ownerRef := resources.Job.GetOwnerReferences()[0]
						Expect(string(ownerRef.UID)).To(Equal("resource-uid"))
						Expect(ownerRef.Name).To(Equal(resourceRequest.GetName()))
						Expect(ownerRef.Kind).To(Equal("promisecrd"))
						Expect(ownerRef.Controller).To(BeNil())
					})
				})

				When("the pipeline namespace differs from the resource request namespace", func() {
					BeforeEach(func() {
						factory.ResourceWorkflow = true
						factory.Namespace = "pipeline-namespace"
						resourceRequest.SetNamespace("resource-namespace")
						var err error
						resources, err = factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
					})

					It("does not set an owner reference on the job", func() {
						Expect(resources.Job.GetOwnerReferences()).To(BeEmpty())
					})
				})
			})

			Describe("Default Volumes", func() {
				It("returns a list of volumes that contains default volumes", func() {
					volumes := resources.Job.Spec.Template.Spec.Volumes
					volumeMounts := resources.Job.Spec.Template.Spec.InitContainers[1].VolumeMounts
					Expect(volumes).To(HaveLen(5))
					Expect(volumeMounts).To(HaveLen(4))
					emptyDir := corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
					Expect(volumes).To(ContainElements(
						corev1.Volume{Name: "shared-input", VolumeSource: emptyDir},
						corev1.Volume{Name: "shared-output", VolumeSource: emptyDir},
						corev1.Volume{Name: "shared-metadata", VolumeSource: emptyDir},
						corev1.Volume{
							Name: "promise-scheduling",
							VolumeSource: corev1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{Name: resources.Shared.ConfigMap.GetName()},
									Items: []corev1.KeyToPath{
										{Key: "destinationSelectors", Path: "promise-scheduling"},
									},
								},
							},
						},
					))
					Expect(volumeMounts).To(ContainElements(
						corev1.VolumeMount{Name: "shared-input", MountPath: "/kratix/input", ReadOnly: true},
						corev1.VolumeMount{Name: "shared-output", MountPath: "/kratix/output"},
						corev1.VolumeMount{Name: "shared-metadata", MountPath: "/kratix/metadata"},
					))
				})
			})

			Describe("DefaultEnvVars", func() {
				It("should return a list of default environment variables", func() {
					envVars := resources.Job.Spec.Template.Spec.InitContainers[1].Env
					Expect(envVars).To(HaveLen(13))
					Expect(envVars).To(ContainElements(
						corev1.EnvVar{Name: "KRATIX_WORKFLOW_ACTION", Value: "configure"},
						corev1.EnvVar{Name: "KRATIX_WORKFLOW_TYPE", Value: "fakeType"},
						corev1.EnvVar{Name: "KRATIX_PROMISE_NAME", Value: promise.GetName()},
						corev1.EnvVar{Name: "KRATIX_PIPELINE_NAME", Value: "pipelineName"},
						corev1.EnvVar{Name: "KRATIX_PROMISE_VERSION", Value: ""},
					))

					// TODO: Expected because Promise is default, should test for RR
					Expect(envVars).To(ContainElements(
						corev1.EnvVar{Name: "KRATIX_OBJECT_GROUP", Value: promise.GroupVersionKind().Group},
						corev1.EnvVar{Name: "KRATIX_OBJECT_NAME", Value: promise.GetName()},
						corev1.EnvVar{Name: "KRATIX_OBJECT_VERSION", Value: promise.GroupVersionKind().Version},
						corev1.EnvVar{Name: "KRATIX_OBJECT_NAMESPACE", Value: ""},
						corev1.EnvVar{Name: "KRATIX_OBJECT_KIND", Value: "Promise"},
						corev1.EnvVar{Name: "KRATIX_CRD_PLURAL", Value: "promises"},
					))

					var clusterScoped corev1.EnvVar
					for _, envVar := range envVars {
						if envVar.Name == "KRATIX_CLUSTER_SCOPED" {
							clusterScoped = envVar
						}
					}
					Expect(clusterScoped.Value).ToNot(BeEmpty())
				})
			})

			DescribeTable("ReaderContainer", func(isResourceWorkflow bool, act v1alpha1.Action, additionalEnvVars []corev1.EnvVar) {
				factory.ResourceWorkflow = isResourceWorkflow
				if isResourceWorkflow {
					factory.ClusterScoped = false
					factory.CRDPlural = "promiseCrdPlural"
				} else {
					factory.ClusterScoped = true
					factory.CRDPlural = "promises"
				}
				factory.WorkflowAction = act

				var err error
				resources, err = factory.Resources(nil)
				Expect(err).ToNot(HaveOccurred())

				container := resources.Job.Spec.Template.Spec.InitContainers[0]
				Expect(container).ToNot(BeNil())
				Expect(container.Name).To(Equal("reader"))
				Expect(container.Command).To(Equal([]string{"/bin/pipeline-adapter"}))
				Expect(container.Args).To(Equal([]string{"reader"}))
				Expect(container.Image).To(Equal(pipelineAdapterImage))
				Expect(container.ImagePullPolicy).To(BeEmpty())
				Expect(container.VolumeMounts).To(ConsistOf([]corev1.VolumeMount{
					{Name: "shared-input", MountPath: "/kratix/input"},
					{Name: "shared-output", MountPath: "/kratix/output"},
				}))

				expectedEnvVars := []corev1.EnvVar{
					{Name: "KRATIX_WORKFLOW_TYPE", Value: string(factory.WorkflowType)},
					{Name: "KRATIX_CLUSTER_SCOPED", Value: fmt.Sprintf("%t", factory.ClusterScoped)},
					{Name: "KRATIX_CRD_PLURAL", Value: factory.CRDPlural},
					{Name: "KRATIX_WORKFLOW_ACTION", Value: "configure"},
					{Name: "KRATIX_PROMISE_NAME", Value: "promiseName"},
					{Name: "KRATIX_PIPELINE_NAME", Value: "pipelineName"},
					{Name: "KRATIX_PROMISE_VERSION", Value: ""},
				}

				if isResourceWorkflow {
					expectedEnvVars = append(expectedEnvVars,
						corev1.EnvVar{Name: "KRATIX_OBJECT_GROUP", Value: resourceRequest.GroupVersionKind().Group},
						corev1.EnvVar{Name: "KRATIX_OBJECT_NAME", Value: resourceRequest.GetName()},
						corev1.EnvVar{Name: "KRATIX_OBJECT_VERSION", Value: resourceRequest.GroupVersionKind().Version},
						corev1.EnvVar{Name: "KRATIX_OBJECT_NAMESPACE", Value: resourceRequest.GetNamespace()},
						corev1.EnvVar{Name: "KRATIX_OBJECT_KIND", Value: "promisecrd"},
					)
				} else {
					expectedEnvVars = append(expectedEnvVars,
						corev1.EnvVar{Name: "KRATIX_OBJECT_GROUP", Value: promise.GroupVersionKind().Group},
						corev1.EnvVar{Name: "KRATIX_OBJECT_NAME", Value: promise.GetName()},
						corev1.EnvVar{Name: "KRATIX_OBJECT_VERSION", Value: promise.GroupVersionKind().Version},
						corev1.EnvVar{Name: "KRATIX_OBJECT_NAMESPACE", Value: ""},
						corev1.EnvVar{Name: "KRATIX_OBJECT_KIND", Value: promise.GroupVersionKind().Kind},
					)
				}

				Expect(container.Env).To(ConsistOf(append(expectedEnvVars, additionalEnvVars...)))
			},
				Entry("resource configure", true, v1alpha1.WorkflowActionConfigure, nil),
				Entry("promise configure", false, v1alpha1.WorkflowActionConfigure, nil),
			)

			Context("ReaderContainer image pull policy", func() {
				When("default image pull policy is set ", func() {
					BeforeEach(func() {
						v1alpha1.DefaultImagePullPolicy = "Always"
					})

					It("set pull policy as the default", func() {
						var err error
						factory.WorkflowAction = "configure"
						resources, err = factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())

						container := resources.Job.Spec.Template.Spec.InitContainers[0]
						Expect(string(container.ImagePullPolicy)).To(Equal("Always"))
					})
				})
			})

			Describe("WorkCreatorContainer", func() {
				When("building the work creator container for a promise pipeline", func() {
					It("returns a the work creator container with the appropriate command", func() {
						containers := resources.Job.Spec.Template.Spec.InitContainers
						container := containers[len(containers)-1]
						Expect(container).ToNot(BeNil())
						Expect(container.Name).To(Equal("work-writer"))
						Expect(container.Image).To(Equal(pipelineAdapterImage))
						Expect(container.ImagePullPolicy).To(BeEmpty())
						Expect(container.Command).To(Equal([]string{"/bin/pipeline-adapter"}))
						Expect(container.Args).To(Equal([]string{
							"work-creator",
							"--workloads-directory", "/work-creator-files/input",
							"--metadata-directory", "/work-creator-files/metadata",
							"--promise-scheduling-directory", "/work-creator-files/kratix-system",
							"--promise-name", promise.GetName(),
							"--pipeline-name", pipeline.GetName(),
							"--namespace", factory.Namespace,
							"--workflow-type", string(factory.WorkflowType),
						}))
						Expect(container.VolumeMounts).To(ConsistOf(
							corev1.VolumeMount{Name: "shared-output", MountPath: "/work-creator-files/input"},
							corev1.VolumeMount{Name: "shared-metadata", MountPath: "/work-creator-files/metadata"},
							corev1.VolumeMount{Name: "promise-scheduling", MountPath: "/work-creator-files/kratix-system"},
						))
						Expect(container.Env).To(ConsistOf(
							corev1.EnvVar{
								Name: telemetry.TraceParentEnvVar,
								ValueFrom: &corev1.EnvVarSource{
									FieldRef: &corev1.ObjectFieldSelector{FieldPath: fmt.Sprintf("metadata.annotations['%s']", telemetry.TraceParentAnnotation)},
								},
							},
							corev1.EnvVar{
								Name: telemetry.TraceStateEnvVar,
								ValueFrom: &corev1.EnvVarSource{
									FieldRef: &corev1.ObjectFieldSelector{FieldPath: fmt.Sprintf("metadata.annotations['%s']", telemetry.TraceStateAnnotation)},
								},
							},
						))
					})

					When("default image pull policy is set ", func() {
						BeforeEach(func() {
							v1alpha1.DefaultImagePullPolicy = "Always"
						})

						It("set pull policy as the default", func() {
							var err error
							factory.ResourceWorkflow = false
							factory.WorkflowAction = "configure"
							resources, err = factory.Resources(nil)
							Expect(err).ToNot(HaveOccurred())

							containers := resources.Job.Spec.Template.Spec.InitContainers
							container := containers[len(containers)-1]
							Expect(string(container.ImagePullPolicy)).To(Equal("Always"))
						})
					})
				})
				When("building the work creator container for a resource pipeline", func() {
					It("returns a the work creator container with the appropriate command", func() {
						factory.ResourceWorkflow = true
						var err error
						resources, err = factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())

						containers := resources.Job.Spec.Template.Spec.InitContainers
						container := containers[len(containers)-1]

						Expect(container).ToNot(BeNil())
						Expect(container.Name).To(Equal("work-writer"))
						Expect(container.Image).To(Equal(pipelineAdapterImage))
						Expect(container.ImagePullPolicy).To(BeEmpty())
						Expect(container.Command).To(Equal([]string{"/bin/pipeline-adapter"}))
						Expect(container.Args).To(Equal([]string{
							"work-creator",
							"--workloads-directory", "/work-creator-files/input",
							"--metadata-directory", "/work-creator-files/metadata",
							"--promise-scheduling-directory", "/work-creator-files/kratix-system",
							"--promise-name", promise.GetName(),
							"--pipeline-name", pipeline.GetName(),
							"--namespace", factory.Namespace,
							"--workflow-type", string(factory.WorkflowType),
							"--resource-name", resourceRequest.GetName(),
						}))
						Expect(container.VolumeMounts).To(ConsistOf(
							corev1.VolumeMount{Name: "shared-output", MountPath: "/work-creator-files/input"},
							corev1.VolumeMount{Name: "shared-metadata", MountPath: "/work-creator-files/metadata"},
							corev1.VolumeMount{Name: "promise-scheduling", MountPath: "/work-creator-files/kratix-system"},
						))
						Expect(container.Env).To(ConsistOf(
							corev1.EnvVar{
								Name: telemetry.TraceParentEnvVar,
								ValueFrom: &corev1.EnvVarSource{
									FieldRef: &corev1.ObjectFieldSelector{FieldPath: fmt.Sprintf("metadata.annotations['%s']", telemetry.TraceParentAnnotation)},
								},
							},
							corev1.EnvVar{
								Name: telemetry.TraceStateEnvVar,
								ValueFrom: &corev1.EnvVarSource{
									FieldRef: &corev1.ObjectFieldSelector{FieldPath: fmt.Sprintf("metadata.annotations['%s']", telemetry.TraceStateAnnotation)},
								},
							},
						))
					})

					When("default image pull policy is set ", func() {
						BeforeEach(func() {
							v1alpha1.DefaultImagePullPolicy = "Never"
						})

						It("set pull policy as the default", func() {
							factory.ResourceWorkflow = true
							var err error
							resources, err = factory.Resources(nil)
							Expect(err).ToNot(HaveOccurred())

							containers := resources.Job.Spec.Template.Spec.InitContainers
							container := containers[len(containers)-1]
							Expect(string(container.ImagePullPolicy)).To(Equal("Never"))
						})
					})
				})
			})

			Describe("PipelineContainers", func() {
				It("returns the pipeline containers and volumes", func() {
					containers := resources.Job.Spec.Template.Spec.InitContainers
					volumes := resources.Job.Spec.Template.Spec.Volumes
					Expect(containers).To(HaveLen(4))
					Expect(volumes).To(HaveLen(5))

					expectedContainer0 := pipeline.Spec.Containers[0]
					Expect(containers[1]).To(MatchFields(IgnoreExtras, Fields{
						"Name":            Equal(expectedContainer0.Name),
						"Image":           Equal(expectedContainer0.Image),
						"Args":            Equal(expectedContainer0.Args),
						"Command":         Equal(expectedContainer0.Command),
						"Env":             ContainElements(expectedContainer0.Env),
						"EnvFrom":         Equal(expectedContainer0.EnvFrom),
						"VolumeMounts":    ContainElements(expectedContainer0.VolumeMounts),
						"ImagePullPolicy": Equal(expectedContainer0.ImagePullPolicy),
						"SecurityContext": Equal(expectedContainer0.SecurityContext),
					}))

					expectedContainer1 := pipeline.Spec.Containers[1]
					Expect(containers[2]).To(MatchFields(IgnoreExtras, Fields{
						"Name":            Equal(expectedContainer1.Name),
						"Image":           Equal(expectedContainer1.Image),
						"Args":            BeNil(),
						"Command":         BeNil(),
						"EnvFrom":         BeNil(),
						"ImagePullPolicy": BeEmpty(),
						"SecurityContext": Equal(globalDefaultSecurityContext),
					}))
				})

				When("neither a global or container specific security context is provided", func() {
					BeforeEach(func() {
						v1alpha1.DefaultUserProvidedContainersSecurityContext = nil
						pipeline.Spec.Containers[0].SecurityContext = nil
					})

					It("should not set a security context", func() {
						resources, err := factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
						containers := resources.Job.Spec.Template.Spec.InitContainers
						Expect(containers[1].SecurityContext).To(BeNil())
					})
				})

				When("default image pull policy is set ", func() {
					When("pipeline container has no image pull policy", func() {
						BeforeEach(func() {
							v1alpha1.DefaultImagePullPolicy = "Never"
							pipeline.Spec.Containers[0].ImagePullPolicy = ""
						})

						It("set pull policy as the default", func() {
							resources, err := factory.Resources(nil)
							Expect(err).ToNot(HaveOccurred())
							containers := resources.Job.Spec.Template.Spec.InitContainers
							Expect(string(containers[1].ImagePullPolicy)).To(Equal("Never"))
						})
					})

					When("pipeline container has image pull policy", func() {
						BeforeEach(func() {
							v1alpha1.DefaultImagePullPolicy = "Never"
							pipeline.Spec.Containers[0].ImagePullPolicy = "Always"
						})

						It("takes precedence over the default", func() {
							resources, err := factory.Resources(nil)
							Expect(err).ToNot(HaveOccurred())
							containers := resources.Job.Spec.Template.Spec.InitContainers
							Expect(string(containers[1].ImagePullPolicy)).To(Equal("Always"))
						})
					})
				})

				When("no resources are configured for a pipeline container", func() {
					It("sets the default resource requirements", func() {
						resources, err := factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
						containers := resources.Job.Spec.Template.Spec.InitContainers
						Expect(containers[1].Resources).To(Equal(corev1.ResourceRequirements{
							//nolint:exhaustive
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:              resource.MustParse("100m"),
								corev1.ResourceMemory:           resource.MustParse("128Mi"),
								corev1.ResourceEphemeralStorage: resource.MustParse("128Mi"),
							},
							//nolint:exhaustive
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:              resource.MustParse("200m"),
								corev1.ResourceMemory:           resource.MustParse("256Mi"),
								corev1.ResourceEphemeralStorage: resource.MustParse("256Mi"),
							},
						}))
					})
				})

				When("resources are configured for a pipeline container", func() {
					BeforeEach(func() {
						v1alpha1.DefaultImagePullPolicy = "Never"
						resources := corev1.ResourceRequirements{
							//nolint:exhaustive // ignored as the remaining map keys are not relevant
							Limits: corev1.ResourceList{
								corev1.ResourceMemory: resource.MustParse("64Mi"),
								corev1.ResourceCPU:    resource.MustParse("250m"),
							},
							//nolint:exhaustive // ignored as the remaining map keys are not relevant
							Requests: corev1.ResourceList{
								corev1.ResourceMemory: resource.MustParse("128Mi"),
								corev1.ResourceCPU:    resource.MustParse("500m"),
							},
							Claims: []corev1.ResourceClaim{
								{
									Name:    "pipeline-pod-claim",
									Request: "pipeline-pod-request",
								},
							},
						}
						pipeline.Spec.Containers[0].Resources = &resources
					})
					It("sets the configured resource requirements", func() {
						resources, err := factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
						containers := resources.Job.Spec.Template.Spec.InitContainers
						Expect(containers[1].Resources.Limits.Memory().String()).To(Equal("64Mi"))
						Expect(containers[1].Resources.Limits.Cpu().String()).To(Equal("250m"))
						Expect(containers[1].Resources.Requests.Memory().String()).To(Equal("128Mi"))
						Expect(containers[1].Resources.Requests.Cpu().String()).To(Equal("500m"))
						Expect(containers[1].Resources.Claims[0].Name).To(Equal("pipeline-pod-claim"))
						Expect(containers[1].Resources.Claims[0].Request).To(Equal("pipeline-pod-request"))
					})
				})
			})

			Describe("StatusWriterContainer", func() {
				BeforeEach(func() {
					factory.ResourceWorkflow = true
					factory.CRDPlural = "promiseCrdPlural"
					var err error
					resources, err = factory.Resources([]corev1.EnvVar{
						{Name: "env1", Value: "value1"},
						{Name: "env2", Value: "value2"},
					})
					Expect(err).ToNot(HaveOccurred())
				})

				It("returns the appropriate container", func() {
					container := resources.Job.Spec.Template.Spec.Containers[0]
					Expect(container).ToNot(BeNil())
					Expect(container.Name).To(Equal("status-writer"))
					Expect(container.Image).To(Equal(pipelineAdapterImage))
					Expect(container.ImagePullPolicy).To(BeEmpty())
					Expect(container.Command).To(Equal([]string{"/bin/pipeline-adapter"}))
					Expect(container.Args).To(Equal([]string{"update-status"}))
					Expect(container.Env).To(ConsistOf(
						corev1.EnvVar{Name: "KRATIX_WORKFLOW_TYPE", Value: string(factory.WorkflowType)},
						corev1.EnvVar{Name: "KRATIX_WORKFLOW_ACTION", Value: string(factory.WorkflowAction)},
						corev1.EnvVar{Name: "KRATIX_PROMISE_NAME", Value: factory.Promise.Name},
						corev1.EnvVar{Name: "KRATIX_PIPELINE_NAME", Value: factory.Pipeline.Name},
						corev1.EnvVar{Name: "KRATIX_PROMISE_VERSION", Value: ""},
						corev1.EnvVar{Name: "KRATIX_OBJECT_KIND", Value: resourceRequest.GroupVersionKind().Kind},
						corev1.EnvVar{Name: "KRATIX_OBJECT_GROUP", Value: resourceRequest.GroupVersionKind().Group},
						corev1.EnvVar{Name: "KRATIX_OBJECT_VERSION", Value: resourceRequest.GroupVersionKind().Version},
						corev1.EnvVar{Name: "KRATIX_CRD_PLURAL", Value: promiseCrd.Spec.Names.Plural},
						corev1.EnvVar{Name: "KRATIX_OBJECT_NAME", Value: resourceRequest.GetName()},
						corev1.EnvVar{Name: "KRATIX_OBJECT_NAMESPACE", Value: factory.Namespace},
						corev1.EnvVar{Name: "KRATIX_CLUSTER_SCOPED", Value: "false"},

						corev1.EnvVar{Name: "env1", Value: "value1"},
						corev1.EnvVar{Name: "env2", Value: "value2"},
					))
					Expect(container.VolumeMounts).To(ConsistOf(
						corev1.VolumeMount{Name: "shared-metadata", MountPath: "/work-creator-files/metadata"},
					))
				})

				When("default image pull policy is set ", func() {
					BeforeEach(func() {
						v1alpha1.DefaultImagePullPolicy = "Never"
					})

					It("set pull policy as the default", func() {
						resources, err := factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
						statusContainer := resources.Job.Spec.Template.Spec.Containers[0]
						Expect(string(statusContainer.ImagePullPolicy)).To(Equal("Never"))
					})
				})

				When("DefaultResourceRequirements is overridden", func() {
					BeforeEach(func() {
						v1alpha1.DefaultResourceRequirements = &corev1.ResourceRequirements{
							Requests: corev1.ResourceList{ //nolint:exhaustive
								corev1.ResourceCPU:              resource.MustParse("100m"),
								corev1.ResourceMemory:           resource.MustParse("128Mi"),
								corev1.ResourceEphemeralStorage: resource.MustParse("512Mi"),
							},
							Limits: corev1.ResourceList{ //nolint:exhaustive
								corev1.ResourceCPU:              resource.MustParse("200m"),
								corev1.ResourceMemory:           resource.MustParse("256Mi"),
								corev1.ResourceEphemeralStorage: resource.MustParse("512Mi"),
							},
						}
					})

					It("applies the overridden ephemeral-storage requests and limits to the status-writer container", func() {
						resources, err := factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
						container := resources.Job.Spec.Template.Spec.Containers[0]
						Expect(container.Name).To(Equal("status-writer"))
						Expect(container.Resources.Requests.StorageEphemeral().String()).To(Equal("512Mi"))
						Expect(container.Resources.Limits.StorageEphemeral().String()).To(Equal("512Mi"))
					})

					It("does not affect the default ephemeral-storage values after reset", func() {
						Expect(v1alpha1.DefaultResourceRequirements.Requests.StorageEphemeral().String()).To(Equal("512Mi"))
					})
				})

				When("DefaultResourceRequirements is not overridden", func() {
					It("uses the hardcoded default ephemeral-storage values on the status-writer container", func() {
						resources, err := factory.Resources(nil)
						Expect(err).ToNot(HaveOccurred())
						container := resources.Job.Spec.Template.Spec.Containers[0]
						Expect(container.Name).To(Equal("status-writer"))
						Expect(container.Resources.Requests.StorageEphemeral().String()).To(Equal("128Mi"))
						Expect(container.Resources.Limits.StorageEphemeral().String()).To(Equal("256Mi"))
					})
				})
			})
		})

		When("a service account name is provided", func() {
			It("should create a service account with the provided name", func() {
				factory.Pipeline.Spec.RBAC = v1alpha1.RBAC{
					ServiceAccount: "someServiceAccount",
				}

				resources, err := factory.Resources(nil)
				Expect(err).ToNot(HaveOccurred())
				sa := resources.Shared.ServiceAccount
				Expect(sa).ToNot(BeNil())
				Expect(sa.GetName()).To(Equal("someServiceAccount"))
				Expect(sa.GetNamespace()).To(Equal(factory.Namespace))
				Expect(sa.GetLabels()).To(HaveKeyWithValue(v1alpha1.PromiseNameLabel, promise.GetName()))
			})
		})

		When("workflow type is neither 'promise' or 'resource'", func() {
			It("should create scheduling configmap with a suffix", func() {
				factory.WorkflowAction = v1alpha1.WorkflowActionConfigure
				factory.WorkflowType = "new-type"
				resources, err := factory.Resources(nil)
				Expect(err).ToNot(HaveOccurred())
				cm := resources.Shared.ConfigMap
				Expect(cm).ToNot(BeNil())
				Expect(cm.GetName()).To(Equal("destination-selectors-promiseName-new-type-773b6"))
			})
		})

		When("user provided permissions within the Pipeline namespace", func() {
			When("promise workflow", func() {
				It("should create the user-provided permission role and role binding", func() {
					factory.Pipeline.Spec.RBAC.Permissions = []v1alpha1.Permission{{PolicyRule: createWatchDeployment()}}

					resources, err := factory.Resources(nil)
					Expect(err).ToNot(HaveOccurred())
					Expect(resources.Name).To(Equal(pipeline.GetName()))

					Expect(resources.Shared.Roles).To(HaveLen(1))
					Expect(resources.Shared.Roles[0].GetName()).To(ContainSubstring(factory.ID))
					Expect(resources.Shared.Roles[0].GetNamespace()).To(Equal("factoryNamespace"))
					Expect(resources.Shared.Roles[0].Rules).To(ConsistOf(rbacv1.PolicyRule{
						Verbs:         []string{"watch", "create"},
						APIGroups:     []string{"", "apps"},
						Resources:     []string{"deployments", "deployments/status"},
						ResourceNames: []string{"a-deployment", "b-deployment"},
					}))
					matchUserPermissionsLabels(&resources, resources.Shared.Roles[0].GetLabels())

					Expect(resources.Shared.RoleBindings).To(HaveLen(1))
					Expect(resources.Shared.RoleBindings[0].GetName()).To(ContainSubstring(factory.ID))
					Expect(resources.Shared.RoleBindings[0].GetNamespace()).To(Equal("factoryNamespace"))
					Expect(resources.Shared.RoleBindings[0].RoleRef.Name).To(ContainSubstring(factory.ID))
					Expect(resources.Shared.RoleBindings[0].RoleRef.Kind).To(Equal("Role"))
					Expect(resources.Shared.RoleBindings[0].RoleRef.APIGroup).To(Equal("rbac.authorization.k8s.io"))
					Expect(resources.Shared.RoleBindings[0].Subjects).To(ConsistOf(rbacv1.Subject{
						Kind:      rbacv1.ServiceAccountKind,
						Namespace: resources.Shared.ServiceAccount.GetNamespace(),
						Name:      resources.Shared.ServiceAccount.GetName(),
					}))
					matchUserPermissionsLabels(&resources, resources.Shared.RoleBindings[0].GetLabels())
				})
			})

			When("resource workflow", func() {
				It("should create the user-provided permission role/binding and the default role/binding", func() {
					factory.ResourceWorkflow = true
					factory.Pipeline.Spec.RBAC.Permissions = []v1alpha1.Permission{
						{
							PolicyRule: createWatchDeployment(),
						},
					}

					resources, err := factory.Resources(nil)
					Expect(err).ToNot(HaveOccurred())
					Expect(resources.Shared.ClusterRoles).To(BeEmpty())
					Expect(resources.Shared.ClusterRoleBindings).To(BeEmpty())
					Expect(resources.Shared.Roles).To(ConsistOf(
						MatchFields(IgnoreExtras, Fields{
							"ObjectMeta": MatchFields(IgnoreExtras, Fields{
								"Name":      Equal(factory.ID),
								"Namespace": Equal(factory.Namespace),
							}),
						}),
						MatchFields(IgnoreExtras, Fields{
							"ObjectMeta": MatchFields(IgnoreExtras, Fields{
								"Name":      MatchRegexp(fmt.Sprintf(`^%s-\b\w{5}\b$`, factory.ID)),
								"Namespace": Equal(factory.Namespace),
							}),
							"Rules": ConsistOf(rbacv1.PolicyRule{
								Verbs:         []string{"watch", "create"},
								APIGroups:     []string{"", "apps"},
								Resources:     []string{"deployments", "deployments/status"},
								ResourceNames: []string{"a-deployment", "b-deployment"},
							}),
						}),
					))

					Expect(resources.Shared.RoleBindings).To(ConsistOf(
						MatchFields(IgnoreExtras, Fields{
							"ObjectMeta": MatchFields(IgnoreExtras, Fields{
								"Name":      Equal(factory.ID),
								"Namespace": Equal(factory.Namespace),
							}),
						}),
						MatchFields(IgnoreExtras, Fields{
							"ObjectMeta": MatchFields(IgnoreExtras, Fields{
								"Name":      MatchRegexp(fmt.Sprintf(`^%s-\b\w{5}\b$`, factory.ID)),
								"Namespace": Equal(factory.Namespace),
							}),
							"RoleRef": MatchFields(IgnoreExtras, Fields{
								"Name":     MatchRegexp(fmt.Sprintf(`^%s-\b\w{5}\b$`, factory.ID)),
								"Kind":     Equal("Role"),
								"APIGroup": Equal("rbac.authorization.k8s.io"),
							}),
							"Subjects": ConsistOf(rbacv1.Subject{
								Kind:      rbacv1.ServiceAccountKind,
								Namespace: resources.Shared.ServiceAccount.GetNamespace(),
								Name:      resources.Shared.ServiceAccount.GetName(),
							}),
						}),
					))
				})
			})
		})

		When("user provided permissions with a specific resource namespace", func() {
			When("promise workflow", func() {
				It("should create a cluster role and role binding for the specific namespace", func() {
					factory.Pipeline.Spec.RBAC.Permissions = []v1alpha1.Permission{
						{
							ResourceNamespace: "specific-namespace",
							PolicyRule:        createWatchDeployment(),
						},
					}

					resources, err := factory.Resources(nil)
					Expect(err).ToNot(HaveOccurred())
					Expect(resources.Name).To(Equal(pipeline.GetName()))
					Expect(resources.Shared.Roles).To(BeEmpty())
					Expect(resources.Shared.ClusterRoleBindings).To(HaveLen(1))

					Expect(resources.Shared.ClusterRoles).To(ConsistOf(
						MatchFields(IgnoreExtras, Fields{
							"ObjectMeta": MatchFields(IgnoreExtras, Fields{
								"Name": Equal(factory.ID),
							}),
						}),
						MatchFields(IgnoreExtras, Fields{
							"ObjectMeta": MatchFields(IgnoreExtras, Fields{
								"Name": MatchRegexp(fmt.Sprintf(`^%s-%s-\b\w{5}\b$`, factory.ID, "specific-namespace")),
							}),
							"Rules": ConsistOf(rbacv1.PolicyRule{
								Verbs:         []string{"watch", "create"},
								APIGroups:     []string{"", "apps"},
								Resources:     []string{"deployments", "deployments/status"},
								ResourceNames: []string{"a-deployment", "b-deployment"},
							}),
						}),
					))

					Expect(resources.Shared.RoleBindings).To(HaveLen(1))
					matchUserPermissionsLabels(&resources, resources.Shared.RoleBindings[0].GetLabels())
					Expect(resources.Shared.RoleBindings[0].GetNamespace()).To(Equal("specific-namespace"))
					Expect(resources.Shared.RoleBindings[0].RoleRef.Name).To(Equal(resources.Shared.ClusterRoles[1].GetName()))
					Expect(resources.Shared.RoleBindings[0].RoleRef.Kind).To(Equal("ClusterRole"))
					Expect(resources.Shared.RoleBindings[0].RoleRef.APIGroup).To(Equal("rbac.authorization.k8s.io"))
					Expect(resources.Shared.RoleBindings[0].Subjects).To(ConsistOf(rbacv1.Subject{
						Kind:      rbacv1.ServiceAccountKind,
						Namespace: resources.Shared.ServiceAccount.GetNamespace(),
						Name:      resources.Shared.ServiceAccount.GetName(),
					}))
				})
			})

			When("resource workflow", func() {
				It("should create a cluster role and role binding for the specific namespace", func() {
					factory.ResourceWorkflow = true
					factory.Pipeline.Spec.RBAC.Permissions = []v1alpha1.Permission{
						{
							ResourceNamespace: "specific-namespace",
							PolicyRule:        createWatchDeployment(),
						},
					}

					resources, err := factory.Resources(nil)
					Expect(err).ToNot(HaveOccurred())
					Expect(resources.Name).To(Equal(pipeline.GetName()))

					Expect(resources.Shared.Roles).To(HaveLen(1))
					Expect(resources.Shared.ClusterRoleBindings).To(BeEmpty())

					Expect(resources.Shared.ClusterRoles).To(HaveLen(1))
					Expect(resources.Shared.ClusterRoles[0].Rules).To(ConsistOf(rbacv1.PolicyRule{
						Verbs:         []string{"watch", "create"},
						APIGroups:     []string{"", "apps"},
						Resources:     []string{"deployments", "deployments/status"},
						ResourceNames: []string{"a-deployment", "b-deployment"},
					}))
					matchUserPermissionsLabels(&resources, resources.Shared.ClusterRoles[0].GetLabels())
					matchUserPermissionsLabels(&resources, resources.Shared.RoleBindings[1].GetLabels())

					Expect(resources.Shared.RoleBindings).To(ConsistOf(
						MatchFields(IgnoreExtras, Fields{
							"ObjectMeta": MatchFields(IgnoreExtras, Fields{
								"Name":      Equal(factory.ID),
								"Namespace": Equal(factory.Namespace),
							}),
						}),
						MatchFields(IgnoreExtras, Fields{
							"ObjectMeta": MatchFields(IgnoreExtras, Fields{
								"Name":      MatchRegexp(fmt.Sprintf(`^%s-%s-\b\w{5}\b$`, factory.ID, resources.Shared.ServiceAccount.GetNamespace())),
								"Namespace": Equal("specific-namespace"),
							}),
							"RoleRef": MatchFields(IgnoreExtras, Fields{
								"Name":     Equal(resources.Shared.ClusterRoles[0].GetName()),
								"Kind":     Equal("ClusterRole"),
								"APIGroup": Equal("rbac.authorization.k8s.io"),
							}),
							"Subjects": ConsistOf(rbacv1.Subject{
								Kind:      rbacv1.ServiceAccountKind,
								Namespace: resources.Shared.ServiceAccount.GetNamespace(),
								Name:      resources.Shared.ServiceAccount.GetName(),
							}),
						}),
					))
				})
			})
		})

		When("user provided permissions resource namespace is set to all namespaces", func() {
			When("promise workflow", func() {
				It("should create cluster role and cluster role binding", func() {
					factory.Pipeline.Spec.RBAC.Permissions = []v1alpha1.Permission{
						{
							ResourceNamespace: "*",
							PolicyRule:        createWatchDeployment(),
						},
					}

					resources, err := factory.Resources(nil)
					Expect(err).ToNot(HaveOccurred())
					Expect(resources.Name).To(Equal(pipeline.GetName()))

					Expect(resources.Shared.Roles).To(BeEmpty())
					Expect(resources.Shared.RoleBindings).To(BeEmpty())

					Expect(resources.Shared.ClusterRoles).To(HaveLen(2))
					Expect(resources.Shared.ClusterRoles[1].Rules).To(ConsistOf(rbacv1.PolicyRule{
						Verbs:         []string{"watch", "create"},
						APIGroups:     []string{"", "apps"},
						Resources:     []string{"deployments", "deployments/status"},
						ResourceNames: []string{"a-deployment", "b-deployment"},
					}))

					Expect(resources.Shared.ClusterRoles).To(ConsistOf(
						MatchFields(IgnoreExtras, Fields{
							"ObjectMeta": MatchFields(IgnoreExtras, Fields{
								"Name": Equal(factory.ID),
							}),
						}),
						MatchFields(IgnoreExtras, Fields{
							"ObjectMeta": MatchFields(IgnoreExtras, Fields{
								"Name": MatchRegexp(fmt.Sprintf(`^%s-%s-\b\w{5}\b$`, factory.ID, "kratix-all-namespaces")),
							}),
							"Rules": ConsistOf(rbacv1.PolicyRule{
								Verbs:         []string{"watch", "create"},
								APIGroups:     []string{"", "apps"},
								Resources:     []string{"deployments", "deployments/status"},
								ResourceNames: []string{"a-deployment", "b-deployment"},
							}),
						}),
					))

					Expect(resources.Shared.ClusterRoleBindings).To(ConsistOf(
						MatchFields(IgnoreExtras, Fields{
							"ObjectMeta": MatchFields(IgnoreExtras, Fields{
								"Name": MatchRegexp(fmt.Sprintf(`^%s-%s-\b\w{5}\b$`, factory.ID, resources.Shared.ServiceAccount.GetNamespace())),
							}),
							"RoleRef": MatchFields(IgnoreExtras, Fields{
								"Name":     MatchRegexp(fmt.Sprintf(`^%s-%s-\b\w{5}\b$`, factory.ID, "kratix-all-namespaces")),
								"Kind":     Equal("ClusterRole"),
								"APIGroup": Equal("rbac.authorization.k8s.io"),
							}),
							"Subjects": ConsistOf(rbacv1.Subject{
								Kind:      rbacv1.ServiceAccountKind,
								Namespace: resources.Shared.ServiceAccount.GetNamespace(),
								Name:      resources.Shared.ServiceAccount.GetName(),
							}),
						}),
						MatchFields(IgnoreExtras, Fields{
							"ObjectMeta": MatchFields(IgnoreExtras, Fields{
								"Name": Equal(factory.ID),
							}),
						}),
					))
				})
			})

			When("resource workflow", func() {
				It("should create cluster role and cluster role binding", func() {
					factory.ResourceWorkflow = true
					factory.Pipeline.Spec.RBAC.Permissions = []v1alpha1.Permission{
						{
							ResourceNamespace: "*",
							PolicyRule:        createWatchDeployment(),
						},
					}

					resources, err := factory.Resources(nil)
					Expect(err).ToNot(HaveOccurred())
					Expect(resources.Name).To(Equal(pipeline.GetName()))

					Expect(resources.Shared.Roles).To(HaveLen(1))
					Expect(resources.Shared.RoleBindings).To(HaveLen(1))

					Expect(resources.Shared.ClusterRoles).To(HaveLen(1))
					Expect(resources.Shared.ClusterRoles[0].Rules).To(ConsistOf(rbacv1.PolicyRule{
						Verbs:         []string{"watch", "create"},
						APIGroups:     []string{"", "apps"},
						Resources:     []string{"deployments", "deployments/status"},
						ResourceNames: []string{"a-deployment", "b-deployment"},
					}))
					matchUserPermissionsLabels(&resources, resources.Shared.ClusterRoles[0].GetLabels())

					Expect(resources.Shared.ClusterRoleBindings).To(HaveLen(1))
					matchUserPermissionsLabels(&resources, resources.Shared.ClusterRoleBindings[0].GetLabels())
					Expect(resources.Shared.ClusterRoleBindings[0].RoleRef.Name).To(Equal(resources.Shared.ClusterRoles[0].GetName()))
					Expect(resources.Shared.ClusterRoleBindings[0].RoleRef.Kind).To(Equal("ClusterRole"))
					Expect(resources.Shared.ClusterRoleBindings[0].RoleRef.APIGroup).To(Equal("rbac.authorization.k8s.io"))
					Expect(resources.Shared.ClusterRoleBindings[0].Subjects).To(ConsistOf(rbacv1.Subject{
						Kind:      rbacv1.ServiceAccountKind,
						Namespace: resources.Shared.ServiceAccount.GetNamespace(),
						Name:      resources.Shared.ServiceAccount.GetName(),
					}))
				})
			})
		})

		When("there are both specific- and all-namespace resource namespaces", func() {
			It("should create a cluster role and role binding for the specific namespace and a cluster role and cluster role binding for all namespaces", func() {
				factory.Pipeline.Spec.RBAC.Permissions = []v1alpha1.Permission{
					{
						PolicyRule: createWatchDeployment(),
					},
					{
						ResourceNamespace: "specific-namespace",
						PolicyRule: rbacv1.PolicyRule{
							Verbs:         []string{"watch", "create"},
							APIGroups:     []string{"", "apps"},
							Resources:     []string{"deployments", "deployments/status"},
							ResourceNames: []string{"c-deployment", "d-deployment"},
						},
					},
					{
						ResourceNamespace: "*",
						PolicyRule: rbacv1.PolicyRule{
							Verbs:         []string{"watch", "create"},
							APIGroups:     []string{"", "apps"},
							Resources:     []string{"deployments", "deployments/status"},
							ResourceNames: []string{"e-deployment", "f-deployment"},
						},
					},
				}

				resources, err := factory.Resources(nil)
				Expect(err).ToNot(HaveOccurred())
				Expect(resources.Name).To(Equal(pipeline.GetName()))

				Expect(resources.Shared.RoleBindings).To(HaveLen(2))
				Expect(resources.Shared.ClusterRoles).To(HaveLen(3))
				Expect(resources.Shared.ClusterRoleBindings).To(HaveLen(2))

				By("creating the role in the pipeline namespace")
				Expect(resources.Shared.Roles).To(ConsistOf(
					MatchFields(IgnoreExtras, Fields{
						"ObjectMeta": MatchFields(IgnoreExtras, Fields{
							"Name":      MatchRegexp(fmt.Sprintf(`^%s-\b\w{5}\b$`, factory.ID)),
							"Namespace": Equal(factory.Namespace),
						}),
						"Rules": ConsistOf(rbacv1.PolicyRule{
							Verbs:         []string{"watch", "create"},
							APIGroups:     []string{"", "apps"},
							Resources:     []string{"deployments", "deployments/status"},
							ResourceNames: []string{"a-deployment", "b-deployment"},
						}),
					}),
				))
				matchUserPermissionsLabels(&resources, resources.Shared.Roles[0].GetLabels())

				By("creating the role bindings for the pipeline and specific namespace")
				Expect(resources.Shared.RoleBindings).To(ConsistOf(
					MatchFields(IgnoreExtras, Fields{
						"ObjectMeta": MatchFields(IgnoreExtras, Fields{
							"Name":      MatchRegexp(fmt.Sprintf(`^%s-\b\w{5}\b$`, factory.ID)),
							"Namespace": Equal(factory.Namespace),
						}),
						"RoleRef": MatchFields(IgnoreExtras, Fields{
							"Name":     MatchRegexp(fmt.Sprintf(`^%s-\b\w{5}\b$`, factory.ID)),
							"Kind":     Equal("Role"),
							"APIGroup": Equal("rbac.authorization.k8s.io"),
						}),
						"Subjects": ConsistOf(rbacv1.Subject{
							Kind:      rbacv1.ServiceAccountKind,
							Namespace: resources.Shared.ServiceAccount.GetNamespace(),
							Name:      resources.Shared.ServiceAccount.GetName(),
						}),
					}),
					MatchFields(IgnoreExtras, Fields{
						"ObjectMeta": MatchFields(IgnoreExtras, Fields{
							"Name":      MatchRegexp(fmt.Sprintf(`^%s-%s-\b\w{5}\b$`, factory.ID, resources.Shared.ServiceAccount.GetNamespace())),
							"Namespace": Equal("specific-namespace"),
						}),
						"RoleRef": MatchFields(IgnoreExtras, Fields{
							"Name":     MatchRegexp(fmt.Sprintf(`^%s-%s-\b\w{5}\b$`, factory.ID, "specific-namespace")),
							"Kind":     Equal("ClusterRole"),
							"APIGroup": Equal("rbac.authorization.k8s.io"),
						}),
						"Subjects": ConsistOf(rbacv1.Subject{
							Kind:      rbacv1.ServiceAccountKind,
							Namespace: resources.Shared.ServiceAccount.GetNamespace(),
							Name:      resources.Shared.ServiceAccount.GetName(),
						}),
					}),
				))

				By("creating a cluster role for the specific- and all-namespace permissions, and the promise permissions")
				Expect(resources.Shared.ClusterRoles).To(ConsistOf(
					MatchFields(IgnoreExtras, Fields{
						"ObjectMeta": MatchFields(IgnoreExtras, Fields{
							"Name": Equal(factory.ID),
							"Labels": SatisfyAll(
								HaveKeyWithValue(v1alpha1.PromiseNameLabel, promise.GetName()),
								HaveLen(1),
							),
						}),
						"Rules": ConsistOf(rbacv1.PolicyRule{
							Verbs:     []string{"get", "list", "update", "create", "patch"},
							APIGroups: []string{v1alpha1.GroupVersion.Group},
							Resources: []string{v1alpha1.PromisePlural, v1alpha1.PromisePlural + "/status", "works"},
						}),
					}),
					MatchFields(IgnoreExtras, Fields{
						"ObjectMeta": MatchFields(IgnoreExtras, Fields{
							"Name": MatchRegexp(fmt.Sprintf(`^%s-%s-\b\w{5}\b$`, factory.ID, "specific-namespace")),
							"Labels": SatisfyAll(
								HaveKeyWithValue(v1alpha1.PromiseNameLabel, promise.GetName()),
								HaveKeyWithValue(v1alpha1.WorkflowTypeLabel, "fakeType"),
								HaveKeyWithValue(v1alpha1.WorkflowActionLabel, "fakeAction"),
								HaveKeyWithValue(v1alpha1.PipelineNameLabel, factory.Pipeline.Name),
								HaveKeyWithValue(v1alpha1.PipelineNamespaceLabel, factory.Namespace),
								HaveKeyWithValue(v1alpha1.UserPermissionResourceNamespaceLabel, "specific-namespace"),
								HaveLen(6),
							),
						}),
						"Rules": ConsistOf(rbacv1.PolicyRule{
							Verbs:         []string{"watch", "create"},
							APIGroups:     []string{"", "apps"},
							Resources:     []string{"deployments", "deployments/status"},
							ResourceNames: []string{"c-deployment", "d-deployment"},
						}),
					}),
					MatchFields(IgnoreExtras, Fields{
						"ObjectMeta": MatchFields(IgnoreExtras, Fields{
							"Name": MatchRegexp(fmt.Sprintf(`^%s-%s-\b\w{5}\b$`, factory.ID, "kratix-all-namespaces")),
							"Labels": SatisfyAll(
								HaveKeyWithValue(v1alpha1.PromiseNameLabel, promise.GetName()),
								HaveKeyWithValue(v1alpha1.WorkflowTypeLabel, "fakeType"),
								HaveKeyWithValue(v1alpha1.WorkflowActionLabel, "fakeAction"),
								HaveKeyWithValue(v1alpha1.PipelineNameLabel, factory.Pipeline.Name),
								HaveKeyWithValue(v1alpha1.PipelineNamespaceLabel, factory.Namespace),
								HaveKeyWithValue(v1alpha1.UserPermissionResourceNamespaceLabel, "kratix_all_namespaces"),
								HaveLen(6),
							),
						}),
						"Rules": ConsistOf(rbacv1.PolicyRule{
							Verbs:         []string{"watch", "create"},
							APIGroups:     []string{"", "apps"},
							Resources:     []string{"deployments", "deployments/status"},
							ResourceNames: []string{"e-deployment", "f-deployment"},
						}),
					}),
				))

				By("creating the cluster role binding for all namespaces, and the promise permissions")
				Expect(resources.Shared.ClusterRoleBindings).To(ConsistOf(
					MatchFields(IgnoreExtras, Fields{
						"ObjectMeta": MatchFields(IgnoreExtras, Fields{
							"Name": MatchRegexp(fmt.Sprintf(`^%s-%s-\b\w{5}\b$`, factory.ID, resources.Shared.ServiceAccount.GetNamespace())),
							"Labels": SatisfyAll(
								HaveKeyWithValue(v1alpha1.PromiseNameLabel, promise.GetName()),
								HaveKeyWithValue(v1alpha1.WorkflowTypeLabel, "fakeType"),
								HaveKeyWithValue(v1alpha1.WorkflowActionLabel, "fakeAction"),
								HaveKeyWithValue(v1alpha1.PipelineNameLabel, factory.Pipeline.Name),
								HaveKeyWithValue(v1alpha1.PipelineNamespaceLabel, factory.Namespace),
								HaveLen(5),
							),
						}),
						"RoleRef": MatchFields(IgnoreExtras, Fields{
							"Name":     MatchRegexp(fmt.Sprintf(`^%s-%s-\b\w{5}\b$`, factory.ID, "kratix-all-namespaces")),
							"Kind":     Equal("ClusterRole"),
							"APIGroup": Equal("rbac.authorization.k8s.io"),
						}),
						"Subjects": ConsistOf(rbacv1.Subject{
							Kind:      rbacv1.ServiceAccountKind,
							Namespace: resources.Shared.ServiceAccount.GetNamespace(),
							Name:      resources.Shared.ServiceAccount.GetName(),
						}),
					}),
					MatchFields(IgnoreExtras, Fields{
						"ObjectMeta": MatchFields(IgnoreExtras, Fields{
							"Name": Equal(factory.ID),
							"Labels": SatisfyAll(
								HaveKeyWithValue(v1alpha1.PromiseNameLabel, promise.GetName()),
								HaveLen(1),
							),
						}),
						"RoleRef": MatchFields(IgnoreExtras, Fields{
							"Name":     Equal(factory.ID),
							"Kind":     Equal("ClusterRole"),
							"APIGroup": Equal("rbac.authorization.k8s.io"),
						}),
						"Subjects": ConsistOf(rbacv1.Subject{
							Kind:      rbacv1.ServiceAccountKind,
							Namespace: resources.Shared.ServiceAccount.GetNamespace(),
							Name:      resources.Shared.ServiceAccount.GetName(),
						}),
					}),
				))
			})
		})

		When("promise workflow config pipelineName is set", func() {
			Context("resource configure workflow", func() {
				var (
					generatedResource v1alpha1.PipelineJobResources
					f                 *v1alpha1.PipelineFactory
				)

				BeforeEach(func() {
					promise.Spec.Workflows.Config.PipelineNamespace = "test100"
					f = pipeline.ForResource(promise, "v1.0.0", v1alpha1.WorkflowActionConfigure, resourceRequest, false)
					Expect(f).ToNot(BeNil())
					Expect(f.Namespace).To(Equal("test100"))
					var err error
					generatedResource, err = f.Resources(nil)
					Expect(err).ToNot(HaveOccurred())
				})

				It("uses resource request namespace in job name and labels", func() {
					job := generatedResource.Job
					Expect(job).ToNot(BeNil())
					Expect(job.Name).To(
						ContainSubstring("kratix-promiseName-resourceName-factoryNamespace-pipe"))

					podTemplate := job.Spec.Template
					Expect(job.GetNamespace()).To(Equal("test100"))
					for _, definedLabels := range []map[string]string{job.GetLabels(), podTemplate.GetLabels()} {
						Expect(definedLabels).To(SatisfyAll(
							HaveKeyWithValue(v1alpha1.PromiseNameLabel, promise.GetName()),
							HaveKeyWithValue(v1alpha1.WorkflowTypeLabel, string(f.WorkflowType)),
							HaveKeyWithValue(v1alpha1.WorkflowActionLabel, string(f.WorkflowAction)),
							HaveKeyWithValue(v1alpha1.PipelineNameLabel, pipeline.GetName()),
							HaveKeyWithValue(v1alpha1.KratixResourceHashLabel, combinedHash(promiseHash(promise), resourceHash(resourceRequest))),
							HaveKeyWithValue(v1alpha1.ResourceNameLabel, resourceRequest.GetName()),
							HaveKeyWithValue(v1alpha1.ResourceNamespaceLabel, resourceRequest.GetNamespace()),
						))
					}
				})

				It("returns a the work creator container with the appropriate command", func() {
					job := generatedResource.Job
					Expect(job).ToNot(BeNil())

					containers := job.Spec.Template.Spec.InitContainers
					container := containers[len(containers)-1]

					Expect(container).ToNot(BeNil())
					Expect(container.Name).To(Equal("work-writer"))
					Expect(container.Image).To(Equal(pipelineAdapterImage))
					Expect(container.ImagePullPolicy).To(BeEmpty())
					Expect(container.Command).To(Equal([]string{"/bin/pipeline-adapter"}))
					Expect(container.Args).To(Equal([]string{
						"work-creator",
						"--workloads-directory", "/work-creator-files/input",
						"--metadata-directory", "/work-creator-files/metadata",
						"--promise-scheduling-directory", "/work-creator-files/kratix-system",
						"--promise-name", promise.GetName(),
						"--pipeline-name", pipeline.GetName(),
						"--namespace", f.Namespace,
						"--workflow-type", string(f.WorkflowType),
						"--promise-version", "v1.0.0",
						"--resource-name", resourceRequest.GetName(),
						"--resource-namespace", resourceRequest.GetNamespace(),
					}))
					Expect(container.VolumeMounts).To(ConsistOf(
						corev1.VolumeMount{Name: "shared-output", MountPath: "/work-creator-files/input"},
						corev1.VolumeMount{Name: "shared-metadata", MountPath: "/work-creator-files/metadata"},
						corev1.VolumeMount{Name: "promise-scheduling", MountPath: "/work-creator-files/kratix-system"},
					))
				})
			})

			Context("resource delete workflow", func() {
				var (
					generatedResource v1alpha1.PipelineJobResources
					f                 *v1alpha1.PipelineFactory
				)

				BeforeEach(func() {
					promise.Spec.Workflows.Config.PipelineNamespace = "test200"
					f = pipeline.ForResource(promise, "v1.0.0", v1alpha1.WorkflowActionDelete, resourceRequest, false)
					Expect(f).ToNot(BeNil())
					Expect(f.Namespace).To(Equal("test200"))
				})

				It("uses resource request namespace in delete job name and labels", func() {
					var err error
					generatedResource, err = f.Resources(nil)
					Expect(err).ToNot(HaveOccurred())

					job := generatedResource.Job
					Expect(job.Name).To(
						ContainSubstring("kratix-promiseName-resourceName-factoryNamespace-pipe"))
					podTemplate := job.Spec.Template
					Expect(job.GetNamespace()).To(Equal("test200"))
					for _, definedLabels := range []map[string]string{job.GetLabels(), podTemplate.GetLabels()} {
						Expect(definedLabels).To(SatisfyAll(
							HaveKeyWithValue(v1alpha1.PromiseNameLabel, promise.GetName()),
							HaveKeyWithValue(v1alpha1.WorkflowTypeLabel, string(f.WorkflowType)),
							HaveKeyWithValue(v1alpha1.WorkflowActionLabel, string(f.WorkflowAction)),
							HaveKeyWithValue(v1alpha1.PipelineNameLabel, pipeline.GetName()),
							HaveKeyWithValue(v1alpha1.KratixResourceHashLabel, combinedHash(promiseHash(promise), resourceHash(resourceRequest))),
							HaveKeyWithValue(v1alpha1.ResourceNameLabel, resourceRequest.GetName()),
							HaveKeyWithValue(v1alpha1.ResourceNamespaceLabel, resourceRequest.GetNamespace()),
						))
					}
				})
			})
		})

		Describe("pipeline namespaces by workflow type", func() {
			var generateJob func() *batchv1.Job

			BeforeEach(func() {
				generateJob = func() *batchv1.Job {
					GinkgoHelper()
					f := pipeline.ForResource(promise, "v1.0.0", v1alpha1.WorkflowActionConfigure, resourceRequest, false)
					resources, err := f.Resources(nil)
					Expect(err).ToNot(HaveOccurred())
					return resources.Job
				}
			})

			workWriterArgs := func(job *batchv1.Job) []string {
				containers := job.Spec.Template.Spec.InitContainers
				return containers[len(containers)-1].Args
			}

			When("only the Promise pipelineNamespace is set", func() {
				It("generates the same resource job as when no namespace is set", func() {
					expected := generateJob()

					promise.Spec.Workflows.Config.Promise = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: "promise-ns"}
					job := generateJob()

					Expect(job.GetNamespace()).To(Equal("factoryNamespace"))
					withoutRandomSuffix := func(name string) string { return name[:strings.LastIndex(name, "-")] }
					Expect(withoutRandomSuffix(job.GetName())).To(Equal(withoutRandomSuffix(expected.GetName())))
					// The hash covers the Promise spec, so it changes with any spec field.
					Expect(job.GetLabels()).To(HaveKey(v1alpha1.KratixResourceHashLabel))
					delete(job.Labels, v1alpha1.KratixResourceHashLabel)
					delete(expected.Labels, v1alpha1.KratixResourceHashLabel)
					Expect(job.GetLabels()).To(Equal(expected.GetLabels()))
					Expect(job.GetLabels()).ToNot(HaveKey(v1alpha1.ResourceNamespaceLabel))
					Expect(workWriterArgs(job)).To(Equal(workWriterArgs(expected)))
					Expect(workWriterArgs(job)).ToNot(ContainElement("--resource-namespace"))
				})
			})

			When("the resource pipelineNamespace is set", func() {
				It("runs the job there and records the request namespace", func() {
					promise.Spec.Workflows.Config.Resource = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: "resource-ns"}
					job := generateJob()

					Expect(job.GetNamespace()).To(Equal("resource-ns"))
					Expect(job.GetName()).To(ContainSubstring("kratix-promiseName-resourceName-factoryNamespace-pipe"))
					Expect(job.GetLabels()).To(HaveKeyWithValue(v1alpha1.ResourceNamespaceLabel, "factoryNamespace"))
					Expect(workWriterArgs(job)).To(ContainElements("--namespace", "resource-ns", "--resource-namespace", "factoryNamespace"))
				})
			})
		})
	})

	Describe("Promise version", func() {
		var factory *v1alpha1.PipelineFactory

		envValue := func(c corev1.Container, name string) (string, bool) {
			for _, e := range c.Env {
				if e.Name == name {
					return e.Value, true
				}
			}
			return "", false
		}

		expectPromiseVersionEnvOnEveryContainer := func(job *batchv1.Job, version string) {
			GinkgoHelper()
			podSpec := job.Spec.Template.Spec
			for _, c := range append(podSpec.InitContainers, podSpec.Containers...) {
				if c.Name == "work-writer" {
					// work-writer takes the version as a flag, not an env var
					continue
				}
				v, found := envValue(c, "KRATIX_PROMISE_VERSION")
				Expect(found).To(BeTrue(), c.Name)
				Expect(v).To(Equal(version), c.Name)
			}
		}

		getWorkWriterContainer := func(job *batchv1.Job) corev1.Container {
			GinkgoHelper()
			for _, c := range job.Spec.Template.Spec.InitContainers {
				if c.Name == "work-writer" {
					return c
				}
			}
			Fail("work-writer container not found in job")
			return corev1.Container{}
		}

		expectWorkWriterPromiseVersion := func(job *batchv1.Job, version string) {
			GinkgoHelper()
			c := getWorkWriterContainer(job)
			Expect(flagValue(c.Args, "--promise-version")).To(Equal(version), c.Name)
		}

		expectNoWorkWriterPromiseVersion := func(job *batchv1.Job) {
			GinkgoHelper()
			c := getWorkWriterContainer(job)
			Expect(c.Args).NotTo(ContainElement("--promise-version"), c.Name)
		}

		BeforeEach(func() {
			factory = pipeline.ForResource(promise, "", v1alpha1.WorkflowActionConfigure, resourceRequest, false)
		})

		It("adds the promise version to the resource configure job", func() {
			factory.PromiseVersion = "v2.0.0"
			resources, err := factory.Resources(nil)
			Expect(err).ToNot(HaveOccurred())

			job := resources.Job
			Expect(job.Spec.Template.Spec.InitContainers).To(HaveLen(4))
			Expect(job.Spec.Template.Spec.Containers).To(HaveLen(1))
			expectPromiseVersionEnvOnEveryContainer(job, "v2.0.0")

			workWriter := job.Spec.Template.Spec.InitContainers[3]
			Expect(workWriter.Name).To(Equal("work-writer"))
			Expect(workWriter.Args).To(Equal([]string{
				"work-creator",
				"--workloads-directory", "/work-creator-files/input",
				"--metadata-directory", "/work-creator-files/metadata",
				"--promise-scheduling-directory", "/work-creator-files/kratix-system",
				"--promise-name", promise.GetName(),
				"--pipeline-name", pipeline.GetName(),
				"--namespace", factory.Namespace,
				"--workflow-type", string(factory.WorkflowType),
				"--promise-version", "v2.0.0",
				"--resource-name", resourceRequest.GetName(),
			}))
		})

		It("adds the promise version to the resource delete job", func() {
			factory = pipeline.ForResource(promise, "", v1alpha1.WorkflowActionDelete, resourceRequest, false)
			factory.PromiseVersion = "v2.0.0"
			resources, err := factory.Resources(nil)
			Expect(err).ToNot(HaveOccurred())

			// delete jobs have no work-writer
			Expect(resources.Job.Spec.Template.Spec.InitContainers).To(HaveLen(3))
			expectPromiseVersionEnvOnEveryContainer(resources.Job, "v2.0.0")
		})

		DescribeTable("defaults an unversioned promise to an empty version",
			func(promiseVersion string) {
				factory.PromiseVersion = promiseVersion
				resources, err := factory.Resources(nil)
				Expect(err).ToNot(HaveOccurred())

				expectNoWorkWriterPromiseVersion(resources.Job)
				expectPromiseVersionEnvOnEveryContainer(resources.Job, "")
			},
			Entry("not-set", v1alpha1.PlaceholderPromiseVersion),
			Entry("empty", ""),
		)

		Describe("GeneratePromisePipelines", func() {
			BeforeEach(func() {
				promise.Spec.Workflows.Promise.Configure = []unstructured.Unstructured{unstructuredPipeline("promise-pipe")}
			})

			It("reads the version from the promise label", func() {
				promise.SetLabels(map[string]string{v1alpha1.PromiseVersionLabel: "v1.2.3"})
				resources, err := promise.GeneratePromisePipelines(v1alpha1.WorkflowActionConfigure, logr.Discard())
				Expect(err).ToNot(HaveOccurred())
				Expect(resources).To(HaveLen(1))
				expectWorkWriterPromiseVersion(resources[0].Job, "v1.2.3")
				expectPromiseVersionEnvOnEveryContainer(resources[0].Job, "v1.2.3")
			})

			It("uses an empty version when the promise is unlabelled", func() {
				resources, err := promise.GeneratePromisePipelines(v1alpha1.WorkflowActionConfigure, logr.Discard())
				Expect(err).ToNot(HaveOccurred())
				Expect(resources).To(HaveLen(1))
				expectNoWorkWriterPromiseVersion(resources[0].Job)
				expectPromiseVersionEnvOnEveryContainer(resources[0].Job, "")
			})
		})

		Describe("GenerateResourcePipelines", func() {
			It("uses the given version over the promise label", func() {
				promise.SetLabels(map[string]string{v1alpha1.PromiseVersionLabel: "v3.0.0"})
				promise.Spec.Workflows.Resource.Configure = []unstructured.Unstructured{unstructuredPipeline("resource-pipe")}

				resources, err := promise.GenerateResourcePipelines(v1alpha1.WorkflowActionConfigure, resourceRequest, "v2.0.0", false, logr.Discard())
				Expect(err).ToNot(HaveOccurred())
				Expect(resources).To(HaveLen(1))
				expectWorkWriterPromiseVersion(resources[0].Job, "v2.0.0")
				expectPromiseVersionEnvOnEveryContainer(resources[0].Job, "v2.0.0")
			})
		})
	})

	When("the promise is versioned", func() {
		Context("resource pipeline RBAC", func() {
			var generate func(version string) v1alpha1.PipelineJobResources

			BeforeEach(func() {
				promise.Spec.Workflows.Config.PipelineNamespace = "pipeline-namespace"
				pipeline.Spec.RBAC.Permissions = []v1alpha1.Permission{
					{PolicyRule: createWatchDeployment()},
					{ResourceNamespace: "specific-namespace", PolicyRule: createWatchDeployment()},
					{ResourceNamespace: "*", PolicyRule: createWatchDeployment()},
				}
				generate = func(version string) v1alpha1.PipelineJobResources {
					GinkgoHelper()
					resources, err := pipeline.ForResource(promise, version, v1alpha1.WorkflowActionConfigure, resourceRequest, false).Resources(nil)
					Expect(err).NotTo(HaveOccurred())
					return resources
				}
			})

			When("version is a not set on the promise", func() {
				It("generates rbac object names without a hash", func() {
					unversioned := rbacNames(generate(""))
					Expect(unversioned).To(ContainElement("ServiceAccount/pipeline-namespace/promiseName-resource-configure-pipelineName"))
					Expect(rbacNames(generate(v1alpha1.PlaceholderPromiseVersion))).To(ConsistOf(unversioned))
				})

				It("labels objects with the 'not-set' version", func() {
					for _, obj := range rbacObjects(generate(v1alpha1.PlaceholderPromiseVersion)) {
						Expect(obj.GetLabels()).To(HaveKeyWithValue(v1alpha1.PromiseVersionLabel, v1alpha1.PlaceholderPromiseVersion), obj.GetName())
					}
				})
			})

			It("gives each promise version its own objects", func() {
				v1 := generate("v1.0.0")
				v2 := generate("v2.0.0")
				unversioned := rbacNames(generate(""))

				rbacNamesV1 := rbacNames(v1)
				Expect(rbacNamesV1).To(HaveLen(len(unversioned)))
				for _, name := range rbacNamesV1 {
					Expect(unversioned).NotTo(ContainElement(name))
					Expect(rbacNames(v2)).NotTo(ContainElement(name))
				}
				Expect(rbacNames(generate("v1.0.0"))).To(ConsistOf(rbacNamesV1), "names must be stable between runs")

				for _, obj := range rbacObjects(v1) {
					Expect(obj.GetLabels()).To(HaveKeyWithValue(v1alpha1.PromiseVersionLabel, "v1.0.0"), obj.GetName())
				}
				Expect(v1.Job.GetLabels()).To(HaveKeyWithValue(v1alpha1.PromiseVersionLabel, "v1.0.0"))
				Expect(v1.Job.Spec.Template.Spec.ServiceAccountName).To(Equal(v1.Shared.ServiceAccount.GetName()))
			})

			It("binds each version's roles to that version's service account", func() {
				resources := generate("v1.0.0")
				sa := resources.Shared.ServiceAccount
				roleNames := map[string]bool{}
				for _, r := range resources.Shared.Roles {
					roleNames[r.GetName()] = true
				}
				for _, r := range resources.Shared.ClusterRoles {
					roleNames[r.GetName()] = true
				}
				for _, b := range resources.Shared.RoleBindings {
					Expect(roleNames).To(HaveKey(b.RoleRef.Name))
					Expect(b.Subjects).To(ConsistOf(HaveField("Name", sa.GetName())))
				}
				for _, b := range resources.Shared.ClusterRoleBindings {
					Expect(roleNames).To(HaveKey(b.RoleRef.Name))
					Expect(b.Subjects).To(ConsistOf(HaveField("Name", sa.GetName())))
				}
			})

			It("can generate valid object names for a long version string", func() {
				promise.SetName("redis")
				pipeline.SetName("instance")
				resourceRequest.SetNamespace("default")
				version := "V1_0.0-" + strings.Repeat("a", 56)
				for _, obj := range rbacObjects(generate(version)) {
					Expect(validation.IsDNS1123Subdomain(obj.GetName())).To(BeEmpty(), obj.GetName())
					Expect(len(obj.GetName())).To(BeNumerically("<=", 63), obj.GetName())
				}
			})

			It("keeps a user-provided service account name", func() {
				pipeline.Spec.RBAC.ServiceAccount = "someServiceAccount"
				Expect(generate("v1.0.0").Shared.ServiceAccount.GetName()).To(Equal("someServiceAccount"))
			})
		})

		Context("resource pipeline destination selectors ConfigMap", func() {
			generate := func(version string) v1alpha1.PipelineJobResources {
				GinkgoHelper()
				resources, err := pipeline.ForResource(promise, version, v1alpha1.WorkflowActionConfigure, resourceRequest, false).Resources(nil)
				Expect(err).NotTo(HaveOccurred())
				return resources
			}

			getSchedulingCMName := func(resources v1alpha1.PipelineJobResources) string {
				GinkgoHelper()
				for _, volume := range resources.Job.Spec.Template.Spec.Volumes {
					if volume.Name == "promise-scheduling" {
						return volume.ConfigMap.Name
					}
				}
				Fail("no promise-scheduling volume")
				return ""
			}

			It("does not add a version hash for an unversioned promise", func() {
				for _, version := range []string{"", v1alpha1.PlaceholderPromiseVersion} {
					Expect(generate(version).Shared.ConfigMap.GetName()).To(Equal("destination-selectors-" + promise.GetName()))
				}
			})

			It("labels the ConfigMap with the version only when one is given", func() {
				Expect(generate("").Shared.ConfigMap.GetLabels()).NotTo(HaveKey(v1alpha1.PromiseVersionLabel))
				Expect(generate(v1alpha1.PlaceholderPromiseVersion).Shared.ConfigMap.GetLabels()).To(
					HaveKeyWithValue(v1alpha1.PromiseVersionLabel, v1alpha1.PlaceholderPromiseVersion))
			})

			It("gives each promise version its own ConfigMap", func() {
				v1 := generate("v1.0.0")
				v2 := generate("v2.0.0")

				Expect(v1.Shared.ConfigMap.GetName()).To(HavePrefix("destination-selectors-" + promise.GetName() + "-"))
				Expect(v1.Shared.ConfigMap.GetName()).NotTo(Equal(v2.Shared.ConfigMap.GetName()))
				Expect(generate("v1.0.0").Shared.ConfigMap.GetName()).To(Equal(v1.Shared.ConfigMap.GetName()), "names must be stable between runs")
				Expect(v1.Shared.ConfigMap.GetLabels()).To(HaveKeyWithValue(v1alpha1.PromiseVersionLabel, "v1.0.0"))
			})

			It("mounts the version's ConfigMap into the pipeline", func() {
				v1 := generate("v1.0.0")
				Expect(getSchedulingCMName(v1)).To(Equal(v1.Shared.ConfigMap.GetName()))
			})

			It("does not version the promise workflow's ConfigMap", func() {
				resources, err := pipeline.ForPromise(promise, v1alpha1.WorkflowActionConfigure).Resources(nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(resources.Shared.ConfigMap.GetName()).To(Equal("destination-selectors-" + promise.GetName()))
			})
		})
	})

	Describe("PipelinesFromUnstructured", func() {
		It("generates a list of pipelines from a list of unstructured pipeline objects", func() {
			unstructuredPipelines := []unstructured.Unstructured{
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
									"name":  "promise-configure",
									"image": "my-registry.io/configure",
								},
							},
						},
					},
				},
				{
					Object: map[string]interface{}{
						"apiVersion": "platform.kratix.io/v1alpha1",
						"kind":       "Pipeline",
						"metadata": map[string]interface{}{
							"namespace": "default",
							"name":      "pipeline2",
						},
						"spec": map[string]interface{}{
							"containers": []map[string]interface{}{
								{
									"name":  "promise-configure",
									"image": "my-registry.io/configure",
								},
							},
						},
					},
				},
			}

			expectedPipelines := []v1alpha1.Pipeline{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pipeline1",
						Namespace: "default",
					},
					APIVersion: "platform.kratix.io/v1alpha1",
					Kind:       "Pipeline",
					Spec: v1alpha1.PipelineSpec{
						Containers: []v1alpha1.Container{
							{Name: "promise-configure", Image: "my-registry.io/configure"},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pipeline2",
						Namespace: "default",
					},
					APIVersion: "platform.kratix.io/v1alpha1",
					Kind:       "Pipeline",
					Spec: v1alpha1.PipelineSpec{
						Containers: []v1alpha1.Container{
							{Name: "promise-configure", Image: "my-registry.io/configure"},
						},
					},
				},
			}

			pipelines, err := v1alpha1.PipelinesFromUnstructured(unstructuredPipelines, logr.Discard())
			Expect(err).ToNot(HaveOccurred())
			Expect(pipelines).To(Equal(expectedPipelines))
		})

		When("the object is not of kind Pipeline", func() {
			It("raises an error", func() {
				unstructuredPipelines := []unstructured.Unstructured{
					{
						Object: map[string]interface{}{
							"apiVersion": "platform.kratix.io/v1alpha1",
							"kind":       "ConfigMap",
							"metadata": map[string]interface{}{
								"namespace": "default",
								"name":      "pipeline1",
							},
							"spec": map[string]interface{}{
								"containers": []map[string]interface{}{
									{
										"name":  "promise-configure",
										"image": "my-registry.io/configure",
									},
								},
							},
						},
					},
				}

				_, err := v1alpha1.PipelinesFromUnstructured(unstructuredPipelines, logr.Discard())
				Expect(err).To(MatchError(
					"unsupported pipeline \"pipeline1\" with APIVersion \"ConfigMap/platform.kratix.io/v1alpha1\"",
				),
				)
			})
		})

		When("the object does not have the apiVersion platform.kratix.io/v1alpha1", func() {
			It("raises an error", func() {
				unstructuredPipelines := []unstructured.Unstructured{
					{
						Object: map[string]interface{}{
							"apiVersion": "v1",
							"kind":       "Pipeline",
							"metadata": map[string]interface{}{
								"namespace": "default",
								"name":      "pipeline1",
							},
							"spec": map[string]interface{}{
								"containers": []map[string]interface{}{
									{
										"name":  "promise-configure",
										"image": "my-registry.io/configure",
									},
								},
							},
						},
					},
				}

				_, err := v1alpha1.PipelinesFromUnstructured(unstructuredPipelines, logr.Discard())
				Expect(err).To(MatchError(
					"unsupported pipeline \"pipeline1\" with APIVersion \"Pipeline/v1\"",
				))
			})
		})

		When("the given Pipeline unknown fields", func() {
			It("returns an error", func() {
				unstructuredPipelines := []unstructured.Unstructured{
					{
						Object: map[string]interface{}{
							"apiVersion": "platform.kratix.io/v1alpha1",
							"kind":       "Pipeline",
							"metadata": map[string]interface{}{
								"namespace": "default",
								"name":      "pipeline1",
							},
							"rbac": map[string]interface{}{
								"serviceAccount": "should-not-be-here",
							},
							"spec": map[string]interface{}{
								"containers": []map[string]interface{}{
									{
										"name":  "promise-configure",
										"image": "my-registry.io/configure",
									},
								},
							},
						},
					},
				}

				_, err := v1alpha1.PipelinesFromUnstructured(unstructuredPipelines, logr.Discard())
				Expect(err).To(MatchError(ContainSubstring("failed unmarshalling pipeline pipeline1: json: unknown field")))
			})
		})
	})

	Describe("dry-run resource pipelines", func() {
		var resourcesFor = func(f *v1alpha1.PipelineFactory) v1alpha1.PipelineJobResources {
			GinkgoHelper()
			f.CRDPlural = "promiseCrdPlural"
			resources, err := f.Resources(nil)
			Expect(err).ToNot(HaveOccurred())
			return resources
		}

		var allContainers = func(resources v1alpha1.PipelineJobResources) []corev1.Container {
			GinkgoHelper()
			podSpec := resources.Job.Spec.Template.Spec
			return append(append([]corev1.Container{}, podSpec.InitContainers...), podSpec.Containers...)
		}

		var dryRunEnvVar = corev1.EnvVar{Name: v1alpha1.KratixDryRunEnvVar, Value: "true"}

		var workWriterArgs = func(resources v1alpha1.PipelineJobResources) []string {
			GinkgoHelper()
			containers := resources.Job.Spec.Template.Spec.InitContainers
			return containers[len(containers)-1].Args
		}

		BeforeEach(func() {
			resourceRequest.SetNamespace("team-a")
			promise.Spec.Workflows.Config.PipelineNamespace = "shared"
			promise.Spec.Workflows.Config.Resource = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: "resource-ns"}
		})

		When("the request is a dry run", func() {
			BeforeEach(func() {
				resourceRequest.SetLabels(map[string]string{v1alpha1.DryRunLabel: "true"})
			})

			When("no dry-run pipeline namespace is set", func() {
				It("runs in the request namespace, ignoring the live pipeline namespaces", func() {
					f := pipeline.ForResource(promise, "", v1alpha1.WorkflowActionConfigure, resourceRequest, true)
					Expect(f.DryRun).To(BeTrue())
					Expect(f.Namespace).To(Equal("team-a"))

					resources := resourcesFor(f)
					Expect(resources.Job.Namespace).To(Equal("team-a"))
					Expect(resources.Job.Name).To(HavePrefix("kratix-promiseName-resourceName-pipelineName-"))
					Expect(workWriterArgs(resources)).NotTo(ContainElement("--resource-namespace"))
					Expect(resources.Job.Labels).NotTo(HaveKey(v1alpha1.ResourceNamespaceLabel))
					Expect(resources.Shared.ClusterRoles).To(BeEmpty())
					Expect(resources.Shared.ClusterRoleBindings).To(BeEmpty())
				})
			})

			It("tells every container it is a dry run and marks the request hash", func() {
				for _, action := range []v1alpha1.Action{v1alpha1.WorkflowActionConfigure, v1alpha1.WorkflowActionDelete} {
					resources := resourcesFor(pipeline.ForResource(promise, "", action, resourceRequest, true))
					Expect(allContainers(resources)).To(HaveEach(HaveField("Env", ContainElement(dryRunEnvVar))), string(action))
				}

				resources := resourcesFor(pipeline.ForResource(promise, "", v1alpha1.WorkflowActionConfigure, resourceRequest, true))
				Expect(resources.Job.Labels).To(HaveKeyWithValue(v1alpha1.KratixResourceHashLabel,
					combinedHash(promiseHash(promise), resourceHash(resourceRequest), "dry-run")))
			})

			When("a dry-run pipeline namespace is set", func() {
				BeforeEach(func() {
					promise.Spec.Workflows.Config.DryRun = &v1alpha1.DryRunWorkflowConfig{Supported: true, PipelineNamespace: "dry-ns"}
				})

				It("runs in the dry-run pipeline namespace", func() {
					f := pipeline.ForResource(promise, "", v1alpha1.WorkflowActionConfigure, resourceRequest, true)
					Expect(f.Namespace).To(Equal("dry-ns"))

					resources := resourcesFor(f)
					Expect(resources.Job.Namespace).To(Equal("dry-ns"))
					Expect(resources.Job.Name).To(HavePrefix("kratix-promiseName-resourceName-team-a-pipelineName-"))
					Expect(workWriterArgs(resources)).To(ContainElements("--namespace", "dry-ns"))
					Expect(strings.Join(workWriterArgs(resources), " ")).To(ContainSubstring("--resource-namespace team-a"))
					Expect(resources.Job.Labels).To(HaveKeyWithValue(v1alpha1.ResourceNamespaceLabel, "team-a"))
				})

				It("marks the names of the ClusterRole and ClusterRoleBinding for the request namespace", func() {
					resources := resourcesFor(pipeline.ForResource(promise, "", v1alpha1.WorkflowActionConfigure, resourceRequest, true))

					expectedName := "promiseName-resource-configure-pipelineName-team-a-dry-run"
					Expect(resources.Shared.ClusterRoles).To(HaveLen(1))
					Expect(resources.Shared.ClusterRoles[0].Name).To(Equal(expectedName))
					Expect(resources.Shared.ClusterRoleBindings).To(HaveLen(1))
					Expect(resources.Shared.ClusterRoleBindings[0].Name).To(Equal(expectedName))
					Expect(resources.Shared.ClusterRoleBindings[0].RoleRef.Name).To(Equal(expectedName))
				})

				It("gives the versioned ClusterRole a different name from the live one", func() {
					dryRunResources := resourcesFor(pipeline.ForResource(promise, "v1.0.0", v1alpha1.WorkflowActionConfigure, resourceRequest, true))

					live := resourceRequest.DeepCopy()
					live.SetLabels(nil)
					promise.Spec.Workflows.Config.Resource = &v1alpha1.WorkflowTypeConfig{PipelineNamespace: "dry-ns"}
					liveResources := resourcesFor(pipeline.ForResource(promise, "v1.0.0", v1alpha1.WorkflowActionConfigure, live, false))

					Expect(liveResources.Job.Namespace).To(Equal(dryRunResources.Job.Namespace))
					Expect(dryRunResources.Shared.ClusterRoles[0].Name).NotTo(Equal(liveResources.Shared.ClusterRoles[0].Name))
					Expect(dryRunResources.Shared.ClusterRoleBindings[0].Name).NotTo(Equal(liveResources.Shared.ClusterRoleBindings[0].Name))
				})
			})
		})

		When("the request is labelled as a dry run but is not run as one", func() {
			BeforeEach(func() {
				resourceRequest.SetLabels(map[string]string{v1alpha1.DryRunLabel: "true"})
				promise.Spec.Workflows.Config.DryRun = &v1alpha1.DryRunWorkflowConfig{Supported: true, PipelineNamespace: "dry-ns"}
			})

			It("runs as a live request in the live pipeline namespace with unmarked names", func() {
				f := pipeline.ForResource(promise, "", v1alpha1.WorkflowActionConfigure, resourceRequest, false)
				Expect(f.Namespace).To(Equal("resource-ns"))

				resources := resourcesFor(f)
				Expect(resources.Job.Namespace).To(Equal("resource-ns"))
				Expect(resources.Job.Name).To(HavePrefix("kratix-promiseName-resourceName-team-a-pipelineName-"))
				Expect(strings.Join(workWriterArgs(resources), " ")).To(ContainSubstring("--resource-namespace team-a"))
				Expect(resources.Job.Labels).To(HaveKeyWithValue(v1alpha1.ResourceNamespaceLabel, "team-a"))
				Expect(resources.Shared.ClusterRoles).To(HaveLen(1))
				Expect(resources.Shared.ClusterRoles[0].Name).To(Equal("promiseName-resource-configure-pipelineName-team-a"))
				Expect(resources.Job.Labels).To(HaveKeyWithValue(v1alpha1.KratixResourceHashLabel,
					combinedHash(promiseHash(promise), resourceHash(resourceRequest))))
			})

			It("does not tell any container it is a dry run", func() {
				for _, action := range []v1alpha1.Action{v1alpha1.WorkflowActionConfigure, v1alpha1.WorkflowActionDelete} {
					resources := resourcesFor(pipeline.ForResource(promise, "", action, resourceRequest, false))
					Expect(allContainers(resources)).To(HaveEach(HaveField("Env",
						Not(ContainElement(HaveField("Name", v1alpha1.KratixDryRunEnvVar))))), string(action))
				}
			})
		})

		When("the request is live", func() {
			BeforeEach(func() {
				promise.Spec.Workflows.Config.DryRun = &v1alpha1.DryRunWorkflowConfig{Supported: true, PipelineNamespace: "dry-ns"}
			})

			It("runs in the live pipeline namespace with unmarked names", func() {
				f := pipeline.ForResource(promise, "", v1alpha1.WorkflowActionConfigure, resourceRequest, false)
				Expect(f.DryRun).To(BeFalse())
				Expect(f.Namespace).To(Equal("resource-ns"))

				resources := resourcesFor(f)
				Expect(resources.Job.Namespace).To(Equal("resource-ns"))
				Expect(resources.Job.Name).To(HavePrefix("kratix-promiseName-resourceName-team-a-pipelineName-"))
				Expect(strings.Join(workWriterArgs(resources), " ")).To(ContainSubstring("--resource-namespace team-a"))
				Expect(resources.Job.Labels).To(HaveKeyWithValue(v1alpha1.ResourceNamespaceLabel, "team-a"))

				expectedName := "promiseName-resource-configure-pipelineName-team-a"
				Expect(resources.Shared.ClusterRoles).To(HaveLen(1))
				Expect(resources.Shared.ClusterRoles[0].Name).To(Equal(expectedName))
				Expect(resources.Shared.ClusterRoleBindings).To(HaveLen(1))
				Expect(resources.Shared.ClusterRoleBindings[0].Name).To(Equal(expectedName))
			})
		})
	})
})

func rbacObjects(resources v1alpha1.PipelineJobResources) []client.Object {
	objects := []client.Object{resources.Shared.ServiceAccount}
	for i := range resources.Shared.Roles {
		objects = append(objects, &resources.Shared.Roles[i])
	}
	for i := range resources.Shared.RoleBindings {
		objects = append(objects, &resources.Shared.RoleBindings[i])
	}
	for i := range resources.Shared.ClusterRoles {
		objects = append(objects, &resources.Shared.ClusterRoles[i])
	}
	for i := range resources.Shared.ClusterRoleBindings {
		objects = append(objects, &resources.Shared.ClusterRoleBindings[i])
	}
	return objects
}

func rbacNames(resources v1alpha1.PipelineJobResources) []string {
	var names []string
	for _, obj := range rbacObjects(resources) {
		kind := obj.GetObjectKind().GroupVersionKind().Kind
		names = append(names, kind+"/"+obj.GetNamespace()+"/"+obj.GetName())
	}
	return names
}

func matchUserPermissionsLabels(pipelineJobResources *v1alpha1.PipelineJobResources, labels map[string]string) {
	jobLabels := pipelineJobResources.Job.GetLabels()
	Expect(labels).To(SatisfyAll(
		HaveKeyWithValue(v1alpha1.PromiseNameLabel, jobLabels[v1alpha1.PromiseNameLabel]),
		HaveKeyWithValue(v1alpha1.PipelineNameLabel, pipelineJobResources.Name),
		HaveKeyWithValue(v1alpha1.WorkflowTypeLabel, jobLabels[v1alpha1.WorkflowTypeLabel]),
		HaveKeyWithValue(v1alpha1.WorkflowActionLabel, jobLabels[v1alpha1.WorkflowActionLabel]),
	))
}

func matchClusterRolesAndBindings(clusterRoles []rbacv1.ClusterRole, clusterRoleBindings []rbacv1.ClusterRoleBinding, factory *v1alpha1.PipelineFactory, sa *corev1.ServiceAccount) {
	ExpectWithOffset(1, clusterRoles).To(HaveLen(1))
	ExpectWithOffset(1, clusterRoles[0].GetName()).To(Equal(factory.ID))
	ExpectWithOffset(1, clusterRoles[0].GetLabels()).To(HaveKeyWithValue(v1alpha1.PromiseNameLabel, factory.Promise.GetName()))
	ExpectWithOffset(1, clusterRoles[0].Rules).To(ConsistOf(rbacv1.PolicyRule{
		APIGroups: []string{v1alpha1.GroupVersion.Group},
		Resources: []string{v1alpha1.PromisePlural, v1alpha1.PromisePlural + "/status", "works"},
		Verbs:     []string{"get", "list", "update", "create", "patch"},
	}))

	ExpectWithOffset(1, clusterRoleBindings).To(HaveLen(1))
	ExpectWithOffset(1, clusterRoleBindings[0].GetName()).To(Equal(factory.ID))
	ExpectWithOffset(1, clusterRoleBindings[0].GetLabels()).To(HaveKeyWithValue(v1alpha1.PromiseNameLabel, factory.Promise.GetName()))
	ExpectWithOffset(1, clusterRoleBindings[0].RoleRef).To(Equal(rbacv1.RoleRef{
		APIGroup: rbacv1.GroupName,
		Kind:     "ClusterRole",
		Name:     "factoryID",
	}))

	ExpectWithOffset(1, clusterRoleBindings[0].Subjects).To(ConsistOf(rbacv1.Subject{
		Kind:      rbacv1.ServiceAccountKind,
		Namespace: sa.GetNamespace(),
		Name:      sa.GetName(),
	}))
}

func matchResourceRolesAndBindings(roles []rbacv1.Role, bindings []rbacv1.RoleBinding, factory *v1alpha1.PipelineFactory, sa *corev1.ServiceAccount, promiseCrd *apiextensionsv1.CustomResourceDefinition) {
	Expect(roles).To(HaveLen(1))
	Expect(roles[0].GetName()).To(Equal(factory.ID))
	Expect(roles[0].GetNamespace()).To(Equal(factory.Namespace))
	Expect(roles[0].GetLabels()).To(HaveKeyWithValue(v1alpha1.PromiseNameLabel, factory.Promise.GetName()))
	Expect(roles[0].Rules).To(ConsistOf(rbacv1.PolicyRule{
		APIGroups: []string{promiseCrd.Spec.Group},
		Resources: []string{promiseCrd.Spec.Names.Plural, promiseCrd.Spec.Names.Plural + "/status"},
		Verbs:     []string{"get", "list", "update", "create", "patch"},
	}, rbacv1.PolicyRule{
		APIGroups: []string{v1alpha1.GroupVersion.Group},
		Resources: []string{"works"},
		Verbs:     []string{"get", "list", "update", "create", "patch"},
	}))

	Expect(bindings).To(HaveLen(1))
	Expect(bindings[0].GetName()).To(Equal(factory.ID))
	Expect(bindings[0].GetNamespace()).To(Equal(factory.Namespace))
	Expect(bindings[0].GetLabels()).To(HaveKeyWithValue(v1alpha1.PromiseNameLabel, factory.Promise.GetName()))
	Expect(bindings[0].RoleRef).To(Equal(rbacv1.RoleRef{
		APIGroup: rbacv1.GroupName,
		Kind:     "Role",
		Name:     "factoryID",
	}))
	Expect(bindings[0].Subjects).To(ConsistOf(rbacv1.Subject{
		Kind:      rbacv1.ServiceAccountKind,
		Namespace: sa.GetNamespace(),
		Name:      sa.GetName(),
	}))
}

func matchConfigureConfigMap(c *corev1.ConfigMap, factory *v1alpha1.PipelineFactory) {
	ExpectWithOffset(1, c.GetName()).To(Equal("destination-selectors-" + factory.Promise.GetName()))
	ExpectWithOffset(1, c.GetNamespace()).To(Equal(factory.Namespace))
	ExpectWithOffset(1, c.GetLabels()).To(HaveKeyWithValue(v1alpha1.PromiseNameLabel, factory.Promise.GetName()))
	ExpectWithOffset(1, c.Data).To(
		HaveKeyWithValue(
			"destinationSelectors",
			"- matchlabels:\n    label: value\n  source: promise\n- matchlabels:\n    another-label: another-value\n  source: promise\n"))
}

func promiseHash(promise *v1alpha1.Promise) string {
	uPromise, err := promise.ToUnstructured()
	Expect(err).ToNot(HaveOccurred())
	h, err := hash.ComputeHashForResource(uPromise)
	Expect(err).ToNot(HaveOccurred())
	return h
}

func resourceHash(resource *unstructured.Unstructured) string {
	h, err := hash.ComputeHashForResource(resource)
	Expect(err).ToNot(HaveOccurred())
	return h
}

func combinedHash(hashes ...string) string {
	return hash.ComputeHash(strings.Join(hashes, "-"))
}

func createWatchDeployment() rbacv1.PolicyRule {
	return rbacv1.PolicyRule{
		Verbs:         []string{"watch", "create"},
		APIGroups:     []string{"", "apps"},
		Resources:     []string{"deployments", "deployments/status"},
		ResourceNames: []string{"a-deployment", "b-deployment"},
	}
}

func unstructuredPipeline(name string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "platform.kratix.io/v1alpha1",
		"kind":       "Pipeline",
		"metadata":   map[string]interface{}{"name": name},
		"spec": map[string]interface{}{
			"containers": []interface{}{map[string]interface{}{"name": "c", "image": "img"}},
		},
	}}
}

// flagValue returns the arg following flag, or "<flag missing>" so a missing flag fails an Equal on any value.
func flagValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return "<" + flag + " missing>"
}
