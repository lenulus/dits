package workops

import "context"

type lockedKey struct{}

// locked runs f while no other agent can change the project. Within f, further
// calls with the context it is given do not lock again.
func locked[T any](w *WorkOps, ctx context.Context, f func(context.Context) (T, error)) (T, error) {
	if ctx.Value(lockedKey{}) != nil {
		return f(ctx)
	}
	unlock, err := w.Proj.Lock(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	defer unlock()
	return f(context.WithValue(ctx, lockedKey{}, true))
}
