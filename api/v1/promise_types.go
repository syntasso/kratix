/*
Copyright 2021 Syntasso.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1

import (
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// PromiseSpec defines the desired state of Promise
type PromiseSpec struct {
	// The CRD that defines what a request for this Promise looks like
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:EmbeddedResource
	// +kubebuilder:validation:Optional
	API *runtime.RawExtension `json:"api,omitempty"`

	// Which Destinations the Promise's workloads go to
	DestinationSelectors []DestinationSelector `json:"destinationSelectors,omitempty"`

	// The other Promises this one depends on
	RequiredPromises []RequiredPromise `json:"requiredPromises,omitempty"`

	// What runs when the Promise is installed or updated
	Promise ResourceSpec `json:"promise,omitempty"`

	// What runs for each request
	Resource ResourceSpec `json:"resource,omitempty"`
}

// DestinationSelector picks the Destinations workloads go to
type DestinationSelector struct {
	// Labels a Destination must have
	MatchLabels map[string]string `json:"matchLabels,omitempty"`
}

// RequiredPromise is another Promise this one depends on
type RequiredPromise struct {
	// Name of the required Promise
	Name string `json:"name,omitempty"`
	// Which versions of the required Promise are accepted; any version when empty
	Version *VersionRule `json:"version,omitempty"`
}

// VersionRule says which versions of a Promise are accepted
type VersionRule struct {
	// Semver ranges, such as ^1.2 or >=1.2 <2
	Ranges []string `json:"ranges,omitempty"`
	// Regular expressions a version must match, for Promises not versioned with semver
	Matches []string `json:"matches,omitempty"`
}

// ResourceSpec defines the steps that run, and their settings, for the Promise itself or for each request
type ResourceSpec struct {
	// Values every step starts from
	StepDefaults *StepDefaults `json:"stepDefaults,omitempty"`

	// Whether these steps support dry runs, and where dry-run pipelines run
	DryRun *DryRunConfig `json:"dryRun,omitempty"`

	// The work done
	Steps []Step `json:"steps,omitempty"`
}

// StepDefaults holds the values every step starts from
type StepDefaults struct {
	// Values every pipeline step starts from
	Pipeline *PipelineDefaults `json:"pipeline,omitempty"`
}

// PipelineDefaults holds the values every pipeline step starts from
type PipelineDefaults struct {
	// Namespace the pipelines run in; needs to be an existing namespace
	Namespace string `json:"namespace,omitempty"`
	// How often configure pipelines run again; if not set, the platform-wide interval applies
	ReconciliationInterval *metav1.Duration `json:"reconciliationInterval,omitempty"`
}

// DryRunConfig says whether steps support dry runs
type DryRunConfig struct {
	// Every pipeline step avoids external side effects in a dry run while still producing its normal output
	// +kubebuilder:default=false
	Supported bool `json:"supported,omitempty"`
	// Namespace every dry-run pipeline runs in; when unset they run in the request's namespace
	Namespace string `json:"namespace,omitempty"`
}

// Step is one piece of work a Promise does
type Step struct {
	// The step's name in this Promise: lowercase letters, digits and '-', up to 63 characters. It names and labels the step's Kubernetes objects.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	ID string `json:"id"`

	// Runs containers in a Kubernetes Job
	Pipeline *PipelineStep `json:"pipeline,omitempty"`

	// Objects sent to Destinations without running a container
	Manifests []runtime.RawExtension `json:"manifests,omitempty"`
}

// PipelineStep defines the pipelines a step runs
type PipelineStep struct {
	// Labels and annotations Kratix adds to the pipeline's Job
	Metadata *PipelineMetadata `json:"metadata,omitempty"`
	// Runs when the request is created or updated
	Configure *PipelineSpec `json:"configure,omitempty"`
	// Runs when the request is deleted
	Delete *PipelineSpec `json:"delete,omitempty"`
}

// PipelineMetadata holds the labels and annotations Kratix adds to a pipeline's Job
type PipelineMetadata struct {
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// PipelineSpec defines how a pipeline runs
type PipelineSpec struct {
	// Containers to run, in order
	Containers []Container `json:"containers,omitempty"`
	// References to Secrets in the same namespace used for pulling container images
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
	// Options for the Kubernetes Job that runs this pipeline
	JobOptions *JobOptions `json:"jobOptions,omitempty"`
	// Node selector labels for scheduling the pipeline Job Pod
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// RBAC configuration for the pipeline ServiceAccount and additional permissions
	RBAC *RBAC `json:"rbac,omitempty"`
	// Restart policy for the pipeline Job Pod; defaults to OnFailure
	RestartPolicy corev1.RestartPolicy `json:"restartPolicy,omitempty"`
	// Tolerations applied to the pipeline Job Pod for scheduling on tainted nodes
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`
	// Additional volumes to mount into pipeline containers
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	Volumes []corev1.Volume `json:"volumes,omitempty"`
}

// RBAC defines the ServiceAccount and additional permissions for the pipeline
type RBAC struct {
	// Name of an existing ServiceAccount to use for the pipeline Job. If empty, Kratix creates one automatically
	ServiceAccount string `json:"serviceAccount,omitempty"`
	// Additional RBAC permissions to grant to the pipeline ServiceAccount
	Permissions []Permission `json:"permissions,omitempty"`
}

// Permission defines an additional RBAC PolicyRule scoped to an optional namespace
type Permission struct {
	// Namespace in which this permission applies. Use "*" for all namespaces
	ResourceNamespace string `json:"resourceNamespace,omitempty"`
	rbacv1.PolicyRule `json:",inline"`
}

// JobOptions defines configuration for the Kubernetes Job that runs the pipeline
type JobOptions struct {
	// Number of retries before marking the pipeline Job as failed
	BackoffLimit *int32 `json:"backoffLimit,omitempty"`
	// Number of seconds to retain the pipeline Job after it finishes
	TTLSecondsAfterFinished *int32 `json:"ttlSecondsAfterFinished,omitempty"`
}

// Container defines a single pipeline container
type Container struct {
	// Name of the container; must be unique within the pipeline
	Name string `json:"name,omitempty"`
	// OCI image reference for this container
	Image string `json:"image,omitempty"`
	// Arguments passed to the container entrypoint
	Args []string `json:"args,omitempty"`
	// Entrypoint command; replaces the image's default ENTRYPOINT
	Command []string `json:"command,omitempty"`
	// Environment variables to set in the container
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	Env []corev1.EnvVar `json:"env,omitempty"`
	// Sources from which to populate environment variables in the container
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	EnvFrom []corev1.EnvFromSource `json:"envFrom,omitempty"`
	// Volumes to mount into the container's filesystem
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	VolumeMounts []corev1.VolumeMount `json:"volumeMounts,omitempty"`
	// Policy for pulling the container image; defaults to IfNotPresent
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`
	// Security context for this container, overriding pod-level defaults
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	SecurityContext *corev1.SecurityContext `json:"securityContext,omitempty"`
	// CPU and memory resource requests and limits for this container
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,path=promises,categories=kratix
// +kubebuilder:unservedversion

// Promise is the Schema for the promises API
type Promise struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PromiseSpec   `json:"spec,omitempty"`
	Status PromiseStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// PromiseList contains a list of Promise
type PromiseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Promise `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &Promise{}, &PromiseList{})
		return nil
	})
}
