// Package contextfailure distinguishes interrupted reads from independent failures.
package contextfailure

import "context"

// InterruptionOnly reports whether every cause is cancellation or a deadline.
// Never infer this from ctx.Err: an operation may observe real evidence drift
// at the same time its context ends. Joined independent failures must survive.
func InterruptionOnly(err error) bool {
	if err == nil {
		return false
	}
	if err == context.Canceled || err == context.DeadlineExceeded {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		found := false
		for _, cause := range joined.Unwrap() {
			if cause != nil {
				found = true
				if !InterruptionOnly(cause) {
					return false
				}
			}
		}
		return found
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return InterruptionOnly(wrapped.Unwrap())
	}
	return false
}
