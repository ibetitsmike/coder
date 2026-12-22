package chatd

import "context"

// setFence records the first fence error of a literal call's claim, so the
// step commits nothing after it.
func (st *forkCLIScriptStep) setFence(err error) {
	st.fence.set(err)
}

// forkCLIStepFenceError is the error that ends the step after a call of the
// step lost its fenced claim, or nil. executeLocalTools returns it before
// it commits anything.
func forkCLIStepFenceError(ctx context.Context) error {
	st, ok := ctx.Value(forkCLIScriptStepKey{}).(*forkCLIScriptStep)
	if !ok {
		return nil
	}
	if err := st.fence.Err(); err != nil {
		return normalizeTaskTransitionError(err, "claim literal call")
	}
	return nil
}
