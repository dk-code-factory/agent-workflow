package workflows

import (
	"context"
	"fmt"
	"testing"
)

type cappedTurnSession struct {
	fakeSession
	ceiling int
}

func (s *cappedTurnSession) WorkerLimits(string) (WorkerLimits, error) {
	return WorkerLimits{MaxTurns: s.ceiling}, nil
}

func TestWorkerSpawnAppliesRoleTurnCeilingAndDefaults(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		turns, ceiling, want int
	}{
		{"exceeds", 2, 1, 0},
		{"equal", 1, 1, 1},
		{"default-turns", 0, 1, 1},
		{"uncapped-role", 2, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, run := workerFixture(t, &fakeSession{})
			manager.Factory = func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error) {
				return &cappedTurnSession{ceiling: tc.ceiling}, []string{"Read"}, nil, nil
			}
			worker, err := manager.Spawn(context.Background(), WorkerSpec{RunID: run, Role: "reviewer", Turns: tc.turns})
			if tc.want == 0 {
				if err == nil || err.Error() != "worker turn budget exceeds policy" {
					t.Fatal("excess turns escaped the production policy", worker, err)
				}
				workers, err := manager.List(t.Context(), run)
				if err != nil || len(workers) != 0 {
					t.Fatal("rejected turn budget retained a worker", workers, err)
				}
			} else if err != nil || worker.Remaining != tc.want {
				t.Fatal("worker default or role cap changed", worker, err)
			}
		})
	}
}

func TestWorkerSpawnAppliesStandardEngineTurnPolicy(t *testing.T) {
	for _, roleCeiling := range []int{0, 100, 31} {
		for _, turns := range []int{0, 31, 32, 33} {
			t.Run(fmt.Sprintf("role-%d/turns-%d", roleCeiling, turns), func(t *testing.T) {
				manager, run := workerFixture(t, &fakeSession{})
				if manager.Limits.MaxTurns != DefaultWorkerLimits().MaxTurns {
					t.Fatal("fixture did not initialize the ordinary engine policy", manager.Limits)
				}
				manager.Factory = func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error) {
					return &cappedTurnSession{ceiling: roleCeiling}, []string{"Read"}, nil, nil
				}
				ceiling := EffectiveWorkerTurnCeiling(DefaultWorkerLimits().MaxTurns, roleCeiling)
				want, policyErr := ResolveWorkerTurns(turns, ceiling)
				worker, err := manager.Spawn(t.Context(), WorkerSpec{RunID: run, Role: "reviewer", Turns: turns})
				if policyErr != nil {
					if err == nil || err.Error() != policyErr.Error() {
						t.Fatal("shared policy disagreed with actual Spawn denial", worker, err, policyErr)
					}
					workers, listErr := manager.List(t.Context(), run)
					if listErr != nil || len(workers) != 0 {
						t.Fatal("turn denial retained a worker", workers, listErr)
					}
				} else if err != nil || worker.Remaining != want {
					t.Fatal("shared policy disagreed with actual Spawn turns", worker, err, want, ceiling)
				}
			})
		}
	}
}
