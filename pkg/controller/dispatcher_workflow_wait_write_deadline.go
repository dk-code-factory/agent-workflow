package controller

import (
	"context"
	"fmt"
	"net/http"
)

// A typed workflow wait already carries a validated original caller end. The
// server's ordinary 30-second write deadline must not discard a fresh changed
// result that completes inside that same end. No execution or response-tail
// allowance is added, and every other route keeps the ordinary server policy.
func bindWorkflowWaitWriteDeadline(w http.ResponseWriter, ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	end, ok := ctx.Deadline()
	if !ok {
		return fmt.Errorf("workflow wait requires original caller deadline")
	}
	if err := http.NewResponseController(w).SetWriteDeadline(end); err != nil {
		return fmt.Errorf("workflow wait response deadline: %w", err)
	}
	return ctx.Err()
}
