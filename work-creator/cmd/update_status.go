package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/resourceutil"
	"github.com/syntasso/kratix/work-creator/lib"
	"github.com/syntasso/kratix/work-creator/lib/helpers"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/yaml"
)

func updateStatusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "update-status",
		Short: "Update status of Kubernetes resources",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			return runUpdateStatus(ctx)
		},
	}

	return cmd
}

func runUpdateStatus(ctx context.Context) error {
	workspaceDir := filepath.Join("/work-creator-files", "metadata")

	params := helpers.GetParametersFromEnv()

	client, err := helpers.GetK8sClient()
	if err != nil {
		return fmt.Errorf("failed to create Kubernetes client: %w", err)
	}

	objectClient := client.Resource(helpers.ObjectGVR(params)).Namespace(params.ObjectNamespace)

	err = updateStatus(ctx, workspaceDir, params, objectClient)
	if err != nil {
		return err
	}

	return nil
}

func updateStatus(ctx context.Context, baseDir string, params *helpers.Parameters, objectClient dynamic.ResourceInterface) error {
	// Re-read and merge on every attempt so concurrent controller status writes survive.
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		return updateStatusOnce(ctx, baseDir, params, objectClient)
	})
}

func updateStatusOnce(ctx context.Context, baseDir string, params *helpers.Parameters, objectClient dynamic.ResourceInterface) error {
	statusFile := filepath.Join(baseDir, "status.yaml")

	existingObj, err := objectClient.Get(ctx, params.ObjectName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get existing object: %w", err)
	}

	existingStatus := map[string]any{}
	if existingObj.Object["status"] != nil {
		existingStatus = existingObj.Object["status"].(map[string]any)
	}

	// Load incoming status.yaml if exists
	incomingStatus, err := readStatusFile(statusFile)
	if err != nil {
		return fmt.Errorf("failed to load incoming status: %w", err)
	}

	if _, ok := incomingStatus["kratix"]; ok {
		return fmt.Errorf("'kratix' is a kratix managed status field that cannot be updated via workflows; " +
			"remove update to 'kratix' from the '/kratix/metadata/status.yaml' file")
	}

	if _, ok := incomingStatus["healthStatus"]; ok {
		return fmt.Errorf("'healthStatus' is a kratix managed status field that cannot be updated via workflows; " +
			"remove update to 'healthStatus' from the '/kratix/metadata/status.yaml' file")
	}

	if hasCondition(incomingStatus, string(resourceutil.HealthChecksSucceededCondition)) {
		return fmt.Errorf("'%s' is a kratix managed condition that cannot be updated via workflows; "+
			"remove it from the '/kratix/metadata/status.yaml' file", resourceutil.HealthChecksSucceededCondition)
	}

	for _, conditionType := range []string{resourceutil.ReadyCondition, resourceutil.ReconcilingCondition, resourceutil.StalledCondition} {
		if hasCondition(incomingStatus, conditionType) {
			return fmt.Errorf("'%s' is a kratix managed condition that cannot be updated via workflows; "+
				"remove it from the '/kratix/metadata/status.yaml' file", conditionType)
		}
	}

	if params.WorkflowType == v1alpha1.WorkflowTypeResource {
		if _, ok := incomingStatus["observedGeneration"]; ok {
			return fmt.Errorf("'observedGeneration' is a kratix managed status field that cannot be updated via workflows; " +
				"remove update to 'observedGeneration' from the '/kratix/metadata/status.yaml' file")
		}
	}

	if params.WorkflowType == v1alpha1.WorkflowTypePromise {
		for key := range incomingStatus {
			if v1alpha1.IsKratixOwnedPromiseStatusField(key) {
				return fmt.Errorf("'%s' is a kratix managed status field that cannot be updated via workflows; "+
					"remove update to '%s' from the '/kratix/metadata/status.yaml' file", key, key)
			}
		}
	}

	mergedStatus, err := lib.MergeStatuses(existingStatus, incomingStatus)
	if err != nil {
		return err
	}

	mergedStatus, err = recordExpectedHealth(baseDir, params, mergedStatus)
	if err != nil {
		return err
	}

	control, err := lib.ReadWorkflowControlFile(filepath.Join(baseDir, "workflow-control.yaml"))
	if err != nil {
		return err
	}

	if params.IsLastPipeline && !control.IfSuspendOrRetry() &&
		(params.WorkflowType == v1alpha1.WorkflowTypePromise || params.WorkflowType == v1alpha1.WorkflowTypeResource) {
		mergedStatus = lib.MarkAsCompleted(mergedStatus, params.WorkflowType)
	}

	existingObj, mergedStatus, err = handleWorkflowControlFile(ctx, params,
		existingObj, objectClient, mergedStatus, control)
	if err != nil {
		return err
	}

	if os.Getenv(v1alpha1.KratixDryRunEnvVar) == "true" {
		mergedStatus["message"] = "Dry run executed"
	}

	// Apply merged status to the existing object
	existingObj.Object["status"] = mergedStatus

	// Update the object's status
	if _, err = objectClient.UpdateStatus(ctx, existingObj, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("failed to update status: %w", err)
	}
	return nil
}

// recordExpectedHealth writes expectedPromiseVersion and healthDefinitions after a
// versioned resource configure run, from the count file the work-writer left.
func recordExpectedHealth(baseDir string, params *helpers.Parameters, status map[string]any) (map[string]any, error) {
	versioned := params.PromiseVersion != "" && params.PromiseVersion != v1alpha1.PlaceholderPromiseVersion
	if !versioned ||
		params.WorkflowType != v1alpha1.WorkflowTypeResource ||
		os.Getenv(v1alpha1.KratixActionEnvVar) != string(v1alpha1.WorkflowActionConfigure) ||
		os.Getenv(v1alpha1.KratixDryRunEnvVar) == "true" {
		return status, nil
	}

	count, found, err := lib.ReadHealthDefinitionCount(filepath.Join(baseDir, lib.HealthDefinitionCountFile))
	if err != nil {
		return nil, err
	}
	if !found {
		return status, nil
	}

	if count.PromiseVersion != params.PromiseVersion {
		fmt.Fprintf(os.Stdout, "Warning: %s records promiseVersion %q but %s is %q; using %q.\n",
			lib.HealthDefinitionCountFile, count.PromiseVersion,
			v1alpha1.KratixPromiseVersionEnvVar, params.PromiseVersion, params.PromiseVersion)
	}

	return lib.SetExpectedHealth(status, params.PromiseVersion, count.HealthDefinitions), nil
}

func handleWorkflowControlFile(ctx context.Context, params *helpers.Parameters,
	existingObj *unstructured.Unstructured, objectClient dynamic.ResourceInterface,
	mergedStatus map[string]any, control *lib.WorkflowControl) (*unstructured.Unstructured, map[string]any, error) {
	if params.WorkflowType != v1alpha1.WorkflowTypePromise && params.WorkflowType != v1alpha1.WorkflowTypeResource {
		return existingObj, mergedStatus, nil
	}

	var err error

	if !control.IfSuspendOrRetry() {
		mergedStatus, err = lib.ClearPipelineSuspension(mergedStatus, params.PipelineName, os.Getenv(v1alpha1.KratixActionEnvVar))
		return existingObj, mergedStatus, err
	}

	retryAfterTimestamp := ""
	if control.IsRetry() {
		fmt.Fprintf(os.Stdout, "Info: workflow-control.yaml has retryAfter: %q \n", control.RetryAfter)
		after, parseErr := control.RetryDuration()
		if parseErr != nil {
			fmt.Fprintf(os.Stdout, "Error: failed to parse retryAfter duration specified in "+
				"the workflow-control.yaml file: %q \n", control.RetryAfter)
			return nil, nil, parseErr
		}
		retryAfterTimestamp = time.Now().UTC().Add(after).Format(time.RFC3339)
	}

	fmt.Fprintln(os.Stdout, "Info: workflow-control.yaml is suspending the pipeline execution; will label the object and update its pipeline execution status.")
	existingObj, err = addWorkflowSuspendLabel(ctx, objectClient, existingObj)
	if err != nil {
		return nil, nil, err
	}

	mergedStatus, err = lib.MarkPipelineAsSuspended(mergedStatus, params.PipelineName, control.Message, retryAfterTimestamp, existingObj.GetGeneration(), os.Getenv(v1alpha1.KratixActionEnvVar))
	return existingObj, mergedStatus, err
}

func addWorkflowSuspendLabel(ctx context.Context, objectClient dynamic.ResourceInterface, existingObj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	metadata, ok := existingObj.Object["metadata"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("existing object is missing metadata")
	}

	labels, ok := metadata["labels"].(map[string]any)
	if !ok {
		labels = map[string]any{}
	}
	labels[v1alpha1.WorkflowSuspendedLabel] = "true"
	metadata["labels"] = labels
	existingObj.Object["metadata"] = metadata

	updatedObj, err := objectClient.Update(ctx, existingObj, metav1.UpdateOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to update object labels: %w", err)
	}

	fmt.Fprintf(
		os.Stdout,
		"Info: labelled the object with %q label to 'true'.\n ", v1alpha1.WorkflowSuspendedLabel)
	return updatedObj, nil
}

func readStatusFile(statusFile string) (map[string]any, error) {
	incomingStatus := map[string]any{}
	if _, err := os.Stat(statusFile); err == nil {
		incomingStatusBytes, err := os.ReadFile(statusFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read status file: %w", err)
		}
		if err := yaml.Unmarshal(incomingStatusBytes, &incomingStatus); err != nil {
			return nil, fmt.Errorf("failed to unmarshal incoming status: %w", err)
		}
	}
	return incomingStatus, nil
}

// hasCondition reports whether the incoming status carries a condition of conditionType.
func hasCondition(status map[string]any, conditionType string) bool {
	conditions, _ := status["conditions"].([]any)
	for _, condition := range conditions {
		if object, ok := condition.(map[string]any); ok && object["type"] == conditionType {
			return true
		}
	}
	return false
}
