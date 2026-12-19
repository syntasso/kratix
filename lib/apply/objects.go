package apply

import (
	"context"
	"fmt"
	"maps"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
)

// Objects creates each object that doesn't exist yet, in order. An object that
// already exists is left as it is, except a ConfigMap, whose data is updated,
// and a Work, whose spec and labels are updated.
// Returns the first error that isn't AlreadyExists.
func Objects(ctx context.Context, c client.Client, objects []client.Object) error {
	for _, obj := range objects {
		err := c.Create(ctx, obj)
		if err == nil {
			continue
		}
		if !k8serrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating %s %s/%s: %w", kind(c, obj), obj.GetNamespace(), obj.GetName(), err)
		}
		var updateErr error
		switch desired := obj.(type) {
		case *corev1.ConfigMap:
			updateErr = updateConfigMapData(ctx, c, desired)
		case *platformv1alpha1.Work:
			updateErr = updateWork(ctx, c, desired)
		default:
			continue
		}
		if updateErr != nil {
			return fmt.Errorf("updating %s %s/%s: %w", kind(c, obj), obj.GetNamespace(), obj.GetName(), updateErr)
		}
	}
	return nil
}

func updateConfigMapData(ctx context.Context, c client.Client, desired *corev1.ConfigMap) error {
	existing := &corev1.ConfigMap{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(desired), existing); err != nil {
		return err
	}
	if maps.Equal(existing.Data, desired.Data) {
		return nil
	}
	existing.Data = desired.Data
	return c.Update(ctx, existing)
}

// A Work keeps a fixed name across runs, so it must follow changes to its manifests.
// Labels set by others are kept; desired labels win.
func updateWork(ctx context.Context, c client.Client, desired *platformv1alpha1.Work) error {
	existing := &platformv1alpha1.Work{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(desired), existing); err != nil {
		return err
	}
	labels := maps.Clone(existing.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	maps.Copy(labels, desired.Labels)
	if equality.Semantic.DeepEqual(existing.Spec, desired.Spec) && maps.Equal(existing.Labels, labels) {
		return nil
	}
	existing.Spec = desired.Spec
	existing.Labels = labels
	return c.Update(ctx, existing)
}

// Create clears TypeMeta on typed objects, so the kind comes from the scheme.
func kind(c client.Client, obj client.Object) string {
	gvk, err := apiutil.GVKForObject(obj, c.Scheme())
	if err != nil {
		return fmt.Sprintf("%T", obj)
	}
	return gvk.Kind
}
