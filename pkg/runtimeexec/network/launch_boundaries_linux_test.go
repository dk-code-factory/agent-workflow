package network

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWrapAcceptsNativeEmptyArgumentVectors(t *testing.T) {
	ref := Reference{Name: "test", Identity: strings.Repeat("a", 32), Generation: 1}
	ref.Endpoint = Endpoint(ref.Name, ref.Identity)
	for _, args := range [][]string{nil, {}} {
		command := &exec.Cmd{Path: "/bin/true", Args: args}
		cleanup, err := Wrap(command, ref, strings.Repeat("b", 32))
		if err != nil {
			t.Fatal(err)
		}
		file := command.ExtraFiles[0]
		info, err := file.Stat()
		if err != nil {
			cleanup()
			t.Fatal(err)
		}
		var request Request
		err = json.NewDecoder(io.NewSectionReader(file, 0, info.Size())).Decode(&request)
		cleanup()
		if err != nil || request.Path != "/bin/true" || len(request.Args) != 0 {
			t.Fatal(request, err)
		}
	}
}

func TestSavedRoutingDirectSelectorsPreserveKernelPathTraversal(t *testing.T) {
	for _, key := range []string{"PODMAN_CONNECTIONS_CONF", "CONTAINERS_CONF", "CONTAINERS_CONF_OVERRIDE"} {
		t.Run(key, func(t *testing.T) {
			root := t.TempDir()
			saved := filepath.Join(root, "saved")
			if err := os.MkdirAll(filepath.Join(saved, "child"), 0700); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(root, "link")
			if err := os.Symlink(filepath.Join(saved, "child"), link); err != nil {
				t.Fatal(err)
			}
			body := `{"Connection":{"Connections":{"remote":{"URI":"ssh://outside/run/podman.sock"}}}}`
			if key != "PODMAN_CONNECTIONS_CONF" {
				body = "[engine.service_destinations.remote]\nuri='ssh://outside/run/podman.sock'\n"
			}
			if err := os.WriteFile(filepath.Join(saved, "connections.json"), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			// The lexically cleaned location is benign; the native open follows the
			// symlink before processing .. and must inspect the other file.
			if err := os.WriteFile(filepath.Join(root, "connections.json"), []byte(""), 0600); err != nil {
				t.Fatal(err)
			}
			if key == "PODMAN_CONNECTIONS_CONF" {
				if err := os.WriteFile(filepath.Join(root, "connections.json"), []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			path := link + "/../connections.json"
			if err := validateSavedRoutingWithDefaults([]string{key + "=" + path}, filepath.Join(root, "home"), nil); err == nil || !strings.Contains(err.Error(), "saved non-Unix") {
				t.Fatalf("unchecked native selector accepted: %v", err)
			}
		})
	}
}

func TestOldGenerationReceiptCannotCleanCurrentMembership(t *testing.T) {
	service, _ := fixtureService(t)
	id := randomID()
	current := Membership{ID: id, Generation: 2, UID: uint32(os.Getuid()), State: "launching", ExitCode: 125}
	service.status.Reference.Generation = 2
	service.status.Members[id] = current
	receipt := Membership{ID: id, Generation: 1, UID: current.UID, State: "cleaned"}
	path := filepath.Join(service.dir, "member-"+id+".done")
	for _, generation := range []uint64{1, 0} {
		receipt.Generation = generation
		if err := save(path, receipt); err != nil {
			t.Fatal(err)
		}
		service.reconcile()
		if service.status.Members[id] != current || service.statusPending {
			t.Fatal("old receipt cleaned new work", service.status.Members[id])
		}
	}
	result, err := completeMember(memberLaunch{Request: Request{ID: id, Reference: service.status.Reference}, UID: current.UID, Receipt: path}, nil, strings.NewReader("\x01"))
	if err != nil || result.Generation != 2 {
		t.Fatal("completion lost admitted generation", result, err)
	}
	receipt = result
	service.reconcile()
	if service.status.Members[id] != receipt || !service.statusPending {
		t.Fatal("current receipt was not reconciled", service.status.Members[id])
	}
}
