package steps

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	work, err := newManifestsWork(b.resourceOrPromiseSteps, step, b.obj)
	if err != nil {
		return nil, platformv1alpha1.StepStatus{}, err
	}
	hash, err := manifestsStepHash(work.Spec, findHashesOfNeededSteps(step, statusesOfEarlierSteps))
	if err != nil {
		return nil, platformv1alpha1.StepStatus{}, err
	}

	lastObservedStepStatus := findStepStatusWithHash(b.lastObservedStepStatuses, step.ID, hash)
	stepStatus := platformv1alpha1.StepStatus{
		ID: step.ID, Hash: hash, Manifests: &platformv1alpha1.StepOutputs{Work: work.Name},
	}

	neededStepsNotYetSucceeded := findNeededStepsNotYetSucceeded(step, statusesOfEarlierSteps)
	if len(neededStepsNotYetSucceeded) > 0 {
		stepStatus.Phase = platformv1alpha1.StepPhasePending
		stepStatus.Message = waitingForMessage(neededStepsNotYetSucceeded)
		stepStatus.LastTransitionTime = b.lastTransitionTime(lastObservedStepStatus, stepStatus.Phase)
		return nil, stepStatus, nil
	}

	stepStatus.Phase = platformv1alpha1.StepPhaseSucceeded
	stepStatus.LastTransitionTime = b.lastTransitionTime(lastObservedStepStatus, stepStatus.Phase)
	return []client.Object{work}, stepStatus, nil
}

func newManifestsWork(resourceOrPromiseSteps ResourceOrPromiseSteps, step platformv1.Step, obj *unstructured.Unstructured) (*platformv1alpha1.Work, error) {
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

	promise := resourceOrPromiseSteps.Promise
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
		ObjectMeta: metav1.ObjectMeta{Name: manifestsWorkName(obj.GetName(), step.ID)},
		Spec: platformv1alpha1.WorkSpec{
			PromiseName:    promise.GetName(),
			WorkloadGroups: []platformv1alpha1.WorkloadGroup{group},
		},
	}
	if resourceOrPromiseSteps.WorkflowType == platformv1alpha1.WorkflowTypePromise {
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
// than adding a second Work that writes the same objects to a Destination.
func manifestsWorkName(objName, stepID string) string {
	name := objName + "-" + stepID
	if len(name) <= maxNameLength {
		return name
	}
	suffix := hash.ComputeHash(name)[:hashLength]
	return strings.TrimRight(name[:maxNameLength-hashLength-1], "-.") + "-" + suffix
}

// A step with no needs keeps the hash of its Work's spec alone.
func manifestsStepHash(spec platformv1alpha1.WorkSpec, hashesOfNeededSteps map[string]string) (string, error) {
	workHash, err := specHash(spec)
	if err != nil {
		return "", err
	}
	if len(hashesOfNeededSteps) == 0 {
		return workHash, nil
	}
	data, err := json.Marshal(map[string]any{"work": workHash, "hashesOfNeededSteps": hashesOfNeededSteps})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:hashLength], nil
}

func specHash(spec platformv1alpha1.WorkSpec) (string, error) {
	data, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:hashLength], nil
}
