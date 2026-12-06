package development

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestManagedActionsRejectDirectoryInsideCallerCheckout(t *testing.T) {
	r, run := fixture(t)
	ctx := context.Background()
	head, err := r.git(ctx, r.Root, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(r.Root, ".agent-workflow", "workspaces", run, "plain")
	if err = os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(r.Root, "caller-dirt"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	before, _ := r.git(ctx, r.Root, "status", "--porcelain")
	for _, action := range []string{"git/commit", "workspace/integrate", "github/pr"} {
		req := workflows.ActionRequest{RunID: run, JobID: action, StepID: "action", Uses: action, With: map[string]any{"path": path, "message": "must not commit caller", "commit": head, "commits": []string{head}}}
		if action == "github/pr" {
			r.Policy = PublicationPolicy{Repository: "owner/repository", Base: "main", Checks: []string{"test"}, Reviewers: []string{"a", "b"}}
		}
		if _, err = r.RunAction(ctx, req); err == nil || !strings.Contains(err.Error(), "own Git checkout") {
			t.Fatal(action, err)
		}
	}
	after, _ := r.git(ctx, r.Root, "status", "--porcelain")
	retained, _ := r.git(ctx, r.Root, "rev-parse", "HEAD")
	if retained != head || after != before {
		t.Fatal("caller checkout changed", retained, after)
	}
	// A directory left by interrupted creation must not be accepted via the
	// enclosing repository's matching HEAD either.
	req := workflows.ActionRequest{RunID: run, JobID: "partial", StepID: "workspace", Uses: "workspace/create", Metadata: map[string]any{"git_head": head}}
	partial := filepath.Join(r.Root, ".agent-workflow", "workspaces", run, key(req)[:16])
	if err = os.MkdirAll(partial, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = r.RunAction(ctx, req); err == nil || !strings.Contains(err.Error(), "own Git checkout") {
		t.Fatal("partial creation accepted", err)
	}
}

func TestIndependentIntegrationImportsSourcesAndCompletedCommit(t *testing.T) {
	for _, preload := range []bool{false, true} {
		t.Run(fmt.Sprint("source-present=", preload), func(t *testing.T) { testIndependentIntegration(t, preload) })
	}
}

func TestIndependentWorkspacesImportDetachedWriterCommit(t *testing.T) {
	for _, action := range []string{"workspace/snapshot", "workspace/create"} {
		t.Run(action, func(t *testing.T) {
			r, run := fixture(t)
			ctx := t.Context()
			base, err := r.git(ctx, r.Root, "rev-parse", "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			writer := create(t, r, run, "writer")
			if err := os.WriteFile(filepath.Join(str(writer, "path"), "marker.txt"), []byte("marker\n"), 0600); err != nil {
				t.Fatal(err)
			}
			committed, err := r.RunAction(ctx, workflows.ActionRequest{RunID: run, JobID: "writer", StepID: "commit", Uses: "git/commit", With: map[string]any{"path": writer["path"], "message": "Add marker"}})
			if err != nil {
				t.Fatal(err)
			}
			sha := str(committed, "commit")
			refs, err := r.git(ctx, r.Root, "for-each-ref", "--contains="+sha, "--format=%(refname)")
			if err != nil || refs != "" {
				t.Fatal("writer commit must not be reachable from a ref", refs, err)
			}
			// Use the local file transport so clone transfers only advertised refs,
			// independent of whether this Git version copies unreachable objects.
			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
			script := "#!/bin/sh\nif [ \"$1\" = clone ]; then shift; exec " + quote(realGit) + " clone --no-local \"$@\"; fi\nexec " + quote(realGit) + " \"$@\"\n"
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			req := workflows.ActionRequest{RunID: run, JobID: "reviewer", StepID: "workspace", Uses: action, With: map[string]any{"commit": sha, "independent": true}}
			out, err := r.RunAction(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if out["commit"] != sha {
				t.Fatal("snapshot selected another commit", out)
			}
			contents, err := os.ReadFile(filepath.Join(str(out, "path"), "marker.txt"))
			if err != nil || string(contents) != "marker\n" {
				t.Fatal("snapshot lost writer content", string(contents), err)
			}
			again, err := r.RunAction(ctx, req)
			if err != nil || again["commit"] != sha || again["path"] != out["path"] {
				t.Fatal("replayed workspace changed", again, err)
			}
			if head, err := r.git(ctx, r.Root, "rev-parse", "HEAD"); err != nil || head != base {
				t.Fatal("caller branch moved", head, err)
			}
		})
	}
}

func testIndependentIntegration(t *testing.T, preload bool) {
	r, run := fixture(t)
	ctx := context.Background()
	base, _ := r.git(ctx, r.Root, "rev-parse", "HEAD")
	createReq := workflows.ActionRequest{RunID: run, JobID: "integration", StepID: "workspace", Uses: "workspace/create", Metadata: map[string]any{"git_head": base}, With: map[string]any{"independent": true}}
	target, err := r.RunAction(ctx, createReq)
	if err != nil {
		t.Fatal(err)
	}
	targetPath := str(target, "path")
	for _, args := range [][]string{{"config", "user.name", "Workflow Test"}, {"config", "user.email", "workflow@example.invalid"}} {
		if _, err = r.git(ctx, targetPath, args...); err != nil {
			t.Fatal(err)
		}
	}
	writer := create(t, r, run, "writer")
	if err = os.WriteFile(filepath.Join(str(writer, "path"), "new.txt"), []byte("change"), 0600); err != nil {
		t.Fatal(err)
	}
	committed, err := r.RunAction(ctx, workflows.ActionRequest{RunID: run, JobID: "writer", StepID: "commit", Uses: "git/commit", With: map[string]any{"path": writer["path"], "message": "Add file"}})
	if err != nil {
		t.Fatal(err)
	}
	source := str(committed, "commit")
	if _, err = r.git(ctx, targetPath, "cat-file", "-e", source+"^{commit}"); err == nil {
		t.Fatal("fixture already has writer commit")
	}
	if preload {
		if _, err = r.git(ctx, targetPath, "fetch", "--no-tags", "--no-write-fetch-head", r.Root, source); err != nil {
			t.Fatal(err)
		}
	}
	req := workflows.ActionRequest{RunID: run, JobID: "integration", StepID: "merge", Uses: "workspace/integrate", With: map[string]any{"path": targetPath, "commits": []string{source}}}
	out, err := r.RunAction(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	integrated := str(out, "commit")
	if integrated == source {
		t.Fatal("fixture did not create independent integration commit")
	}
	if _, err = r.git(ctx, r.Root, "cat-file", "-e", integrated+"^{commit}"); err != nil {
		t.Fatal("completed integration unavailable in root", err)
	}
	snapshot, err := r.RunAction(ctx, workflows.ActionRequest{RunID: run, JobID: "snapshot", StepID: "workspace", Uses: "workspace/snapshot", With: map[string]any{"commit": integrated}})
	if err != nil || snapshot["commit"] != integrated {
		t.Fatal(snapshot, err)
	}
	again, err := r.RunAction(ctx, req)
	if err != nil || again["commit"] != integrated {
		t.Fatal("integration replay changed commit", again, err)
	}
	if current, _ := r.git(ctx, r.Root, "rev-parse", "HEAD"); current != base {
		t.Fatal("caller branch moved")
	}
}

func TestPublicationRejectsDifferentAndMultiplePushDestinations(t *testing.T) {
	for _, destinations := range [][]string{{"https://github.com/other/repository.git"}, {"https://github.com/owner/repository.git", "https://github.com/other/repository.git"}} {
		t.Run(strings.Join(destinations, ","), func(t *testing.T) {
			r, run := fixture(t)
			w := create(t, r, run, "integration")
			r.Policy = PublicationPolicy{Repository: "owner/repository", Base: "main", Checks: []string{"test"}, Reviewers: []string{"review_one", "review_two"}}
			// Only local config and rev-parse commands execute: rejection precedes any
			// ls-remote, push, or GitHub command.
			if _, err := r.git(t.Context(), r.Root, "remote", "add", "origin", "https://github.com/owner/repository.git"); err != nil {
				t.Fatal(err)
			}
			for _, destination := range destinations {
				if _, err := r.git(t.Context(), r.Root, "config", "--add", "remote.origin.pushurl", destination); err != nil {
					t.Fatal(err)
				}
			}
			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
			script := "#!/bin/sh\nfor arg in \"$@\"; do case \"$arg\" in ls-remote|push) echo 'network command forbidden by fixture' >&2; exit 91;; esac; done\nexec " + quote(realGit) + " \"$@\"\n"
			if err = os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			if _, err := r.RunAction(t.Context(), publicationRequest(run, w)); err == nil || !strings.Contains(err.Error(), "push destination") {
				t.Fatal("unsafe destination accepted", err)
			}
		})
	}
}
