package apply

import (
	"context"
	"reflect"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Status sets Kratix's status fields with set and writes obj's status back with the
// resourceVersion it was read at, so the write fails rather than overwrite fields another
// writer set since. On that conflict it reads the object again and retries. It reports
// whether it wrote.
func Status[T client.Object](ctx context.Context, c client.Client, obj T, set func(T) (bool, error)) (bool, error) {
	current := obj
	written := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		changed, err := set(current)
		if err != nil || !changed {
			return err
		}
		err = c.Status().Update(ctx, current)
		if k8serrors.IsConflict(err) {
			latest := emptyLike(obj)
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

// emptyLike reads into a fresh object because decoding into a used one keeps fields the
// server no longer has. The kind is copied so an unstructured object can be read.
func emptyLike[T client.Object](obj T) T {
	empty := reflect.New(reflect.TypeOf(obj).Elem()).Interface().(T)
	empty.GetObjectKind().SetGroupVersionKind(obj.GetObjectKind().GroupVersionKind())
	return empty
}
