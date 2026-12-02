package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestDurablePublicationAfterTwoFullSQLiteEventPages(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := workflows.OpenSQLite(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	run := &workflows.Run{ID: "publication-run", Owner: "fixture", Status: workflows.RunStatusSucceeded}
	if err := store.Admit(ctx, run, workflows.Snapshot{Version: 1}); err != nil {
		t.Fatal(err)
	}
	put := func(intent workflows.ExternalIntent) {
		t.Helper()
		if err := store.PutIntent(ctx, intent); err != nil {
			t.Fatal(err)
		}
	}
	noise := workflows.ExternalIntent{Key: "other-action", RunID: run.ID, Kind: "git/commit", Status: "pending"}
	put(noise)
	noise.Status = "completed"
	for range 2113 {
		put(noise)
	}
	publication := workflows.ExternalIntent{Key: "one-pr", RunID: run.ID, Kind: "github/pr", Status: "pending"}
	put(publication)
	publication.Status = "completed"
	put(publication)
	for range 3 {
		put(noise)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	inspection, err := workflows.OpenSQLiteInspection(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer inspection.Close()
	first, err := inspection.Events(ctx, run.ID, 0)
	if err != nil || len(first) != 1000 {
		t.Fatalf("first page: %d events, %v", len(first), err)
	}
	third, err := inspection.Events(ctx, run.ID, 2000)
	if err != nil || len(third) != 120 || third[116].Sequence != 2117 || third[116].Type != "action.completed" {
		t.Fatalf("third page did not retain the late publication: %d events, %v", len(third), err)
	}
	count, err := countDurablePublications(ctx, inspection, run.ID)
	if err != nil || count != 1 {
		t.Fatalf("late durable publication not proved: count=%d err=%v", count, err)
	}
}

type publicationEventPager func(context.Context, string, int64) ([]workflows.Event, error)

func (p publicationEventPager) Events(ctx context.Context, id string, after int64) ([]workflows.Event, error) {
	return p(ctx, id, after)
}

func publicationEvent(sequence int64, key, status string) workflows.Event {
	data, _ := json.Marshal(workflows.ExternalIntent{Key: key, Kind: "github/pr", Status: status})
	return workflows.Event{Sequence: sequence, Type: "action.completed", Data: data}
}

func TestDurablePublicationCountsUniqueCompletedIntentKeysAcrossAllPages(t *testing.T) {
	for _, secondKey := range []string{"first-pr", "second-pr"} {
		t.Run(secondKey, func(t *testing.T) {
			var cursors []int64
			pager := publicationEventPager(func(_ context.Context, id string, after int64) ([]workflows.Event, error) {
				if id != "run" {
					t.Fatal("wrong run", id)
				}
				cursors = append(cursors, after)
				switch after {
				case 0:
					return []workflows.Event{publicationEvent(1, "first-pr", "completed")}, nil
				case 1:
					return []workflows.Event{publicationEvent(2, "ignored-pending", "pending"), publicationEvent(3, "", "completed"), {Sequence: 4, Type: "action.completed", Data: json.RawMessage(`invalid`)}}, nil
				case 4:
					return []workflows.Event{publicationEvent(5, secondKey, "completed")}, nil
				default:
					return nil, nil
				}
			})
			want := 1
			if secondKey != "first-pr" {
				want = 2
			}
			count, err := countDurablePublications(context.Background(), pager, "run")
			if err != nil || count != want || !reflect.DeepEqual(cursors, []int64{0, 1, 4, 5}) {
				t.Fatalf("count=%d err=%v cursors=%v", count, err, cursors)
			}
		})
	}
}

func TestDurablePublicationFailsOnIncompleteEventInspection(t *testing.T) {
	readErr := errors.New("unreadable later page")
	for _, mode := range []string{"read-error", "stalled-page", "out-of-order", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			pager := publicationEventPager(func(_ context.Context, _ string, after int64) ([]workflows.Event, error) {
				calls++
				if calls > 2 {
					t.Fatal("inspection did not stop")
				}
				if after == 0 {
					return []workflows.Event{publicationEvent(1, "first-pr", "completed")}, nil
				}
				switch mode {
				case "read-error":
					return nil, readErr
				case "stalled-page":
					return []workflows.Event{publicationEvent(1, "first-pr", "completed")}, nil
				case "out-of-order":
					return []workflows.Event{publicationEvent(3, "first-pr", "completed"), publicationEvent(2, "second-pr", "completed")}, nil
				default:
					cancel()
					return nil, nil
				}
			})
			count, err := countDurablePublications(ctx, pager, "run")
			if err == nil || count != 0 || (mode == "read-error" && !errors.Is(err, readErr)) || (mode == "cancel" && !errors.Is(err, context.Canceled)) {
				t.Fatalf("partial inspection accepted: count=%d err=%v", count, err)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := countDurablePublications(ctx, publicationEventPager(func(context.Context, string, int64) ([]workflows.Event, error) {
		t.Fatal("canceled inspection read a page")
		return nil, nil
	}), "run")
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// These fixtures stop at a nonexistent backend, before any provider or remote
// operation. Only a local clone and origin validation run.
func TestPublicationEvidenceRepositoryRequiresValidatedExplicitTarget(t *testing.T) {
	before := os.Args
	defer func() { os.Args = before }()
	t.Setenv("CI", "")
	if err := os.Unsetenv("CI"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_ACTIONS", "false")
	temporary := os.TempDir()
	for _, mode := range []string{"validated", "wrong-policy", "wrong-origin", "non-publication"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("TMPDIR", temporary)
			root := t.TempDir()
			repository := filepath.Join(root, "repository")
			if data, err := exec.Command("git", "init", "-b", "main", repository).CombinedOutput(); err != nil {
				t.Fatalf("git init: %s %v", data, err)
			}
			origin := "https://github.com/fixture/disposable.git"
			if mode == "wrong-origin" {
				origin = "https://github.com/fixture/other.git"
			}
			if data, err := exec.Command("git", "-C", repository, "remote", "add", "origin", origin).CombinedOutput(); err != nil {
				t.Fatalf("git remote: %s %v", data, err)
			}
			policy := "fixture/disposable"
			if mode == "wrong-policy" {
				policy = "fixture/other"
			}
			config := filepath.Join(root, "agents.yml")
			contents := "publication:\n  repository: " + policy + "\nagents:\n  fixture:\n    provider: codex-cli\n    command: " + filepath.Join(root, "nonexistent-backend") + "\n"
			if err := os.WriteFile(config, []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
			scenario := filepath.Join(root, "scenario.json")
			data, err := json.Marshal(manifest{ID: "fixture-publication", Driver: "publication", Publication: mode != "non-publication", Assertions: []string{"one_durable_publication"}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(scenario, data, 0600); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(root, "evidence")
			os.Args = []string{"workflow-conformance", "--allow-live", "--allow-publication", "--scenario", scenario, "--config", config, "--role", "fixture", "--evidence", output, "--engine-commit", strings.Repeat("a", 40), "--disposable-repository", "fixture/disposable", "--repository-path", repository, "--workflow", "fixture.yml"}
			err = run()
			if err == nil || ((mode == "validated" || mode == "non-publication") && !strings.Contains(err.Error(), "nonexistent-backend")) {
				t.Fatalf("did not stop at deterministic prerequisite: %v", err)
			}
			paths, err := filepath.Glob(filepath.Join(output, "scenario-*", "evidence.json"))
			if err != nil || len(paths) != 1 {
				t.Fatalf("evidence paths=%v err=%v", paths, err)
			}
			data, err = os.ReadFile(paths[0])
			if err != nil {
				t.Fatal(err)
			}
			var report map[string]any
			if err := json.Unmarshal(data, &report); err != nil {
				t.Fatal(err)
			}
			value, exists := report["publication_repository"]
			if mode == "validated" {
				if value != "fixture/disposable" {
					t.Fatalf("validated target missing: %v", report)
				}
			} else if exists {
				t.Fatalf("unvalidated target included: %v", value)
			}
		})
	}
}
