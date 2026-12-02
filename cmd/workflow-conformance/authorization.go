package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
)

// This is a guard against accidental live calls, not a substitute for GitHub's
// protected environments. Publication is never admitted by this CI exception.
func authorizeCI(release bool, scenario string, publication bool) error {
	_, ci := os.LookupEnv("CI")
	if !ci && os.Getenv("GITHUB_ACTIONS") != "true" && !release {
		return nil
	}
	const repo = "dk-code-factory/agent-workflow"
	ref := os.Getenv("GITHUB_REF")
	if release && !publication && scenario != "" && authorizePRCandidate() {
		return nil
	}
	if !release || publication || scenario == "" ||
		os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("GITHUB_REPOSITORY") != repo ||
		os.Getenv("GITHUB_EVENT_NAME") != "push" ||
		!regexp.MustCompile(`^refs/tags/v[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(ref) ||
		os.Getenv("GITHUB_WORKFLOW_REF") != repo+"/.github/workflows/release.yml@"+ref ||
		!regexp.MustCompile(`^[0-9]+$`).MatchString(os.Getenv("GITHUB_RUN_ID")) ||
		!regexp.MustCompile(`^[1-9][0-9]*$`).MatchString(os.Getenv("GITHUB_RUN_ATTEMPT")) ||
		!regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(os.Getenv("GITHUB_SHA")) {
		return fmt.Errorf("CI live conformance requires --release-ci in the expected version-tag release workflow; publication remains manual")
	}
	return nil
}

// The protected environment and fresh GitHub API verification in the orchestrator
// are the trust boundary. Independently bind the receipt to platform context and
// the original PR event, so a custom authorization flag alone admits no calls.
func authorizePRCandidate() bool {
	const repo = "dk-code-factory/agent-workflow"
	if os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("GITHUB_REPOSITORY") != repo || os.Getenv("GITHUB_EVENT_NAME") != "pull_request" ||
		!regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(os.Getenv("GITHUB_SHA")) ||
		!regexp.MustCompile(`^[1-9][0-9]*$`).MatchString(os.Getenv("GITHUB_RUN_ID")) ||
		!regexp.MustCompile(`^[1-9][0-9]*$`).MatchString(os.Getenv("GITHUB_RUN_ATTEMPT")) {
		return false
	}
	var event struct {
		Number     int    `json:"number"`
		Action     string `json:"action"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Sender struct {
			Login string `json:"login"`
		} `json:"sender"`
		Label struct {
			Name string `json:"name"`
		} `json:"label"`
		PR struct {
			Number     int    `json:"number"`
			State      string `json:"state"`
			Head, Base struct {
				SHA  string `json:"sha"`
				Repo struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			}
			Labels []struct {
				Name string `json:"name"`
			} `json:"labels"`
		} `json:"pull_request"`
	}
	raw, err := os.ReadFile(os.Getenv("GITHUB_EVENT_PATH"))
	if err != nil || json.Unmarshal(raw, &event) != nil {
		return false
	}
	ref := fmt.Sprintf("refs/pull/%d/merge", event.Number)
	if event.Number <= 0 || event.PR.Number != event.Number || event.PR.State != "open" || event.Repository.FullName != repo ||
		event.PR.Head.Repo.FullName != repo || event.PR.Base.Repo.FullName != repo ||
		event.Sender.Login == "" || event.Sender.Login != os.Getenv("GITHUB_ACTOR") || os.Getenv("GITHUB_TRIGGERING_ACTOR") == "" ||
		os.Getenv("GITHUB_REF") != ref || os.Getenv("GITHUB_WORKFLOW_REF") != repo+"/.github/workflows/release.yml@"+ref ||
		(event.Action != "labeled" && event.Action != "synchronize" && event.Action != "reopened") ||
		(event.Action == "labeled" && event.Label.Name != "ci:pre-release") {
		return false
	}
	labeled := false
	for _, label := range event.PR.Labels {
		if label.Name == "ci:pre-release" {
			labeled = true
		}
	}
	if !labeled || os.Getenv("RUNNER_TEMP") == "" {
		return false
	}
	raw, err = os.ReadFile(filepath.Join(os.Getenv("RUNNER_TEMP"), "pr-pre-release-authorization.json"))
	var receipt map[string]any
	if err != nil || json.Unmarshal(raw, &receipt) != nil {
		return false
	}
	expected := map[string]any{"kind": "pull_request", "repository": repo, "workflow": ".github/workflows/release.yml",
		"run_id": os.Getenv("GITHUB_RUN_ID"), "run_attempt": os.Getenv("GITHUB_RUN_ATTEMPT"), "ref": ref,
		"candidate": os.Getenv("GITHUB_SHA"), "pull_request": float64(event.Number), "head": event.PR.Head.SHA,
		"base": event.PR.Base.SHA, "sender": os.Getenv("GITHUB_ACTOR"), "triggering_actor": os.Getenv("GITHUB_TRIGGERING_ACTOR")}
	return reflect.DeepEqual(receipt, expected)
}
