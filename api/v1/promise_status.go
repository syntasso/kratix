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
	"encoding/json"
	"reflect"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PromiseStatus defines the observed state of Promise
// +kubebuilder:pruning:PreserveUnknownFields
type PromiseStatus struct {
	// Current conditions of the Promise. Includes Available, WorksSucceeded, and Reconciled conditions
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Version of the Promise, derived from the PromiseRelease if installed via one
	Version string `json:"version,omitempty"`
	// The generation last observed by the controller
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The Kind of the Resource API defined by this Promise (e.g. "Database")
	Kind string `json:"kind,omitempty"`
	// The API version of the Resource API defined by this Promise (e.g. "marketplace.kratix.io/v1alpha1")
	APIVersion string `json:"apiVersion,omitempty"`
	// Overall status of the Promise: Available or Unavailable
	Status string `json:"status,omitempty"`
	// Message set by Promise configure workflow
	Message string `json:"message,omitempty"`
	// Kratix-managed status for this Promise. This field contains fields set by Kratix controllers.
	Kratix KratixPromiseStatus `json:"kratix,omitempty"`
	// Status of each required Promise dependency
	RequiredPromises []RequiredPromiseStatus `json:"requiredPromises,omitempty"`
	// List of other Promises that depend on this Promise
	RequiredBy []RequiredBy `json:"requiredBy,omitempty"`
	// Timestamp of when this Promise was last in an Available state
	LastAvailableTime *metav1.Time `json:"lastAvailableTime,omitempty"`

	// Fields written by Promise workflows through status.yaml. Kept here so
	// typed status updates write them back instead of dropping them.
	Custom map[string]apiextensionsv1.JSON `json:"-"`
}

type promiseStatusFields PromiseStatus

func (s *PromiseStatus) MarshalJSON() ([]byte, error) {
	data, err := json.Marshal(promiseStatusFields(*s))
	if err != nil {
		return nil, err
	}
	if len(s.Custom) == 0 {
		return data, nil
	}

	fields := map[string]json.RawMessage{}
	if err = json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	for key, value := range s.Custom {
		if promiseStatusFieldNames[key] {
			continue
		}
		fields[key] = value.Raw
	}
	return json.Marshal(fields)
}

func (s *PromiseStatus) UnmarshalJSON(data []byte) error {
	var typed promiseStatusFields
	if err := json.Unmarshal(data, &typed); err != nil {
		return err
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for key, value := range fields {
		if promiseStatusFieldNames[key] {
			continue
		}
		if typed.Custom == nil {
			typed.Custom = map[string]apiextensionsv1.JSON{}
		}
		typed.Custom[key] = apiextensionsv1.JSON{Raw: value}
	}
	*s = PromiseStatus(typed)
	return nil
}

var promiseStatusFieldNames = func() map[string]bool {
	names := map[string]bool{}
	statusType := reflect.TypeOf(PromiseStatus{})
	for i := range statusType.NumField() {
		name, _, _ := strings.Cut(statusType.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			names[name] = true
		}
	}
	return names
}()

// KratixPromiseStatus defines the status fields owned by kratix
type KratixPromiseStatus struct {
	// The Kind of the Resource API defined by this Promise (e.g. "Database")
	Kind string `json:"kind,omitempty"`
	// Version of the Promise, derived from the PromiseRelease if installed via one
	Version string `json:"version,omitempty"`
	// The API version of the Resource API defined by this Promise (e.g. "marketplace.kratix.io/v1alpha1")
	APIVersion string `json:"apiVersion,omitempty"`
	// Overall status of the Promise: Available or Unavailable
	Status string `json:"status,omitempty"`
	// Timestamp of when this Promise was last in an Available state
	LastAvailableTime *metav1.Time `json:"lastAvailableTime,omitempty"`
	// Status of the Workflow execution
	Workflows map[string]WorkflowStatus `json:"workflows,omitempty"`
	// The Promise generation for which all resource requests were last reconciled
	ResourcesLastReconciledAtGeneration int64 `json:"resourcesLastReconciledAtGeneration,omitempty"`
}

type WorkflowStatus struct {
	// Status of the Pipeline execution
	Pipelines []WorkflowPipelineStatus `json:"pipelines,omitempty"`
	// Generation at which the workflow was suspended
	SuspendedGeneration                 int64  `json:"suspendedGeneration,omitempty"`
	LastSuccessfulConfigureWorkflowTime string `json:"lastSuccessfulConfigureWorkflowTime,omitempty"`
}

type WorkflowPipelineStatus struct {
	// Name of the workflow
	Name string `json:"name,omitempty"`
	Hash string `json:"hash,omitempty"`
	Job  string `json:"job,omitempty"`
	// Phase of the workflow
	Phase string `json:"phase,omitempty"`
	// Message from the suspended pipeline
	Message     string `json:"message,omitempty"`
	NextRetryAt string `json:"nextRetryAt,omitempty"`
	Attempts    int64  `json:"attempts,omitempty"`
	// Last transition time of the workflow
	LastTransitionTime metav1.Time `json:"lastTransitionTime,omitempty"`
}

// PromiseSummary provides a brief reference to a Promise by name and version
type PromiseSummary struct {
	// Name of the Promise
	Name string `json:"name,omitempty"`
	// Version of the Promise
	Version string `json:"version,omitempty"`
}

// RequiredBy indicates another Promise depends on this one
type RequiredBy struct {
	// The Promise that requires this Promise
	Promise PromiseSummary `json:"promise,omitempty"`
	// The specific version required by the dependent Promise
	RequiredVersion string `json:"requiredVersion,omitempty"`
}

// RequiredPromiseStatus tracks the availability of a required Promise dependency
type RequiredPromiseStatus struct {
	// Name of the required Promise
	Name string `json:"name,omitempty"`
	// Version of the required Promise that this Promise requires
	Version string `json:"version,omitempty"`
	// Current state of the required Promise (e.g. "Available", "Unavailable")
	State string `json:"state,omitempty"`
}
