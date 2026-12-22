package lib

import (
	"context"
	"fmt"
	"os"

	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/resourceutil"
	"github.com/syntasso/kratix/work-creator/lib/helpers"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

type Reader struct {
	Out *os.File
}

func (r *Reader) Run(ctx context.Context) error {
	params := helpers.GetParametersFromEnv()

	client, err := helpers.GetK8sClient()
	if err != nil {
		return fmt.Errorf("failed to create Kubernetes client: %w", err)
	}

	if err := r.writeObjectToFile(ctx, client, params); err != nil {
		return err
	}

	return nil
}

func (r *Reader) writeObjectToFile(ctx context.Context, client dynamic.Interface, params *helpers.Parameters) error {
	objectClient := client.Resource(helpers.ObjectGVR(params)).Namespace(params.ObjectNamespace)

	obj, err := objectClient.Get(ctx, params.ObjectName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get object: %w", err)
	}

	if os.Getenv(v1alpha1.KratixDryRunEnvVar) == "true" {
		obj = r.resolveObject(ctx, client, params, obj)
	}

	objectFilePath := params.GetObjectPath()
	if err := helpers.WriteToYaml(obj, objectFilePath); err != nil {
		return fmt.Errorf("failed to write object to file: %w", err)
	}

	fmt.Fprintln(r.Out, "Object file written to:", objectFilePath, "head of file:")
	if err := helpers.PrintFileHead(r.Out, objectFilePath, 500); err != nil {
		return fmt.Errorf("failed to print file head: %w", err)
	}

	return nil
}

// resolveObject selects the dry-run request identity and overlays the proposed request.
func (r *Reader) resolveObject(ctx context.Context, client dynamic.Interface, params *helpers.Parameters, ephemeral *unstructured.Unstructured) *unstructured.Unstructured {
	annotations := ephemeral.GetAnnotations()
	realName := annotations[v1alpha1.DryRunResourceNameAnnotation]
	if realName == "" {
		return ephemeral
	}

	realNamespace := annotations[v1alpha1.DryRunResourceNamespaceAnnotation]
	realObj, err := client.Resource(helpers.ObjectGVR(params)).Namespace(realNamespace).Get(ctx, realName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			fmt.Fprintf(r.Out, "dry-run: real resource %s/%s not found; using intended name with proposed spec\n", realNamespace, realName)
			ephemeral.SetName(realName)
			if realNamespace != "" {
				ephemeral.SetNamespace(realNamespace)
			}
			return ephemeral
		}
		// Unexpected error: log and fall back rather than failing the pipeline.
		fmt.Fprintf(r.Out, "dry-run: failed to fetch real resource %s/%s: %v; using ephemeral RR\n", realNamespace, realName, err)
		return ephemeral
	}

	realObj.SetLabels(resourceutil.MergeDryRunLabels(realObj.GetLabels(), ephemeral.GetLabels()))
	realObj.SetAnnotations(resourceutil.MergeDryRunAnnotations(realObj.GetAnnotations(), annotations))
	realObj.Object["spec"] = ephemeral.Object["spec"]
	fmt.Fprintf(r.Out, "dry-run: using real resource %s/%s metadata with proposed spec\n", realNamespace, realName)
	return realObj
}
