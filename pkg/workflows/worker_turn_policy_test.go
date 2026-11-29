package workflows

import (
	"context"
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
