/*
Copyright 2021 Syntasso.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

distributed under the License is distributed on an "AS IS" BASIS,
Unless required by applicable law or agreed to in writing, software
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

const DryRunResourceMetadataAnnotation = KratixPrefix + "dry-run-resource-metadata"

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:categories=kratix

// DryRun previews the output of a resource request without applying it to a real Destination.
// Note that DryRun as a feature is under preview; its API is subject to breaking changes.
type DryRun struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DryRunSpec   `json:"spec"`
	Status DryRunStatus `json:"status,omitempty"`
}

// DryRunSpec defines the desired state of DryRun.
type DryRunSpec struct {
	// PromiseRef is the name of the Promise.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="promiseRef is immutable"
	PromiseRef DryRunPromiseRef `json:"promiseRef"`
	// ResourceRequestRef identifies the live ResourceRequest to diff against.
	// When the referenced object is not found, the diff treats the request as new (all files added).
	ResourceRequestRef DryRunResourceRequestRef `json:"resourceRequestRef"`
	// Resource is the proposed Resource Request, including its spec and optional metadata.
	// +kubebuilder:validation:XValidation:rule="has(self.metadata) == has(oldSelf.metadata) && (!has(self.metadata) || self.metadata == oldSelf.metadata)",message="resource.metadata is immutable; create a new DryRun"
	Resource DryRunResource `json:"resource"`
}

// DryRunResourceMetadata is a map so Kubernetes keeps unknown keys for CEL to reject.
type DryRunResourceMetadata map[string]map[string]string

func (m DryRunResourceMetadata) Labels() map[string]string {
	return m["labels"]
}

func (m DryRunResourceMetadata) Annotations() map[string]string {
	return m["annotations"]
}

// DryRunResource describes the request presented to the dry-run pipeline.
type DryRunResource struct {
	// Metadata accepts only labels and annotations. Proposed values override matching live values and cannot be changed after creation.
	// +kubebuilder:validation:MaxProperties=2
	// +kubebuilder:validation:XValidation:rule="self.all(k, k in ['labels', 'annotations'])",message="only labels and annotations are allowed"
	// +kubebuilder:validation:XValidation:rule="self.all(k, type(self[k]) == map && self[k].all(key, type(self[k][key]) == string))",message="labels and annotations must be maps of strings"
	// +optional
	Metadata DryRunResourceMetadata `json:"metadata"`
	// Spec is the complete proposed spec in the shape expected by the Promise's resource API.
	Spec runtime.RawExtension `json:"spec"`
}

// DryRunPromiseRef names a Promise.
type DryRunPromiseRef struct {
	Name string `json:"name"`
	// Version selects the PromiseRevision used to execute the DryRun. It defaults to latest.
	// +optional
	// +kubebuilder:default=latest
	Version string `json:"version,omitempty"`
}

// DryRunResourceRequestRef names the live ResourceRequest to diff against.
type DryRunResourceRequestRef struct {
	Name string `json:"name"`
	// Namespace of the live ResourceRequest. Defaults to the DryRun's own namespace when omitted.
	Namespace string `json:"namespace,omitempty"`
}

// Phases reported in DryRunComponentStatus.
const (
	DryRunComponentPending   = "Pending"
	DryRunComponentSucceeded = "Succeeded"
	DryRunComponentFailed    = "Failed"
)

// DryRunStatus defines the observed state of DryRun.
type DryRunStatus struct {
	// PromiseVersion is the exact PromiseRevision selected for this DryRun.
	PromiseVersion string `json:"promiseVersion,omitempty"`

	// Conditions holds status conditions.
	//
	// "Completed" is True once the summary has been written. For a compound request it
	// stays True even when a component failed, because a partial summary is still
	// useful -- so do not gate on it alone.
	//
	// "ComponentsSucceeded" is set only for compound requests, and is False when any
	// component failed or did not finish. That is the condition to gate on: it
	// distinguishes "the run finished" from "the preview is complete".
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Components reports all component previews discovered by this DryRun.
	// Empty for a non-compound request.
	Components []DryRunComponentStatus `json:"components,omitempty"`
}

// DryRunComponentStatus reports a component preview discovered by a compound DryRun.
type DryRunComponentStatus struct {
	// Promise serving the component request.
	Promise string `json:"promise"`
	// Request is the name of the component resource request.
	Request string `json:"request"`
	// Namespace of the component resource request.
	Namespace string `json:"namespace,omitempty"`
	// DryRun is the name of the DryRun raised for this component. It is empty when
	// the component Promise does not support dry runs.
	DryRun string `json:"dryRun,omitempty"`
	// Phase is Pending, Succeeded or Failed.
	Phase string `json:"phase"`
	// Message carries the detail when Phase is Failed.
	Message string `json:"message,omitempty"`
}

//+kubebuilder:object:root=true

// DryRunList contains a list of DryRun.
type DryRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DryRun `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &DryRun{}, &DryRunList{})
		return nil
	})
}
