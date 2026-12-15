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

	// What runs for each request
	Resource ResourceSpec `json:"resource,omitempty"`
}

// ResourceSpec defines what runs for each request
type ResourceSpec struct {
	// The work done for each request
	Steps []Step `json:"steps,omitempty"`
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
}

// PipelineStep defines the pipelines a step runs
type PipelineStep struct {
	// Runs when the request is created or updated
	Configure *PipelineSpec `json:"configure,omitempty"`
}

// PipelineSpec defines how a pipeline runs
type PipelineSpec struct {
	// Containers to run, in order
	Containers []Container `json:"containers,omitempty"`
}

// Container defines a single pipeline container
type Container struct {
	// Name of the container; must be unique within the pipeline
	Name string `json:"name,omitempty"`
	// OCI image reference for this container
	Image string `json:"image,omitempty"`
}

// PromiseStatus defines the observed state of Promise
type PromiseStatus struct{}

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
