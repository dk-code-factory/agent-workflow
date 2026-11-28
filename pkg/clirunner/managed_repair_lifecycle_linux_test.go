//go:build linux

package clirunner

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Each execute owns Serve until its goroutine exits, including on poll errors
// and deadline expiry. The join budget diagnoses overdue shutdown; only done
// releases ownership. A package/stage timeout is fail-stop, not proof of join.
func managedRepairExecute[T any](parent context.Context, executeBudget, joinBudget time.Duration, serve func(context.Context), poll func(context.Context) (T, bool, error), overdue func(error)) (saved T, err error) {
	ctx, cancel := context.WithTimeout(parent, executeBudget)
	done := make(chan struct{})
	go func() { defer close(done); serve(ctx) }()
	defer func() {
		cancel()
		err = errors.Join(err, managedFixtureJoin(done, joinBudget, overdue))
	}()
	for {
		if err := ctx.Err(); err != nil {
			return saved, err
		}
		value, complete, err := poll(ctx)
		if err != nil {
			return saved, err
		}
		if err := ctx.Err(); err != nil {
			return saved, err
		}
		if complete {
			return value, nil
		}
		select {
		case <-ctx.Done():
			return saved, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestManagedRepairExecuteFreshBudgets(t *testing.T) {
	for _, shared := range []bool{true, false} {
		t.Run(fmt.Sprint("old-shared-parent-", shared), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent := t.Context()
				if shared {
					var cancel context.CancelFunc
					parent, cancel = context.WithTimeout(parent, 45*time.Second)
					defer cancel()
				}
				start := time.Now()
				var dispatches atomic.Int32
				completed := 0
				for turn := 1; turn <= 3; turn++ {
					ready := make(chan int, 1)
					value, err := managedRepairExecute(parent, 45*time.Second, 35*time.Second, func(ctx context.Context) {
						dispatches.Add(1)
						select {
						case <-time.After(30 * time.Second):
							ready <- turn
							<-ctx.Done()
						case <-ctx.Done():
						}
					}, func(ctx context.Context) (int, bool, error) {
						select {
						case value := <-ready:
							return value, true, nil
						case <-ctx.Done():
							return 0, false, ctx.Err()
						}
					}, func(err error) { t.Error(err) })
					if err != nil {
						if !shared || turn != 2 || !errors.Is(err, context.DeadlineExceeded) {
							t.Fatalf("turn=%d error=%v", turn, err)
						}
						break // The failed execute must not dispatch the next message.
					}
					if value != turn {
						t.Fatalf("saved=%d want=%d", value, turn)
					}
					completed++
				}
				wantDispatches, wantCompleted, wantElapsed := 3, 3, 90*time.Second
				if shared {
					wantDispatches, wantCompleted, wantElapsed = 2, 1, 45*time.Second
				}
				if dispatches.Load() != int32(wantDispatches) || completed != wantCompleted || time.Since(start) != wantElapsed {
					t.Fatalf("dispatches=%d completed=%d elapsed=%s", dispatches.Load(), completed, time.Since(start))
				}
			})
		})
	}
}

func TestManagedRepairExecuteJoinsBeforeCleanup(t *testing.T) {
	for _, pollFailure := range []bool{false, true} {
		for _, joinBudget := range []time.Duration{35 * time.Second, 70 * time.Second} {
			for _, shutdown := range []time.Duration{time.Second, joinBudget + time.Second} {
				t.Run(fmt.Sprintf("poll-error-%v/join-%s/shutdown-%s", pollFailure, joinBudget, shutdown), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						pollErr := errors.New("saved message read failed")
						workerDone := make(chan struct{})
						returned := make(chan error, 1)
						var canceledAt, joinedAt, overdueAt time.Time
						var dispatches atomic.Int32
						var diagnostics atomic.Int32
						var cleaned atomic.Bool
						go func() {
							defer func() { cleaned.Store(true) }() // gateway/store/temp teardown
							_, err := managedRepairExecute(t.Context(), 45*time.Second, joinBudget, func(ctx context.Context) {
								dispatches.Add(1)
								<-ctx.Done()
								canceledAt = time.Now()
								time.Sleep(shutdown)
								joinedAt = time.Now()
								close(workerDone)
							}, func(ctx context.Context) (int, bool, error) {
								if pollFailure {
									return 0, false, pollErr
								}
								<-ctx.Done()
								return 0, false, ctx.Err()
							}, func(error) {
								diagnostics.Add(1)
								overdueAt = time.Now()
								select {
								case <-workerDone:
									t.Error("overdue diagnostic ran after worker completion")
								default:
								}
								if cleaned.Load() || dispatches.Load() != 1 {
									t.Error("overdue join relinquished resources or dispatched again")
								}
							})
							// A fixture error stops the case; no next message is dispatched.
							if err == nil {
								dispatches.Add(1)
							}
							returned <- err
						}()
						synctest.Wait()
						if cleaned.Load() {
							t.Fatal("resources cleaned before cancellation/join")
						}
						if !pollFailure {
							time.Sleep(45 * time.Second)
							synctest.Wait()
						}
						if canceledAt.IsZero() || cleaned.Load() {
							t.Fatal("execute did not retain resources through canceled shutdown")
						}
						if shutdown > joinBudget {
							time.Sleep(joinBudget)
							synctest.Wait()
							if diagnostics.Load() != 1 || overdueAt.Sub(canceledAt) != joinBudget || cleaned.Load() {
								t.Fatalf("diagnostics=%d overdue=%s cleaned=%v", diagnostics.Load(), overdueAt.Sub(canceledAt), cleaned.Load())
							}
							select {
							case <-returned:
								t.Fatal("overdue diagnostic returned without actual join")
							default:
							}
							time.Sleep(time.Second)
						} else {
							time.Sleep(shutdown)
						}
						synctest.Wait()
						err := <-returned
						wantErr := error(context.DeadlineExceeded)
						if pollFailure {
							wantErr = pollErr
						}
						if !errors.Is(err, wantErr) || joinedAt.Sub(canceledAt) != shutdown || !cleaned.Load() || dispatches.Load() != 1 {
							t.Fatalf("error=%v joined-after=%s cleaned=%v dispatches=%d", err, joinedAt.Sub(canceledAt), cleaned.Load(), dispatches.Load())
						}
						if shutdown <= joinBudget && diagnostics.Load() != 0 {
							t.Fatal("healthy join reported overdue")
						}
					})
				})
			}
		}
	}
}

// Even without an execute/poll error, overdue shutdown remains a failure after
// actual join. This is the return contract used by explicit pre-reopen joins.
func TestManagedRepairExecuteJoinOverdueRemainsFailure(t *testing.T) {
	for _, budget := range []time.Duration{35 * time.Second, 70 * time.Second} {
		t.Run(budget.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				done := make(chan struct{})
				returned := make(chan error, 1)
				var diagnostics atomic.Int32
				var cleaned atomic.Bool
				go func() {
					time.Sleep(budget + time.Second)
					close(done)
				}()
				go func() {
					defer cleaned.Store(true)
					returned <- managedFixtureJoin(done, budget, func(error) { diagnostics.Add(1) })
				}()
				time.Sleep(budget)
				synctest.Wait()
				if diagnostics.Load() != 1 || cleaned.Load() {
					t.Fatal("overdue join did not retain fixture ownership", diagnostics.Load(), cleaned.Load())
				}
				select {
				case <-returned:
					t.Fatal("join returned before actual worker completion")
				default:
				}
				time.Sleep(time.Second)
				synctest.Wait()
				if err := <-returned; err == nil || !cleaned.Load() {
					t.Fatal("overdue failure lost after actual join", err, cleaned.Load())
				}
			})
		})
	}
}
