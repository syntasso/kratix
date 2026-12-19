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

package v1alpha1

import (
	"fmt"

	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/lib/hash"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

const (
	DefaultWorkloadGroupDirectory        = "."
	KratixPrefix                         = "kratix.io/"
	PromiseVersionLabel                  = KratixPrefix + "promise-version"
	PromiseNameLabel                     = KratixPrefix + "promise-name"
	AggregateToViewLabel                 = KratixPrefix + "aggregate-to-view"
	AggregateToEditLabel                 = KratixPrefix + "aggregate-to-edit"
	ResourceNameLabel                    = KratixPrefix + "resource-name"
	ResourceNamespaceLabel               = KratixPrefix + "resource-namespace"
	PipelineNameLabel                    = KratixPrefix + "pipeline-name"
	PipelineNamespaceLabel               = KratixPrefix + "pipeline-namespace"
	WorkTypeLabel                        = KratixPrefix + "work-type"
	WorkActionLabel                      = KratixPrefix + "work-action"
	WorkLabel                            = KratixPrefix + "work"
	UserPermissionResourceNamespaceLabel = KratixPrefix + "resource-namespace"

	// Job annotations for cross-namespace resource identification
	JobResourceNamespaceAnnotation  = KratixPrefix + "job-resource-namespace"
	JobResourceNameAnnotation       = KratixPrefix + "job-resource-name"
	JobResourceKindAnnotation       = KratixPrefix + "job-resource-kind"
	JobResourceAPIVersionAnnotation = KratixPrefix + "job-resource-api-version"

	WorkTypePromise                   = "promise"
	WorkTypeResource                  = "resource"
	WorkTypeStaticDependency          = "static-dependency"
	DryRunLabel                       = KratixPrefix + "dry-run"
	DryRunSummaryLabel                = KratixPrefix + "dry-run-summary"
	DryRunOwnerLabel                  = KratixPrefix + "dry-run-owner"
	DryRunResourceNameAnnotation      = KratixPrefix + "dry-run-resource-name"
	DryRunResourceNamespaceAnnotation = KratixPrefix + "dry-run-resource-namespace"

	// DryRunOwnerNamespaceLabel goes with DryRunOwnerLabel: DryRun names are only unique per
	// namespace, and DryRuns from many namespaces can share one dry-run pipeline namespace.
	DryRunOwnerNamespaceLabel = KratixPrefix + "dry-run-owner-namespace"

	// RedeliverLabel on a Work or WorkPlacement asks Kratix to deliver its workloads again, even
	// after a rejection. Kratix removes it once the delivery is accepted.
	RedeliverLabel = KratixPrefix + "redeliver"

	// Compound Promise traceability. A compound Promise's workflow labels the
	// component resource requests it emits, linking each back to the compound
	// request that produced it. These are not dry-run specific: in a normal run
	// the labels travel with the request onto the platform, so "which compound
	// request created this?" is a label selector. Dry run additionally uses
	// ParentResourceNameLabel to tell a component request apart from an ordinary
	// workload in the compound Promise's pipeline output.
	ParentPromiseNameLabel       = KratixPrefix + "parent-promise-name"
	ParentResourceNameLabel      = KratixPrefix + "parent-resource-name"
	ParentResourceNamespaceLabel = KratixPrefix + "parent-resource-namespace"

	// DryRunParentLabel links a component DryRun back to the compound DryRun that
	// raised it, so the compound one can find its children and aggregate them.
	DryRunParentLabel = KratixPrefix + "dry-run-parent"
)

// WorkStatus defines the observed state of Work
type WorkStatus struct {
	// Current conditions of the Work. Includes a Ready condition indicating all WorkPlacements are written successfully
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Number of WorkPlacements currently scheduled for this Work
	WorkPlacements int `json:"workPlacements,omitempty"`
	// Total number of WorkPlacements that have been created for this Work
	WorkPlacementsCreated int `json:"workPlacementsCreated,omitempty"`
	// Write state of each WorkPlacement of this Work, sorted by WorkPlacement name.
	// WorkPlacements that are being deleted are not listed.
	// +optional
	WorkPlacementStatuses []WorkPlacementWriteStatus `json:"workPlacementStatuses,omitempty"`
}

// WorkPlacementWriteStatus is the write state of one WorkPlacement of a Work.
type WorkPlacementWriteStatus struct {
	// Name of the WorkPlacement
	Name string `json:"name"`
	// Name of the Destination the WorkPlacement writes to
	Destination string `json:"destination"`
	// Status of the WorkPlacement's WriteSucceeded condition: True, False or Unknown.
	// Empty when the WorkPlacement has not been written yet.
	Status string `json:"status"`
	// Reason of the WorkPlacement's WriteSucceeded condition
	Reason string `json:"reason"`
	// Message of the WorkPlacement's WriteSucceeded condition
	Message string `json:"message"`
	// Link to the latest delivery of the WorkPlacement's workloads, such as a pull request.
	// Empty when the Destination's StateStore has no delivery mode.
	// +optional
	DeliveryURL string `json:"deliveryURL,omitempty"`
}

const (
	// Reasons for the Work's WriteSucceeded condition.
	WorkplacementsFailingReason                  = "WorkplacementsFailing"
	WorkplacementsRejectedReason                 = "WorkplacementsRejected"
	WorkplacementsAwaitingDeliveryReason         = "WorkplacementsAwaitingDelivery"
	WorkplacementsWrittenReason                  = "WorkplacementsWritten"
	WaitingForWorkplacementsToBeReconciledReason = "WaitingForWorkplacementsToBeReconciled"
)

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:categories=kratix
//+kubebuilder:printcolumn:name="STATUS",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].message`,description="Status of this Work."

// Work is the Schema for the works API
type Work struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   WorkSpec   `json:"spec,omitempty"`
	Status WorkStatus `json:"status,omitempty"`
}

// WorkSpec defines the desired state of Work
type WorkSpec struct {
	// Timestamp of the creation of this work
	LastExecutionTimestamp metav1.Time `json:"lastExecutionTimestamp,omitempty"`
	// Groups of workloads to be scheduled to Destinations. Each group can target different Destinations via label selectors
	WorkloadGroups []WorkloadGroup `json:"workloadGroups,omitempty"`
	// Name of the Promise that generated this Work
	PromiseName string `json:"promiseName,omitempty"`
	// Name of the Resource Request that generated this Work. Empty for Promise-level dependencies
	// +optional
	ResourceName string `json:"resourceName,omitempty"`
}

func NewPromiseDependenciesWork(promise *Promise, name string) (*Work, error) {
	work := &Work{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: SystemNamespace,
			Labels:    promise.GenerateSharedLabels(),
		},
		Spec: WorkSpec{
			PromiseName: promise.GetName(),
		},
	}

	yamlBytes, err := promise.Spec.Dependencies.Marshal()
	if err != nil {
		return nil, err
	}

	workContent, err := compression.CompressContent(yamlBytes)
	if err != nil {
		return nil, err
	}

	work.Spec.WorkloadGroups = []WorkloadGroup{
		{
			ID:        hash.ComputeHash(DefaultWorkloadGroupDirectory),
			Directory: DefaultWorkloadGroupDirectory,
			Workloads: []Workload{
				{
					Content:  string(workContent),
					Filepath: fmt.Sprintf("static/%s-dependencies.yaml", promise.GetName()),
				},
			},
		},
	}

	if len(promise.Spec.DestinationSelectors) > 0 {
		work.Spec.WorkloadGroups[0].DestinationSelectors = []WorkloadGroupScheduling{
			{
				MatchLabels: SquashPromiseScheduling(promise.Spec.DestinationSelectors),
				Source:      "promise",
			},
		}
	}

	return work, nil
}

func (w *Work) IsReadyAtCurrentGeneration() bool {
	ready := meta.FindStatusCondition(w.Status.Conditions, "Ready")
	return ready != nil && ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == w.GetGeneration()
}

func (w *Work) IsResourceRequest() bool {
	return w.Spec.ResourceName != ""
}

func (w *Work) IsDependency() bool {
	return w.Spec.ResourceName == ""
}

// WorkloadGroup represents a set of workloads in a particular directory that should
// be scheduled to a Destination.
type WorkloadGroup struct {
	// List of workloads to be written to the Destination StateStore
	// +optional
	Workloads []Workload `json:"workloads,omitempty"`
	// Directory within the pipeline output where these workloads originated
	Directory string `json:"directory,omitempty"`
	// Unique identifier for this workload group, derived from a hash of the directory
	ID string `json:"id,omitempty"`
	// Label selectors used to determine which Destinations should receive this workload group
	DestinationSelectors []WorkloadGroupScheduling `json:"destinationSelectors,omitempty"`
}

// WorkloadGroupScheduling defines label-based scheduling for a workload group
type WorkloadGroupScheduling struct {
	// Labels that a Destination must match to receive this workload group
	MatchLabels map[string]string `json:"matchLabels,omitempty"`
	// Origin of these selectors (e.g. "promise" or "resource")
	Source string `json:"source,omitempty"`
}

// Workload represents a single manifest file to be written to a Destination StateStore
type Workload struct {
	// Path of the file relative to the workload group directory
	// +optional
	Filepath string `json:"filepath,omitempty"`
	// Content of the workload manifest, base64 encoded and gzip compressed
	Content string `json:"content,omitempty"`
}

//+kubebuilder:object:root=true

// WorkList contains a list of Work
type WorkList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Work `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &Work{}, &WorkList{})
		return nil
	})
}

// Returns the WorkloadGroupScheduling for the given source and directory
func (w *Work) GetWorkloadGroupScheduling(source, directory string) *WorkloadGroupScheduling {
	var promiseWorkflowSelectors *WorkloadGroupScheduling
	for _, wg := range w.Spec.WorkloadGroups {
		if wg.Directory == directory {
			for _, selectors := range wg.DestinationSelectors {
				if selectors.Source == source {
					promiseWorkflowSelectors = &selectors
					break
				}
			}
			break
		}
	}
	return promiseWorkflowSelectors
}

func (w *Work) GetDefaultScheduling(source string) *WorkloadGroupScheduling {
	return w.GetWorkloadGroupScheduling(source, DefaultWorkloadGroupDirectory)
}
