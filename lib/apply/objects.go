package apply

import (
	"context"
	"fmt"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

// Objects creates each object that doesn't exist yet, in order. An object that
// already exists is left as it is. Returns the first error that isn't AlreadyExists.
func Objects(ctx context.Context, c client.Client, objects []client.Object) error {
	for _, obj := range objects {
		if err := c.Create(ctx, obj); err != nil && !k8serrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating %s %s/%s: %w", kind(c, obj), obj.GetNamespace(), obj.GetName(), err)
		}
	}
	return nil
}

// Create clears TypeMeta on typed objects, so the kind comes from the scheme.
func kind(c client.Client, obj client.Object) string {
	gvk, err := apiutil.GVKForObject(obj, c.Scheme())
	if err != nil {
		return fmt.Sprintf("%T", obj)
	}
	return gvk.Kind
}
