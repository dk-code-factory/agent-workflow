package containerapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSelectedRunningStateResetsWithRepeatedFields(t *testing.T) {
	for _, backend := range []string{"docker", "podman"} {
		t.Run(backend, func(t *testing.T) {
			for _, tc := range []struct {
				name, state    string
				known, running bool
			}{
				{"true-null-empty", `"State":{"Running":true},"State":null,"State":{}`, false, false},
				{"false-null-empty", `"State":{"Running":false},"State":null,"State":{}`, false, false},
				{"reset-true", `"State":{"Running":false},"State":null,"State":{"Running":true}`, true, true},
				{"reset-false", `"State":{"Running":true},"State":null,"State":{"Running":false}`, true, false},
				{"merge-true", `"State":{"Running":true},"State":{}`, true, true},
				{"merge-false", `"State":{"Running":false},"State":{}`, true, false},
				{"running-null", `"State":{"Running":true,"Running":null}`, false, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					selection := selectedRunningFixture(t, backend, "", fmt.Sprintf(`{"Id":"id-a","Name":"/owned","Config":{"Labels":{"token":"ours"}},%s}`, tc.state))
					runtime, err := Open(selection)
					if err != nil {
						t.Fatal(err)
					}
					defer runtime.Close()
					object, exists, err := runtime.Inspect(t.Context(), "owned")
					wantRunning := tc.running && (tc.known || backend == "docker")
					if err != nil || !exists || object.RunningKnown != tc.known || object.Running != wantRunning {
						t.Fatalf("inspection state=%+v exists=%v err=%v", object, exists, err)
					}
					running, err := Running(t.Context(), Owner{Selection: &selection, ID: "id-a", Name: "owned", Labels: map[string]string{"token": "ours"}})
					if tc.known && (err != nil || running != tc.running) || !tc.known && err == nil {
						t.Fatalf("running=%v err=%v; known=%v want=%v", running, err, tc.known, tc.running)
					}
				})
			}
		})
	}
}

func selectedRunningFixture(t *testing.T, backend, scenario, raw string) Selection {
	t.Helper()
	var selection Selection
	if backend == "podman" {
		fixture, dir := ownedFixture(t)
		selection = Selection{Transport: PodmanCLI, Executable: fixture.Runtime, Environment: []string{"PATH=" + os.Getenv("PATH")}}
		runtime, err := Open(selection)
		if err != nil {
			t.Fatal(err)
		}
		selection.Identity, err = runtime.Identity(t.Context())
		runtime.Close()
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]string{"inspect.json": "[" + raw + "]"}
		if scenario == "absent" || scenario == "api-unavailable" || scenario == "absent-id-error" {
			files["fail-inspect"] = ""
		}
		if scenario == "api-unavailable" {
			files["fail-list"] = ""
		}
		if strings.HasPrefix(scenario, "absent-") {
			files["listing"] = strings.Repeat("a", 64) + " renamed\n"
			if scenario != "absent-id-error" {
				script, err := os.ReadFile(fixture.Runtime)
				if err != nil {
					t.Fatal(err)
				}
				files["podman"] = strings.Replace(string(script), "test ! -e fail-inspect;", `test "$3" != owned;`, 1)
			}
		}
		for name, value := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0700); err != nil {
				t.Fatal(err)
			}
		}
	} else {
		selection = fakeDocker(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.URL.Path != "/containers/owned/json" && r.URL.Path != "/containers/"+strings.Repeat("a", 64)+"/json" {
				t.Errorf("unexpected runtime call %s %s", r.Method, r.URL)
				http.Error(w, "unexpected", 500)
				return
			}
			if scenario == "absent" || strings.HasPrefix(scenario, "absent-") && r.URL.Path == "/containers/owned/json" {
				http.Error(w, `{"message":"No such container"}`, 404)
			} else if scenario == "api-unavailable" || scenario == "absent-id-error" {
				http.Error(w, "unavailable", 500)
			} else {
				fmt.Fprint(w, raw)
			}
		})
	}
	return selection
}

func TestSelectedRunningRequiresKnownStateAndExactOwner(t *testing.T) {
	for _, backend := range []string{"podman", "docker"} {
		t.Run(backend, func(t *testing.T) {
			for _, scenario := range []string{"running", "stopped", "absent", "absent-renamed", "absent-foreign-id", "absent-foreign-owner", "absent-id-error", "missing-state", "null-state", "empty-state", "null-running", "malformed", "nonboolean", "foreign-owner", "foreign-id", "foreign-name", "api-unavailable", "daemon-changed"} {
				t.Run(scenario, func(t *testing.T) {
					state := `,"State":{"Running":false}`
					switch scenario {
					case "running", "absent-renamed":
						state = `,"State":{"Running":true}`
					case "missing-state":
						state = ""
					case "null-state":
						state = `,"State":null`
					case "empty-state":
						state = `,"State":{}`
					case "null-running":
						state = `,"State":{"Running":null}`
					case "nonboolean":
						state = `,"State":{"Running":"false"}`
					}
					id, name, token := strings.Repeat("a", 64), "/owned", "ours"
					if strings.HasSuffix(scenario, "foreign-id") {
						id = strings.Repeat("b", 64)
					}
					if scenario == "foreign-name" || scenario == "absent-renamed" {
						name = "/renamed"
					}
					if strings.HasSuffix(scenario, "foreign-owner") {
						token = "theirs"
					}
					raw := fmt.Sprintf(`{"Id":%q,"Name":%q,"Config":{"Labels":{"token":%q}}%s}`, id, name, token, state)
					if scenario == "malformed" {
						raw = "{"
					}
					selection := selectedRunningFixture(t, backend, scenario, raw)
					if scenario == "daemon-changed" {
						selection.Identity = "another-daemon"
					}
					owner := Owner{Selection: &selection, ID: strings.Repeat("a", 64), Name: "owned", Labels: map[string]string{"token": "ours"}}
					// Missing state must not prevent the identity-only ownership check
					// where that inspection was supported before Running was added.
					if scenario == "empty-state" || scenario == "null-running" || backend == "podman" && (scenario == "missing-state" || scenario == "null-state") {
						runtime, err := Open(selection)
						if err != nil {
							t.Fatal(err)
						}
						object, exists, err := VerifyOwned(t.Context(), runtime, owner)
						runtime.Close()
						if err != nil || !exists || object.RunningKnown {
							encoded, _ := json.Marshal(object)
							t.Fatalf("identity-only inspection changed: %s %v %v", encoded, exists, err)
						}
					}
					running, err := Running(t.Context(), owner)
					known := scenario == "running" || scenario == "stopped" || scenario == "absent"
					if known {
						if err != nil || running != (scenario == "running") {
							t.Fatalf("known state lost: running=%v err=%v", running, err)
						}
					} else if err == nil {
						t.Fatalf("unproven state accepted: running=%v", running)
					}
				})
			}
		})
	}
}
