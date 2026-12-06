package workflows

import (
	"context"
	"fmt"
)

const closeDirectNativeHandlesV1 = "close-direct-needs-v1"

// A fence closes only the original physical dependency subtree. It persists
// across owner changes; it never asserts that an invocation has been cleaned.
func checkNativeHandleJobAdmission(ctx context.Context, q managedWorkerHoldQuery, run, job string) error {
	var count int
	if err := q.QueryRowContext(ctx, "SELECT count(*) FROM native_handle_jobs WHERE run_id=? AND job_id=?", run, job).Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		return fmt.Errorf("native assessment subtree is permanently closed")
	}
	return nil
}

func checkNativeHandleWorkerAdmission(ctx context.Context, q managedWorkerHoldQuery, worker string) error {
	var count int
	if err := q.QueryRowContext(ctx, "SELECT count(*) FROM native_handle_workers WHERE worker_id=?", worker).Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		return fmt.Errorf("native assessment handle is permanently closed")
	}
	return nil
}
