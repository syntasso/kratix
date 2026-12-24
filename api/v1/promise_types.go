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
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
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
	Promise StepsSpec `json:"promise,omitempty"`

	// What runs for each request
	Resource StepsSpec `json:"resource,omitempty"`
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

// StepsSpec defines the steps that run, and their settings, for the Promise itself or for each request
type StepsSpec struct {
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
	// The step's name in this Promise: lowercase letters, digits and '-', up to 63 characters. It names and labels the step's Kubernetes objects. self, promise, each and global are reserved.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	ID string `json:"id"`

	// Steps this one runs after, and is deleted before
	// +listType=set
	Needs []string `json:"needs,omitempty"`

	// Runs containers in a Kubernetes Job
	Pipeline *PipelineStep `json:"pipeline,omitempty"`

	// Objects sent to Destinations without running a container. Values can hold CEL expressions, such as
	// ${self.spec.size}, where self is the request, or the Promise under spec.promise. They can read spec,
	// status, and the name, namespace, labels and annotations in metadata. An expression that is the whole
	// value keeps its type: use ${string(self.spec.size)} where text is needed. Write $${ for a literal ${.
	// Avoid reading a status value that changes on every run, as the steps may never stop running.
	Manifests []runtime.RawExtension `json:"manifests,omitempty"`
}

// PipelineStep defines the pipelines a step runs
type PipelineStep struct {
	// Labels and annotations Kratix adds to the pipeline's Job
	Metadata *PipelineMetadata `json:"metadata,omitempty"`
	// Runs when the request is created or updated
	Configure *platformv1alpha1.PipelineSpec `json:"configure,omitempty"`
	// Runs when the request is deleted
	Delete *platformv1alpha1.PipelineSpec `json:"delete,omitempty"`
}

// PipelineMetadata holds the labels and annotations Kratix adds to a pipeline's Job
type PipelineMetadata struct {
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,path=promises,categories=kratix
// +kubebuilder:unservedversion

// Promise is the Schema for the promises API
type Promise struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PromiseSpec                    `json:"spec,omitempty"`
	Status platformv1alpha1.PromiseStatus `json:"status,omitempty"`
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
