package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
)

func TestHelperCapacityInterruptionRemainsPure(t *testing.T) {
	for _, phase := range []string{"bindings", "validate_checkpoint"} {
		t.Run(phase, func(t *testing.T) {
			slots := make(chan struct{}, 1)
			slots <- struct{}{}
			e := &Executor{Slots: slots}
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
			defer cancel()
			ctx = context.WithValue(ctx, fenceKey{}, executionFence{id: strings.Repeat("a", 32), owner: "owner", generation: 1})
			step := Step{Argv: []string{"helper"}}
			implementation := &ContainerImplementation{Image: containerapi.Image{ID: "sha256:" + strings.Repeat("b", 64)}}
			_, err := e.containerHook(ctx, step, implementation, ActionContext{RunID: strings.Repeat("a", 32)}, phase, json.RawMessage(`{}`), json.RawMessage(`{}`), ActionValue{})
			if !errors.Is(err, context.DeadlineExceeded) || !contextfailure.InterruptionOnly(err) || errors.Is(err, ErrActionIntegrity) {
				t.Fatal("capacity interruption became evidence drift", err)
			}
			if len(slots) != 1 {
				t.Fatal("interrupted helper consumed another owner's capacity")
			}
		})
	}
}

func TestHelperCaptureRejectsNonUTF8PathsBeforeManifestPersistence(t *testing.T) {
	for _, name := range []string{"helpers/bad\xff.py", "helpers/bad\xff/note.py"} {
		t.Run(strings.ToValidUTF8(name, "invalid"), func(t *testing.T) {
			store := taskStateStore(t)
			base := t.TempDir()
			origin := randomID()
			putHelper(t, base, name, "retained", 0644)
			bundle, err := store.CaptureHelperBundle(t.Context(), origin, base, []string{"helpers"})
			if err == nil || bundle != nil {
				t.Fatal("non-UTF-8 source path entered a JSON manifest", bundle, err)
			}
			entries, readErr := os.ReadDir(filepath.Join(store.Dir, "assets/staging"))
			if readErr != nil || len(entries) != 0 {
				t.Fatal("rejected path retained staged data", entries, readErr)
			}
			if _, err := assetPath(name); err == nil {
				t.Fatal("retained metadata admitted invalid UTF-8")
			}
		})
	}
	store := taskStateStore(t)
	base := t.TempDir()
	putHelper(t, base, "helpers/valid-\uFFFD-日本語.py", "retained", 0644)
	bundle, err := store.CaptureHelperBundle(t.Context(), randomID(), base, []string{"helpers"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	var restored HelperBundle
	if err = json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if err = store.VerifyHelperBundle(&restored); err != nil {
		t.Fatal("valid Unicode path failed retained round trip", err)
	}
}
