package workflows

import (
	"context"
	"errors"
	"io/fs"
	"reflect"
	"strings"
	"testing"
)

func TestAssetSourceDescriptionMatchesCaptureWithoutOwner(t *testing.T) {
	inputs := retainedAssetInputs()
	source, data, directories, err := describeAssetSource(t.Context(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	if source.OriginID != "" || source.Version != AssetBundleVersion || len(source.Entries) != len(inputs) {
		t.Fatal("source description acquired an owner or lost entries", source)
	}
	if !directories["empty"] || !directories["data"] || !directories["nested"] || len(directories) != 4 {
		t.Fatal("lost declared or inferred directories", directories)
	}
	identity, err := skillSourceDigest(inputs)
	if err != nil || source.ID != identity {
		t.Fatal("source and skill identities differ", source.ID, identity, err)
	}
	store := retainedAssetStore(t)
	for _, origin := range []string{strings.Repeat("a", 32), strings.Repeat("b", 32)} {
		captured, err := store.CaptureAssetBundle(t.Context(), origin, inputs)
		if err != nil {
			t.Fatal(err)
		}
		if captured.OriginID != origin {
			t.Fatal("capture lost its owner", captured)
		}
		captured.OriginID = ""
		if !reflect.DeepEqual(source, captured) {
			t.Fatal("attaching storage ownership changed source identity", source, captured)
		}
	}
	original := inputs[0].Data[0]
	data[inputs[0].Path][0] = 'x'
	if inputs[0].Data[0] != original {
		t.Fatal("description aliases caller-owned source bytes")
	}
	for _, change := range []string{"bytes", "mode", "path"} {
		changed := retainedAssetInputs()
		switch change {
		case "bytes":
			changed[0].Data[0] = 'x'
		case "mode":
			changed[0].Mode = 0644
		case "path":
			changed[0].Path = "nested/renamed.sh"
		}
		other, _, _, err := describeAssetSource(t.Context(), changed)
		if err != nil || other.ID == source.ID {
			t.Fatal("changed source retained its identity", change, other, err)
		}
	}
}

func TestAssetSourceDescriptionSharesCaptureRejections(t *testing.T) {
	for _, tc := range []struct {
		name   string
		inputs []AssetInput
	}{
		{"traversal", []AssetInput{{Path: "../outside", Mode: 0644}}},
		{"duplicate", []AssetInput{{Path: "a", Mode: 0644}, {Path: "a", Mode: 0644}}},
		{"symlink", []AssetInput{{Path: "a", Mode: fs.ModeSymlink | 0777}}},
		{"directory-data", []AssetInput{{Path: "a", Mode: fs.ModeDir | 0755, Data: []byte("invalid")}}},
		{"file-parent", []AssetInput{{Path: "a", Mode: 0644}, {Path: "a/b", Mode: 0644}}},
		{"portable-collision", []AssetInput{{Path: "A", Mode: 0644}, {Path: "a", Mode: 0644}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, data, directories, sourceErr := describeAssetSource(t.Context(), tc.inputs)
			owned, ownedData, ownedDirectories, ownedErr := describeAssetInputs(t.Context(), strings.Repeat("a", 32), tc.inputs)
			if sourceErr == nil || ownedErr == nil || sourceErr.Error() != ownedErr.Error() {
				t.Fatal("source and capture validation differ", sourceErr, ownedErr)
			}
			if source != nil || data != nil || directories != nil || owned != nil || ownedData != nil || ownedDirectories != nil {
				t.Fatal("invalid source produced a partial description")
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, _, err := describeAssetSource(ctx, retainedAssetInputs()); !errors.Is(err, context.Canceled) {
		t.Fatal("source description ignored cancellation", err)
	}
	if _, _, _, err := describeAssetInputs(ctx, "invalid", nil); !errors.Is(err, context.Canceled) {
		t.Fatal("capture error precedence changed", err)
	}
	if _, _, _, err := describeAssetInputs(t.Context(), "", nil); err == nil {
		t.Fatal("origin-independent description weakened storage owner validation")
	}
	if _, _, _, err := describeAssetSource(t.Context(), make([]AssetInput, MaxHelperFiles+1)); err == nil {
		t.Fatal("origin-independent description lost the source entry limit")
	}
}
