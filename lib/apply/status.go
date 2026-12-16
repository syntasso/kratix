package apply

import (
	"context"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Status sets Kratix's status fields with set and writes obj's status back with the
// resourceVersion it was read at, so the write fails rather than overwrite fields another
// writer set since. On that conflict it reads the object again and retries. It reports
// whether it wrote.
func Status(ctx context.Context, c client.Client, obj *unstructured.Unstructured,
	set func(*unstructured.Unstructured) (bool, error),
) (bool, error) {
	current := obj
	written := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		changed, err := set(current)
		if err != nil || !changed {
			return err
		}
		err = c.Status().Update(ctx, current)
		if k8serrors.IsConflict(err) {
			latest := &unstructured.Unstructured{}
			latest.SetGroupVersionKind(obj.GroupVersionKind())
			if getErr := c.Get(ctx, client.ObjectKeyFromObject(obj), latest); getErr != nil {
				return getErr
			}
			current = latest
			return err
		}
		written = err == nil
		return err
	})
	return written, err
}
