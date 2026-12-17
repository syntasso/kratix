package apply

import (
	"context"
	"fmt"
	"maps"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

// Objects creates each object that doesn't exist yet, in order. An object that
// already exists is left as it is, except a ConfigMap, whose data is updated.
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
		configMap, isConfigMap := obj.(*corev1.ConfigMap)
		if !isConfigMap {
			continue
		}
		if err := updateConfigMapData(ctx, c, configMap); err != nil {
			return fmt.Errorf("updating ConfigMap %s/%s: %w", configMap.GetNamespace(), configMap.GetName(), err)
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

// Create clears TypeMeta on typed objects, so the kind comes from the scheme.
func kind(c client.Client, obj client.Object) string {
	gvk, err := apiutil.GVKForObject(obj, c.Scheme())
	if err != nil {
		return fmt.Sprintf("%T", obj)
	}
	return gvk.Kind
}
