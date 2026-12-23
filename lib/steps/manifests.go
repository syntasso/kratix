package steps

import (
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/lib/hash"
	"github.com/syntasso/kratix/lib/resourceutil"
)

func (b desiredStateBuilder) desiredForManifestsStep(step platformv1.Step, statusesOfEarlierSteps []platformv1alpha1.StepStatus,
) ([]client.Object, platformv1alpha1.StepStatus, error) {
	hash, err := manifestsStepHash(b.workflowSteps, step, b.obj, findHashesOfNeededSteps(step, statusesOfEarlierSteps))
	if err != nil {
		return nil, platformv1alpha1.StepStatus{}, err
	}
	lastObservedStepStatus := findStepStatusWithHash(b.lastObservedStepStatuses, step.ID, hash)

	state := checkWhetherManifestsStepCanStart(step, statusesOfEarlierSteps)
	var objects []client.Object
	if state.readyToStart {
		work, err := buildManifestsWork(b.workflowSteps, step, b.obj)
		if err != nil {
			return nil, platformv1alpha1.StepStatus{}, err
		}
		objects = []client.Object{work}
	}
	return objects, platformv1alpha1.StepStatus{
		ID:                 step.ID,
		Hash:               hash,
		Phase:              state.phase,
		Message:            state.message,
		LastTransitionTime: b.lastTransitionTime(lastObservedStepStatus, state.phase),
		Manifests:          &platformv1alpha1.StepOutputs{Work: manifestsWorkName(b.workflowSteps, step, b.obj)},
	}, nil
}

// A manifests step has succeeded as soon as its Work is written.
func checkWhetherManifestsStepCanStart(step platformv1.Step, statusesOfEarlierSteps []platformv1alpha1.StepStatus) stepState {
	neededStepsNotYetSucceeded := findNeededStepsNotYetSucceeded(step, statusesOfEarlierSteps)
	if len(neededStepsNotYetSucceeded) > 0 {
		return stepState{phase: platformv1alpha1.StepPhasePending, message: waitingForMessage(neededStepsNotYetSucceeded)}
	}
	return stepState{phase: platformv1alpha1.StepPhaseSucceeded, readyToStart: true}
}

func buildManifestsWork(workflowSteps WorkflowSteps, step platformv1.Step, obj *unstructured.Unstructured) (*platformv1alpha1.Work, error) {
	var manifests platformv1alpha1.Dependencies
	for _, manifest := range step.Manifests {
		var object map[string]any
		// utiljson keeps whole numbers as int64, as unstructured objects expect.
		if err := utiljson.Unmarshal(manifest.Raw, &object); err != nil {
			return nil, fmt.Errorf("step %q: reading manifest: %w", step.ID, err)
		}
		manifests = append(manifests, platformv1alpha1.Dependency{Unstructured: unstructured.Unstructured{Object: object}})
	}
	content, err := manifests.Marshal()
	if err != nil {
		return nil, err
	}
	compressed, err := compression.CompressContent(content)
	if err != nil {
		return nil, err
	}

	promise := workflowSteps.Promise
	group := platformv1alpha1.WorkloadGroup{
		ID:        hash.ComputeHash(platformv1alpha1.DefaultWorkloadGroupDirectory),
		Directory: platformv1alpha1.DefaultWorkloadGroupDirectory,
		Workloads: []platformv1alpha1.Workload{{Content: string(compressed), Filepath: step.ID + ".yaml"}},
	}
	if len(promise.Spec.DestinationSelectors) > 0 {
		group.DestinationSelectors = []platformv1alpha1.WorkloadGroupScheduling{{
			MatchLabels: platformv1alpha1.SquashPromiseScheduling(promise.Spec.DestinationSelectors),
			Source:      "promise",
		}}
	}

	work := &platformv1alpha1.Work{
		ObjectMeta: metav1.ObjectMeta{Name: manifestsWorkName(workflowSteps, step, obj)},
		Spec: platformv1alpha1.WorkSpec{
			PromiseName:    promise.GetName(),
			WorkloadGroups: []platformv1alpha1.WorkloadGroup{group},
		},
	}
	if workflowSteps.WorkflowType == platformv1alpha1.WorkflowTypePromise {
		work.Namespace = platformv1alpha1.SystemNamespace
		work.Labels = resourceutil.GetWorkLabels(promise.GetName(), "", "", step.ID, platformv1alpha1.WorkTypePromise)
	} else {
		work.Namespace = promise.ResourceWorkflowNamespaceFor(obj.GetNamespace(), false)
		work.Spec.ResourceName = obj.GetName()
		resourceNamespace := ""
		if promise.ResourceWorkflowNamespaceSetFor(false) {
			resourceNamespace = obj.GetNamespace()
		}
		work.Labels = resourceutil.GetWorkLabels(promise.GetName(), obj.GetName(), resourceNamespace, step.ID, platformv1alpha1.WorkTypeResource)
	}
	work.Labels[StepLabel] = step.ID
	return work, nil
}

// manifestsWorkName is fixed for a step, so a change to its manifests updates the one Work rather
// than adding a second Work that writes the same objects to a Destination. The readable part can be
// the same for two steps, so the hash is what tells them apart.
func manifestsWorkName(workflowSteps WorkflowSteps, step platformv1.Step, obj *unstructured.Unstructured) string {
	nameParts := []string{workflowSteps.Promise.GetName()}
	if workflowSteps.WorkflowType == platformv1alpha1.WorkflowTypeResource {
		nameParts = append(nameParts, obj.GetName())
		if workflowSteps.Promise.ResourceWorkflowNamespaceSetFor(false) {
			nameParts = append(nameParts, obj.GetNamespace())
		}
	}
	nameParts = append(nameParts, step.ID)

	// No part can contain a "/", so different parts never join to the same text.
	suffix := hash.ComputeHash(string(workflowSteps.WorkflowType) + "/" + strings.Join(nameParts, "/"))[:hashLength]
	prefix := strings.Join(nameParts, "-")
	if limit := maxNameLength - hashLength - 1; len(prefix) > limit {
		prefix = strings.TrimRight(prefix[:limit], "-.")
	}
	return prefix + "-" + suffix
}
