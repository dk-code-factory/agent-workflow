package workflows

import (
	"context"
	"fmt"
	"io/fs"
	"sort"
)

// describeOwnedNativePlanSource repeats the complete source description,
// borrowing only immutable buffers already owned by NativePlanCapture.
// Untrusted/storage callers continue through the owning describeAssetSource.
func describeOwnedNativePlanSource(ctx context.Context, inputs []AssetInput) (*AssetBundle, map[string][]byte, map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	if len(inputs) > MaxHelperFiles {
		return nil, nil, nil, fmt.Errorf("retained asset source exceeds 4096 entries")
	}
	bundle := &AssetBundle{Version: AssetBundleVersion, Entries: make([]AssetEntry, 0, len(inputs))}
	data := make(map[string][]byte, len(inputs))
	var total int64
	for _, input := range inputs {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		if input.Mode & ^(fs.ModeDir|0777) != 0 || int64(len(input.Data)) > MaxHelperBytes-total {
			return nil, nil, nil, fmt.Errorf("unsupported source mode or retained asset byte limit: %s", input.Path)
		}
		total += int64(len(input.Data))
		entry := AssetEntry{Path: input.Path, Kind: "file", Mode: uint32(input.Mode.Perm()), Size: int64(len(input.Data))}
		if input.Mode.IsDir() {
			if len(input.Data) != 0 {
				return nil, nil, nil, fmt.Errorf("retained directory has source bytes: %s", input.Path)
			}
			entry.Kind = "directory"
		} else {
			data[input.Path] = input.Data
			entry.SHA256 = digestBytes(data[input.Path])
		}
		bundle.Entries = append(bundle.Entries, entry)
	}
	sort.Slice(bundle.Entries, func(i, j int) bool { return bundle.Entries[i].Path < bundle.Entries[j].Path })
	directories, err := assetDirectories(bundle.Entries)
	if err != nil {
		return nil, nil, nil, err
	}
	bundle.ID = assetBundleID(bundle.Entries)
	return bundle, data, directories, nil
}
