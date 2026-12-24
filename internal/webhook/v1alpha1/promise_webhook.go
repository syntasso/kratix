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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/google/uuid"
	"github.com/syntasso/kratix/api/conversion"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/steps"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var (
	promiselog   = logf.Log.WithName("promise-webhook")
	k8sClientSet clientset.Interface
	k8sClient    client.Client
)

func SetupPromiseWebhookWithManager(mgr ctrl.Manager, cs *clientset.Clientset, c client.Client) error {
	k8sClient = c
	k8sClientSet = cs
	return ctrl.NewWebhookManagedBy(mgr, &platformv1alpha1.Promise{}).
		WithValidator(&PromiseCustomValidator{}).
		WithDefaulter(&PromiseCustomDefaulter{}).
		WithConverter(conversion.NewPromiseConverter()).
		Complete()
}

// Don't delete- breaking change
// +kubebuilder:webhook:path=/mutate-platform-kratix-io-v1alpha1-promise,mutating=true,failurePolicy=fail,sideEffects=None,groups=platform.kratix.io,resources=promises,verbs=create;update,versions=v1alpha1,name=mpromise.kb.io,admissionReviewVersions=v1

type PromiseCustomDefaulter struct{}

var _ admission.Defaulter[*platformv1alpha1.Promise] = &PromiseCustomDefaulter{}

func (p PromiseCustomDefaulter) Default(ctx context.Context, obj *platformv1alpha1.Promise) error {
	promiselog.Info("default")
	return nil
}

// +kubebuilder:webhook:path=/validate-platform-kratix-io-v1alpha1-promise,mutating=false,failurePolicy=fail,sideEffects=None,groups=platform.kratix.io,resources=promises,verbs=create;update,versions=v1alpha1,name=vpromise.kb.io,admissionReviewVersions=v1

type PromiseCustomValidator struct{}

var _ admission.Validator[*platformv1alpha1.Promise] = &PromiseCustomValidator{}

func (v PromiseCustomValidator) ValidateCreate(ctx context.Context, promise *platformv1alpha1.Promise) (warnings admission.Warnings, err error) {
	promiselog.Info("validating promise create", "name", promise.Name)

	if err := validateReconciliationIntervalAnnotation(promise.GetAnnotations()); err != nil {
		return nil, err
	}

	warnings, err = validatePromise(promise, nil, true)
	if err != nil {
		return nil, err
	}

	if err := validateV1Expressions(promise); err != nil {
		return nil, err
	}

	return warnings, nil
}

// ValidateUpdate validates the reconciliation-interval annotation only when its value changes,
// grandfathering an existing out-of-policy value instead of rejecting every future update to a
// Promise that carried one before this check existed - including the Kratix controllers' own
// status writes, which would otherwise wedge the Promise's reconciliation permanently.
func (v PromiseCustomValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *platformv1alpha1.Promise) (warnings admission.Warnings, err error) {
	promise := newObj
	oldPromise := oldObj

	oldValue := oldPromise.GetAnnotations()[platformv1alpha1.ReconciliationIntervalAnnotation]
	newValue := promise.GetAnnotations()[platformv1alpha1.ReconciliationIntervalAnnotation]
	if oldValue != newValue {
		if err := validateReconciliationIntervalAnnotation(promise.GetAnnotations()); err != nil {
			return nil, err
		}
	}

	// The CRD ownership check runs on update only when the old Promise declared no API, the one
	// way an update can claim a new CRD. Otherwise a duplicate Promise created before the check
	// existed would have its own updates (including finalizer removal on delete) rejected.
	_, _, oldAPIErr := oldPromise.GetAPI()
	claimsNewCRD := errors.Is(oldAPIErr, platformv1alpha1.ErrNoAPI)
	warnings, err = validatePromise(promise, oldPromise, claimsNewCRD)
	if err != nil {
		return nil, err
	}

	if err = validateCRDChanges(promise, oldPromise); err != nil {
		return nil, err
	}

	// Controllers also update stored Promises, for example to remove finalizers on delete, which a bad
	// expression must not block.
	if v1SpecChanged(oldPromise, promise) {
		if err := validateV1Expressions(promise); err != nil {
			return nil, err
		}
	}

	return warnings, nil
}

func (v PromiseCustomValidator) ValidateDelete(ctx context.Context, obj *platformv1alpha1.Promise) (warnings admission.Warnings, err error) {
	return nil, nil
}

// validatePromise runs the checks shared by ValidateCreate and ValidateUpdate. The
// reconciliation-interval annotation is not among them: it is validated unconditionally by
// ValidateCreate and conditionally by ValidateUpdate, since only the latter needs to grandfather
// an existing out-of-policy value. oldPromise is nil on create.
func validatePromise(p, oldPromise *platformv1alpha1.Promise, checkCRDOwner bool) ([]string, error) {
	if err := validateAnnotationsSize(p); err != nil {
		return nil, err
	}

	if err := validateV1WrittenPromise(p, oldPromise); err != nil {
		return nil, err
	}

	if err := validateCRD(p, checkCRDOwner); err != nil {
		return nil, err
	}

	if err := validatePipelines(p); err != nil {
		return nil, err
	}

	if err := validateReconciliationInterval(p); err != nil {
		return nil, err
	}

	return validateRequiredPromisesAreAvailable(p), nil
}

// validateAnnotationsSize applies the API server's limit to the Promise as stored. A Promise
// written as v1 is stored with a copy of its v1 spec in an annotation, which the API server
// never sees on the v1 request.
func validateAnnotationsSize(p *platformv1alpha1.Promise) error {
	size := 0
	for key, value := range p.GetAnnotations() {
		size += len(key) + len(value)
	}
	if size <= apivalidation.TotalAnnotationSizeLimitB {
		return nil
	}
	return fmt.Errorf("metadata.annotations: Too long: the annotations are %d bytes, more than the %d allowed "+
		"(a Promise written as platform.kratix.io/v1 keeps a compressed copy of its spec in the %s annotation)",
		size, apivalidation.TotalAnnotationSizeLimitB, platformv1alpha1.V1SpecAnnotation)
}

// validateV1WrittenPromise keeps a Promise written as v1 editable only as v1: reads return the v1
// spec from the annotation, so a change made to the v1alpha1 fields alone would be lost.
//
// A stored Promise is left alone while neither has changed. Another version of Kratix may have worked out its
// v1alpha1 fields differently, and that must not stop the controllers from updating or deleting it.
func validateV1WrittenPromise(p, oldPromise *platformv1alpha1.Promise) error {
	if _, ok := p.GetAnnotations()[platformv1alpha1.V1SpecAnnotation]; !ok {
		return nil
	}

	v1Spec, err := conversion.V1SpecFromAnnotation(p)
	if err != nil {
		return err
	}
	if err := platformv1.ValidateSteps(v1Spec.Promise.Steps); err != nil {
		return fmt.Errorf("spec.promise.steps: %w", err)
	}
	if err := platformv1.ValidateSteps(v1Spec.Resource.Steps); err != nil {
		return fmt.Errorf("spec.resource.steps: %w", err)
	}
	expectedSpec, err := conversion.V1alpha1SpecFromV1(v1Spec)
	if err != nil {
		return fmt.Errorf("converting the spec in the %s annotation: %w", platformv1alpha1.V1SpecAnnotation, err)
	}
	same, err := sameJSON(expectedSpec, p.Spec)
	if err != nil {
		return err
	}
	if !same && !specUnchanged(oldPromise, p) {
		return errors.New("this Promise is written as platform.kratix.io/v1; edit it as v1")
	}

	return refuseRBACPermissions(p)
}

func specUnchanged(oldPromise, promise *platformv1alpha1.Promise) bool {
	if oldPromise == nil || v1SpecChanged(oldPromise, promise) {
		return false
	}
	same, err := sameJSON(oldPromise.Spec, promise.Spec)
	return err == nil && same
}

// v1SpecChanged compares the specs rather than the annotations, as another version of Kratix may compress the
// same spec differently.
func v1SpecChanged(oldPromise, promise *platformv1alpha1.Promise) bool {
	oldSpec, oldErr := conversion.V1SpecFromAnnotation(oldPromise)
	newSpec, newErr := conversion.V1SpecFromAnnotation(promise)
	if oldErr != nil || newErr != nil {
		return true
	}
	same, err := sameJSON(oldSpec, newSpec)
	return err != nil || !same
}

// validateV1Expressions checks the expressions in manifests. Without an API there are no requests, so nothing
// evaluates the ones for requests.
func validateV1Expressions(p *platformv1alpha1.Promise) error {
	if _, ok := p.GetAnnotations()[platformv1alpha1.V1SpecAnnotation]; !ok {
		return nil
	}
	v1Spec, err := conversion.V1SpecFromAnnotation(p)
	if err != nil {
		return err
	}
	if err := steps.CheckManifests(p, platformv1alpha1.WorkflowTypePromise, v1Spec.Promise.Steps); err != nil {
		return fmt.Errorf("spec.promise.steps: %w", err)
	}
	if p.DoesNotContainAPI() {
		return nil
	}
	if err := steps.CheckManifests(p, platformv1alpha1.WorkflowTypeResource, v1Spec.Resource.Steps); err != nil {
		return fmt.Errorf("spec.resource.steps: %w", err)
	}
	return nil
}

// refuseRBACPermissions reads the v1alpha1 pipelines, which match the v1 steps once the spec
// check has passed: each pipeline's name is its step's id.
func refuseRBACPermissions(p *platformv1alpha1.Promise) error {
	pipelinesMap, err := platformv1alpha1.NewPipelinesMap(p, promiselog)
	if err != nil {
		return err
	}
	for _, workflowType := range []platformv1alpha1.Type{platformv1alpha1.WorkflowTypePromise, platformv1alpha1.WorkflowTypeResource} {
		for _, workflowAction := range []platformv1alpha1.Action{platformv1alpha1.WorkflowActionConfigure, platformv1alpha1.WorkflowActionDelete} {
			for _, pipeline := range pipelinesMap[workflowType][workflowAction] {
				if len(pipeline.Spec.RBAC.Permissions) > 0 {
					return fmt.Errorf("step %q in spec.%s.steps sets pipeline.%s.rbac.permissions, which a platform.kratix.io/v1 Promise cannot use; "+
						"use rbac.serviceAccount with a ServiceAccount whose RBAC you manage",
						pipeline.GetName(), workflowType, workflowAction)
				}
			}
		}
	}
	return nil
}

// sameJSON compares by JSON value, so that formatting differences in raw fields such as the
// API do not count as changes.
func sameJSON(a, b any) (bool, error) {
	jsonA, err := jsonValue(a)
	if err != nil {
		return false, err
	}
	jsonB, err := jsonValue(b)
	if err != nil {
		return false, err
	}
	return reflect.DeepEqual(jsonA, jsonB), nil
}

func jsonValue(in any) (any, error) {
	encoded, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	var out any
	err = json.Unmarshal(encoded, &out)
	return out, err
}

func validateReconciliationInterval(p *platformv1alpha1.Promise) error {
	interval := p.Spec.Workflows.Config.ReconciliationInterval
	if interval == nil {
		return nil
	}
	if interval.Duration < platformv1alpha1.MinReconciliationInterval {
		return fmt.Errorf("spec.workflows.config.reconciliationInterval: Invalid value: %q: must be at least %s",
			interval.Duration, platformv1alpha1.MinReconciliationInterval)
	}
	return nil
}

func validatePipelines(p *platformv1alpha1.Promise) error {
	promisePipelines, err := platformv1alpha1.NewPipelinesMap(p, promiselog)
	if err != nil {
		return err
	}
	unstructuredResourceRequest := exampleResourceRequest(p)
	dryRunResourceRequest := exampleDryRunResourceRequest(p)

	for workflowType, actionToPipelineMap := range promisePipelines {
		for workflowAction, pipelines := range actionToPipelineMap {
			pipelineNamesMap := map[string]bool{}
			for _, pipeline := range pipelines {
				if err = validatePipelineLabels(pipeline, string(workflowType), string(workflowAction)); err != nil {
					return err
				}

				if err = validateJobTTLSecondsAfterFinished(pipeline, string(workflowType), string(workflowAction)); err != nil {
					return err
				}

				_, ok := pipelineNamesMap[pipeline.GetName()]
				if ok {
					return fmt.Errorf("duplicate pipeline name %q in workflow %q action %q", pipeline.GetName(), workflowType, workflowAction)
				}
				pipelineNamesMap[pipeline.GetName()] = true

				var factory *platformv1alpha1.PipelineFactory

				switch workflowType {
				case platformv1alpha1.WorkflowTypeResource:
					factory = pipeline.ForResource(p, p.GetLabels()[platformv1alpha1.PromiseVersionLabel], workflowAction, unstructuredResourceRequest, false)
				case platformv1alpha1.WorkflowTypePromise:
					factory = pipeline.ForPromise(p, workflowAction)
				}

				if len(factory.ID) > 60 {
					return fmt.Errorf("%s.%s pipeline with name %q is too long. The name is used when generating resources "+
						"for the pipeline,including the ServiceAccount which follows the format of \"%s-%s-%s-%s\", which cannot be longer than 60 characters in total",
						workflowType, workflowAction, pipeline.GetName(), p.GetName(), workflowType, workflowAction, pipeline.GetName())
				}

				if err = dryRunCreateJob(factory, "Job"); err != nil {
					return err
				}

				if workflowType == platformv1alpha1.WorkflowTypeResource && dryRunResourceRequest != nil {
					dryRunFactory := pipeline.ForResource(p, p.GetLabels()[platformv1alpha1.PromiseVersionLabel], workflowAction, dryRunResourceRequest, true)
					if err = dryRunCreateJob(dryRunFactory, "dry-run Job"); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func dryRunCreateJob(factory *platformv1alpha1.PipelineFactory, jobDescription string) error {
	jobResources, err := factory.Resources(nil)
	if err != nil {
		return fmt.Errorf("failed to generate pipeline resources %w", err)
	}

	err = k8sClient.Create(context.TODO(), jobResources.Job, &client.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	if err != nil {
		return fmt.Errorf(
			"\n%s.%s pipeline with name %s failed to generate %s definition: \n%s",
			factory.WorkflowType, factory.WorkflowAction, factory.Pipeline.GetName(), jobDescription, err.Error(),
		)
	}
	return nil
}

// exampleDryRunResourceRequest returns an example dry-run request, or nil when the Promise sets no
// dry-run pipeline namespace. Dry runs then run in each request's own namespace, which is not known here.
func exampleDryRunResourceRequest(p *platformv1alpha1.Promise) *unstructured.Unstructured {
	if !p.ResourceWorkflowNamespaceSetFor(true) {
		return nil
	}
	request := exampleResourceRequest(p)
	request.SetLabels(map[string]string{platformv1alpha1.DryRunLabel: "true"})
	return request
}

// exampleResourceRequest returns an unstructured resource request with name, namespace, gvk, and a fake UID.
// This is necessary to build a valid pipeline factory that can be used to do dry run for validation.
func exampleResourceRequest(p *platformv1alpha1.Promise) *unstructured.Unstructured {
	unstructuredResourceRequest := unstructured.Unstructured{
		Object: map[string]interface{}{
			"metadata": map[string]interface{}{
				"name":      "webhook-dry-run",
				"namespace": "kratix-platform-system",
				"uid":       uuid.New().String(),
			},
		},
	}
	unstructuredResourceRequest.SetGroupVersionKind(p.GroupVersionKind())
	return &unstructuredResourceRequest
}

func validateCRD(p *platformv1alpha1.Promise, checkOwner bool) error {
	_, newCrd, err := p.GetAPI()
	if err != nil {
		if errors.Is(err, platformv1alpha1.ErrNoAPI) {
			return nil
		}
		return err
	}
	_, err = k8sClientSet.ApiextensionsV1().CustomResourceDefinitions().Create(context.TODO(), newCrd, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			existingCrd, err := k8sClientSet.ApiextensionsV1().CustomResourceDefinitions().Get(context.TODO(), newCrd.Name, metav1.GetOptions{})
			if err != nil {
				return err
			}

			if owner := existingCrd.Labels[platformv1alpha1.PromiseNameLabel]; checkOwner && owner != "" && owner != p.GetName() {
				return fmt.Errorf("CRD %s is already provided by Promise %q", newCrd.Name, owner)
			}

			existingCrd.Spec = newCrd.Spec
			_, err = k8sClientSet.ApiextensionsV1().CustomResourceDefinitions().Update(context.TODO(), existingCrd, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
			if err != nil {
				return fmt.Errorf("invalid CRD changes: %w", err)
			}
			return nil
		}
		return fmt.Errorf("invalid CRD: %w", err)
	}

	if newCrd.Spec.Scope != apiextensionsv1.NamespaceScoped {
		return fmt.Errorf("promise api needs to be namespace scoped; spec.api.spec.scope cannot be: %s", newCrd.Spec.Scope)
	}
	return nil
}

func validateRequiredPromisesAreAvailable(p *platformv1alpha1.Promise) admission.Warnings {
	warnings := []string{}
	for _, requirement := range p.Spec.RequiredPromises {
		promiselog.Info("validating requirement", "name", p.Name, "requirement", requirement.Name, "version", requirement.Version)
		promise := &platformv1alpha1.Promise{}
		err := k8sClient.Get(context.TODO(), client.ObjectKey{
			Namespace: p.Namespace,
			Name:      requirement.Name,
		}, promise)
		if err != nil {
			if apierrors.IsNotFound(err) {
				warnings = append(warnings, fmt.Sprintf("Required Promise %q at version %q not installed", requirement.Name, requirement.Version))
				continue
			}
			promiselog.Error(err, "failed to get requirement", "requirement", requirement.Name, "version", requirement.Version)
			continue
		}
		// Requirements are satisfied by the PromiseRevisions a Promise has left behind, not
		// by the version it happens to be running, so a Promise upgraded past the required
		// version still satisfies it.
		satisfied, err := requiredRevisionExists(requirement, promise)
		if err != nil {
			promiselog.Error(err, "failed to look up revisions for requirement",
				"requirement", requirement.Name, "version", requirement.Version)
			continue
		}
		if !satisfied {
			warnings = append(warnings, fmt.Sprintf(
				"Required Promise %q installed, but no revision found at version %q",
				requirement.Name, requirement.Version))
		}
	}

	if len(warnings) != 0 {
		warnings = append(warnings, "Promise will not be available until the above issue(s) is resolved")
	}
	return warnings
}

// requiredRevisionExists reports whether the required Promise has a PromiseRevision
// satisfying the requirement. Mirrors the controller's rule so an admission warning cannot
// contradict the status the controller will write moments later.
func requiredRevisionExists(requirement platformv1alpha1.RequiredPromise, required *platformv1alpha1.Promise) (bool, error) {
	// No version pinned means any version will do, and the caller has already established
	// the Promise is installed.
	if requirement.Version == "" {
		return true, nil
	}

	revisions := &platformv1alpha1.PromiseRevisionList{}
	if err := k8sClient.List(context.TODO(), revisions,
		client.MatchingLabels(required.GenerateSharedLabels())); err != nil {
		return false, err
	}

	for _, revision := range revisions.Items {
		if revision.Spec.Version == requirement.Version {
			return true, nil
		}
	}
	return false, nil
}

func validateCRDChanges(p, oldPromise *platformv1alpha1.Promise) error {
	_, oldCrd, errOldCrd := oldPromise.GetAPI()
	_, newCrd, errNewCrd := p.GetAPI()
	if errors.Is(errOldCrd, platformv1alpha1.ErrNoAPI) {
		return nil
	}
	if errors.Is(errNewCrd, platformv1alpha1.ErrNoAPI) {
		return errors.New("cannot remove API from existing promise")
	}

	errors := []string{}
	if oldCrd.Name != newCrd.Name {
		errors = append(errors, fmt.Sprintf("* spec.api.metadata.name: Invalid value: %q: field is immutable", newCrd.Name))
	}

	if oldCrd.Kind != newCrd.Kind {
		errors = append(errors, fmt.Sprintf("* spec.api.kind: Invalid value: %q: field is immutable", newCrd.Kind))
	}

	if oldCrd.APIVersion != newCrd.APIVersion {
		errors = append(errors, fmt.Sprintf("* spec.api.apiVersion: Invalid value: %q: field is immutable", newCrd.APIVersion))
	}

	if !reflect.DeepEqual(oldCrd.Spec.Names, newCrd.Spec.Names) {
		newNames := fmt.Sprintf(
			`{"plural": %q, "singular": %q, "kind": %q}`,
			newCrd.Spec.Names.Plural,
			newCrd.Spec.Names.Singular,
			newCrd.Spec.Names.Kind,
		)
		errors = append(errors, fmt.Sprintf("* spec.api.spec.names: Invalid value: %s: field is immutable", newNames))
	}

	if len(errors) > 0 {
		return fmt.Errorf("promises.platform.kratix.io %q was not valid:\n%s", p.Name, strings.Join(errors, "\n"))
	}
	return nil
}

// validateJobTTLSecondsAfterFinished rejects a pipeline TTL below the minimum, so a finished
// pipeline Job is not deleted before Kratix has had a chance to read it.
func validateJobTTLSecondsAfterFinished(pipeline platformv1alpha1.Pipeline, workflowType, workflowAction string) error {
	ttlSecondsAfterFinished := pipeline.Spec.JobOptions.TTLSecondsAfterFinished
	if ttlSecondsAfterFinished == nil {
		return nil
	}
	if *ttlSecondsAfterFinished >= platformv1alpha1.MinimumJobTTLSecondsAfterFinished {
		return nil
	}
	return fmt.Errorf("spec.jobOptions.ttlSecondsAfterFinished: Invalid value: %d: must be at least %d, in pipeline %q in workflow %q action %q",
		*ttlSecondsAfterFinished, platformv1alpha1.MinimumJobTTLSecondsAfterFinished,
		pipeline.GetName(), workflowType, workflowAction)
}

func validatePipelineLabels(pipeline platformv1alpha1.Pipeline, workflowType, workflowAction string) error {
	for key, value := range pipeline.GetLabels() {
		errors := validation.IsValidLabelValue(value)
		if len(errors) > 0 {
			return fmt.Errorf("invalid label value %q for key %q in workflow %q action %q: %s", value, key, workflowType, workflowAction, strings.Join(errors, ","))
		}
		errors = validation.IsQualifiedName(key)
		if len(errors) > 0 {
			return fmt.Errorf("invalid label key %q in workflow %q action %q: %s", key, workflowType, workflowAction, strings.Join(errors, ","))
		}
	}
	return nil
}
