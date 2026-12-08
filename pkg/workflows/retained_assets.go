package workflows

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/dk-code-factory/agent-workflow/internal/ownership"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const AssetBundleVersion = 1

// MaxAssetPaths bounds explicit files and all distinct materialized directories,
// including inferred parents. Only the materialization's outer root is excluded.
const MaxAssetPaths = 4096

// AssetInput is already captured source data. Mode contains the original
// permission bits, plus fs.ModeDir for a directory. Directories have no Data.
// CaptureAssetBundle never reopens an installation or another source path.
type AssetInput struct {
	Path string
	Mode fs.FileMode
	Data []byte
}

// AssetEntry retains original source metadata separately from materialized
// permissions. Files are stored as 0444, or 0555 when any execute bit was set;
// all materialized directories are 0555, including inferred parents.
type AssetEntry struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Mode   uint32 `json:"mode"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
}

// AssetBundle is a versioned retained tree. Its identity includes original
// modes, declared directories and exact file content, but excludes the owner.
// It is separate from the historical HelperBundle format and identity scheme.
type AssetBundle struct {
	Version          int          `json:"version"`
	OriginID         string       `json:"origin_run_id"`
	ID               string       `json:"id"`
	Entries          []AssetEntry `json:"entries"`
	nativePlanAssets *nativePlanAssetView
}

// CanonicalAssetPath validates the exact relative source selector used by
// retained assets. Workflow references apply their additional directory rules.
func CanonicalAssetPath(name string) (string, error) {
	canonical, err := assetPath(name)
	if err != nil || canonical == "." || canonical != name || !utf8.ValidString(name) || len(name) > 4096 {
		return "", fmt.Errorf("invalid retained asset path")
	}
	return canonical, nil
}

func assetBundleID(entries []AssetEntry) string {
	return actionHash(struct {
		Version int          `json:"version"`
		Entries []AssetEntry `json:"entries"`
	}{AssetBundleVersion, entries})
}

// ValidateAssetEntries checks the complete materialized path and byte bounds
// without storage, provider access or mutation. Builders share runtime limits.
func ValidateAssetEntries(entries []AssetEntry) error {
	_, err := assetDirectories(entries)
	return err
}

func assetDirectories(entries []AssetEntry) (map[string]bool, error) {
	if len(entries) > MaxAssetPaths {
		return nil, fmt.Errorf("retained assets exceed materialized path limit of %d", MaxAssetPaths)
	}
	directories := map[string]bool{".": true}
	byPath := make(map[string]AssetEntry, len(entries))
	portablePaths := map[string]string{}
	fold := cases.Fold()
	checkPortable := func(name string) error {
		key := norm.NFD.String(fold.String(norm.NFD.String(name)))
		if original, exists := portablePaths[key]; exists && original != name {
			return fmt.Errorf("portable asset path collision between %q and %q", original, name)
		}
		portablePaths[key] = name
		return nil
	}
	fileCount := 0
	addDirectory := func(name string) error {
		if err := checkPortable(name); err != nil {
			return err
		}
		if !directories[name] {
			if len(directories)-1+fileCount >= MaxAssetPaths {
				return fmt.Errorf("retained assets exceed materialized path limit of %d", MaxAssetPaths)
			}
			directories[name] = true
		}
		return nil
	}
	var total int64
	previous := ""
	for _, entry := range entries {
		name, err := CanonicalAssetPath(entry.Path)
		if err != nil || entry.Mode > 0777 || entry.Path <= previous {
			return nil, fmt.Errorf("invalid or unsorted retained asset path/mode %q", entry.Path)
		}
		previous = entry.Path
		if err := checkPortable(name); err != nil {
			return nil, err
		}
		switch entry.Kind {
		case "directory":
			if entry.Size != 0 || entry.SHA256 != "" {
				return nil, fmt.Errorf("retained directory has file metadata: %s", name)
			}
			if err := addDirectory(name); err != nil {
				return nil, err
			}
		case "file":
			if entry.Size < 0 || entry.Size > MaxHelperBytes-total || len(entry.SHA256) != 64 || !hexID(entry.SHA256) {
				return nil, fmt.Errorf("invalid retained asset file metadata or byte limit: %s", name)
			}
			total += entry.Size
			if len(directories)-1+fileCount >= MaxAssetPaths {
				return nil, fmt.Errorf("retained assets exceed materialized path limit of %d", MaxAssetPaths)
			}
			fileCount++
		default:
			return nil, fmt.Errorf("unsupported retained asset kind %q", entry.Kind)
		}
		byPath[name] = entry
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if directories[parent] {
				break // Known parents already have their complete ancestry.
			}
			if err := addDirectory(parent); err != nil {
				return nil, err
			}
		}
	}
	for name := range directories {
		if entry, exists := byPath[name]; exists && entry.Kind != "directory" {
			return nil, fmt.Errorf("retained asset file/directory collision: %s", name)
		}
	}
	return directories, nil
}

func materializedAssetMode(entry AssetEntry) fs.FileMode {
	if entry.Kind == "directory" || entry.Mode&0111 != 0 {
		return 0555
	}
	return 0444
}

func (s *SQLiteStore) assetBundleDirectory(bundle *AssetBundle) (string, error) {
	if bundle == nil {
		return "", fmt.Errorf("missing retained asset bundle")
	}
	return s.bundleDirectory(&HelperBundle{OriginID: bundle.OriginID, ID: bundle.ID})
}

// describeAssetInputs validates and describes already captured bytes without
// materializing storage. Admission and capture share exactly the same identity.
func describeAssetInputs(ctx context.Context, origin string, inputs []AssetInput) (*AssetBundle, map[string][]byte, map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	if len(origin) != 32 || !hexID(origin) || len(inputs) > MaxHelperFiles {
		return nil, nil, nil, fmt.Errorf("retained asset capture requires an originating identity and at most 4096 entries")
	}
	bundle, data, directories, err := describeAssetSource(ctx, inputs)
	if err != nil {
		return nil, nil, nil, err
	}
	bundle.OriginID = origin
	return bundle, data, directories, nil
}

// describeAssetSource describes captured bytes independently of a run owner.
// Storage capture attaches the owner after these shared source checks.
func describeAssetSource(ctx context.Context, inputs []AssetInput) (*AssetBundle, map[string][]byte, map[string]bool, error) {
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
			data[input.Path] = bytes.Clone(input.Data)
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

// CaptureAssetBundle writes only the supplied in-memory entries into owned
// immutable storage. Duplicate paths, special files and file/parent collisions
// are rejected before staging. The returned manifest must later be linked by
// durable admission; until then, normal owned orphan cleanup may remove it.
func (s *SQLiteStore) CaptureAssetBundle(ctx context.Context, origin string, inputs []AssetInput) (bundle *AssetBundle, returned error) {
	bundle, data, directories, err := describeAssetInputs(ctx, origin, inputs)
	if err != nil {
		return nil, err
	}
	destination, err := s.assetBundleDirectory(bundle)
	if err != nil {
		return nil, err
	}
	if err = s.checkAssetAncestors(filepath.Join(s.Dir, "assets", "staging")); err != nil {
		return nil, err
	}
	// A prior capture already durably published this exact owned identity.
	// Recheck its complete current tree instead of writing and syncing a
	// throwaway duplicate stage. Description above still hashes every input.
	if _, err = os.Lstat(destination); err == nil {
		if err = verifyAssetBundleDirectoryRead(ctx, destination, bundle, nil); err != nil {
			return nil, err
		}
		return bundle, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	stageID := newID()
	stage := filepath.Join(s.Dir, "assets", "staging", stageID)
	if err = os.MkdirAll(filepath.Dir(stage), 0700); err != nil {
		return nil, err
	}
	if err = os.Mkdir(stage, 0700); err != nil {
		return nil, err
	}
	stageInfo, err := os.Lstat(stage)
	if err != nil {
		return nil, err
	}
	defer func() {
		if returned != nil {
			returned = errors.Join(returned, removeOwnedAssetDirectory(stage, stageInfo))
		}
	}()
	marker, _ := json.Marshal(assetStageOwner{OriginID: origin, StageID: stageID})
	if err = writeAssetFile(filepath.Join(stage, "owner.json"), marker, 0400); err != nil {
		return nil, err
	}
	for name := range directories {
		if err = os.MkdirAll(filepath.Join(stage, "files", filepath.FromSlash(name)), 0755); err != nil {
			return nil, err
		}
	}
	for _, entry := range bundle.Entries {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		if entry.Kind == "file" {
			if err = writeAssetFile(filepath.Join(stage, "files", filepath.FromSlash(entry.Path)), data[entry.Path], materializedAssetMode(entry)); err != nil {
				return nil, err
			}
		}
	}
	manifest, _ := json.Marshal(bundle)
	if err = writeAssetFile(filepath.Join(stage, "bundle.json"), manifest, 0400); err != nil {
		return nil, err
	}
	for name := range directories {
		if err = os.Chmod(filepath.Join(stage, "files", filepath.FromSlash(name)), 0555); err != nil {
			return nil, err
		}
	}
	if err = verifyAssetBundleDirectory(stage, bundle); err != nil {
		return nil, err
	}
	if err = syncAssetDirectories(stage); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return nil, err
	}
	if _, err = os.Lstat(destination); err == nil {
		if err = verifyAssetBundleDirectory(destination, bundle); err != nil {
			return nil, err
		}
		if err = removeOwnedAssetDirectory(stage, stageInfo); err != nil {
			return nil, err
		}
		return bundle, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if err = os.Rename(stage, destination); err != nil {
		return nil, err
	}
	for parent := filepath.Dir(destination); ; parent = filepath.Dir(parent) {
		directory, err := os.Open(parent)
		if err != nil {
			return nil, err
		}
		err = errors.Join(directory.Sync(), directory.Close())
		if err != nil {
			return nil, err
		}
		if parent == filepath.Clean(s.Dir) {
			break
		}
		if filepath.Dir(parent) == parent {
			return nil, fmt.Errorf("asset durability path escaped owned state")
		}
	}
	return bundle, nil
}

// ownedAssetBundleRead is published only after the entire fresh tree passes.
// It belongs to one caller; it is never retained by the store or a context.
type ownedAssetBundleRead struct {
	inputs []AssetInput
}

func verifyAssetBundleDirectory(directory string, bundle *AssetBundle) error {
	return verifyAssetBundleDirectoryRead(context.Background(), directory, bundle, nil)
}

func verifyAssetBundleDirectoryRead(ctx context.Context, directory string, bundle *AssetBundle, read *ownedAssetBundleRead) error {
	if read != nil {
		read.inputs = nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if bundle != nil && bundle.nativePlanAssets != nil {
		entries, err := bundle.ManifestEntries()
		if err != nil {
			return err
		}
		copy := *bundle
		copy.Entries, copy.nativePlanAssets = entries, nil
		bundle = &copy
	}
	if bundle.Version != AssetBundleVersion || bundle.ID != assetBundleID(bundle.Entries) {
		return fmt.Errorf("retained asset manifest identity mismatch")
	}
	directories, err := assetDirectories(bundle.Entries)
	if err != nil {
		return err
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("retained asset storage is not an owned directory")
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return fmt.Errorf("retained asset storage identity changed while opening")
	}
	var observed map[string]os.FileInfo
	if read != nil {
		observed = make(map[string]os.FileInfo, len(bundle.Entries)+len(directories)+2)
	}
	for _, name := range []string{"owner.json", "bundle.json", "files"} {
		if err = noSymlinkComponents(root, name); err != nil {
			return err
		}
		if read != nil {
			before, err := root.Lstat(name)
			if err != nil {
				return err
			}
			observed[name] = before
		}
	}
	marker, err := readRegularAsset(root, "owner.json", 4097)
	var owner assetStageOwner
	if err != nil || len(marker) > 4096 || json.Unmarshal(marker, &owner) != nil || owner.OriginID != bundle.OriginID || len(owner.StageID) != 32 || !hexID(owner.StageID) {
		return fmt.Errorf("retained asset ownership marker unavailable or invalid")
	}
	expected, _ := json.Marshal(bundle)
	raw, err := readRegularAsset(root, "bundle.json", int64(len(expected))+1)
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, expected) {
		return fmt.Errorf("retained asset manifest differs from admitted manifest")
	}
	files := make(map[string]AssetEntry, len(bundle.Entries))
	// Only native-plan restoration needs owned bytes and a stable observation
	// through the final tree walk. Path-only verification retains no file data.
	var inputs []AssetInput
	if read != nil {
		inputs = make([]AssetInput, 0, len(bundle.Entries))
	}
	for name := range directories {
		if err = noSymlinkComponents(root, path.Join("files", name)); err != nil {
			return err
		}
		info, err := root.Lstat(path.Join("files", name))
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode().Perm() != 0555 {
			return fmt.Errorf("retained asset directory mode/type mismatch: %s", name)
		}
		if read != nil {
			observed[path.Join("files", name)] = info
		}
	}
	for _, entry := range bundle.Entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		input := AssetInput{Path: entry.Path, Mode: fs.FileMode(entry.Mode)}
		if entry.Kind == "directory" {
			if read != nil {
				input.Mode |= fs.ModeDir
				inputs = append(inputs, input)
			}
			continue
		}
		files[entry.Path] = entry
		name := path.Join("files", entry.Path)
		if err = noSymlinkComponents(root, name); err != nil {
			return err
		}
		file, err := openRegularAsset(root, name)
		if err != nil {
			return err
		}
		info, statErr := file.Stat()
		if statErr != nil || info.Size() != entry.Size || info.Mode().Perm() != materializedAssetMode(entry) {
			file.Close()
			return fmt.Errorf("retained asset mode/size mismatch: %s", entry.Path)
		}
		contents, readErr := io.ReadAll(io.LimitReader(file, entry.Size+1))
		var after os.FileInfo
		if read != nil {
			after, statErr = file.Stat()
		}
		closeErr := file.Close()
		if readErr != nil || closeErr != nil || int64(len(contents)) != entry.Size || digestBytes(contents) != entry.SHA256 {
			return fmt.Errorf("retained asset checksum mismatch: %s", entry.Path)
		}
		if read != nil {
			if statErr != nil || !sameAssetObservation(info, after) {
				return fmt.Errorf("retained asset changed during read: %s", entry.Path)
			}
			observed[name] = after
			input.Data = contents
			inputs = append(inputs, input)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	err = fs.WalkDir(root.FS(), "files", func(name string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if name == "files" {
			name = "."
		} else {
			name = strings.TrimPrefix(name, "files/")
		}
		if entry.IsDir() && directories[name] {
			return nil
		}
		if _, exists := files[name]; !entry.IsDir() && entry.Type().IsRegular() && exists {
			return nil
		}
		return fmt.Errorf("undeclared or unsafe retained asset: %s", name)
	})
	if err != nil {
		return err
	}
	if read != nil {
		// Independently verify every payload again before publishing the owned
		// first bytes. Metadata equality is not a portable content version.
		scratch := make([]byte, 32<<10)
		for _, entry := range bundle.Entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.Kind == "directory" {
				continue
			}
			name := path.Join("files", entry.Path)
			if err := noSymlinkComponents(root, name); err != nil {
				return err
			}
			count, digest, err := independentAssetDigest(root, name, entry.Size+1, scratch)
			if err != nil || count != entry.Size || digest != entry.SHA256 {
				return fmt.Errorf("retained asset independent checksum mismatch: %s", entry.Path)
			}
		}
		// A rename, chmod, truncation or write after its content read must not
		// publish stale bytes. All checks use the same opened owned root.
		for name, before := range observed {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := noSymlinkComponents(root, name); err != nil {
				return err
			}
			after, err := root.Lstat(name)
			if err != nil || !sameAssetObservation(before, after) {
				return fmt.Errorf("retained asset changed after read: %s", name)
			}
		}
		after, err := os.Lstat(directory)
		current, rootErr := root.Stat(".")
		if err != nil || rootErr != nil || !sameAssetObservation(info, after) || !sameAssetObservation(info, current) {
			return fmt.Errorf("retained asset storage changed during read")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		read.inputs = inputs
	}
	return nil
}

// independentAssetDigest retains no payload. Both wrappers intentionally hide
// WriterTo/ReaderFrom so the one call-owned scratch buffer bounds every copy.
func independentAssetDigest(root *os.Root, name string, limit int64, scratch []byte) (int64, string, error) {
	file, err := openRegularAsset(root, name)
	if err != nil {
		return 0, "", err
	}
	defer file.Close() // Preserve readRegularAsset close/error behavior.
	digest := sha256.New()
	count, err := io.CopyBuffer(struct{ io.Writer }{digest}, struct{ io.Reader }{io.LimitReader(file, limit)}, scratch)
	return count, hex.EncodeToString(digest.Sum(nil)), err
}

func sameAssetObservation(before, after os.FileInfo) bool {
	if before == nil || after == nil {
		return false
	}
	beforeSec, beforeNS, beforeOK := assetObservationChangeTime(before)
	afterSec, afterNS, afterOK := assetObservationChangeTime(after)
	return beforeOK && afterOK && beforeSec == afterSec && beforeNS == afterNS && os.SameFile(before, after) && before.Mode() == after.Mode() && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

// VerifyAssetBundle validates both the retained manifest and its complete tree.
func (s *SQLiteStore) VerifyAssetBundle(bundle *AssetBundle) error {
	directory, err := s.assetBundleDirectory(bundle)
	if err != nil {
		return err
	}
	return verifyAssetBundleDirectory(directory, bundle)
}

// AssetBundlePath returns only a verified engine-owned materialization.
func (s *SQLiteStore) AssetBundlePath(bundle *AssetBundle) (string, error) {
	directory, err := s.assetBundleDirectory(bundle)
	if err != nil {
		return "", err
	}
	if err = verifyAssetBundleDirectory(directory, bundle); err != nil {
		return "", err
	}
	return filepath.Join(directory, "files"), nil
}

func syncAssetDirectories(directory string) error {
	return filepath.WalkDir(directory, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || !entry.IsDir() {
			return walkErr
		}
		dir, err := os.Open(name)
		if err != nil {
			return err
		}
		return errors.Join(dir.Sync(), dir.Close())
	})
}

// Call only for a newly created private stage, or after the recovery cleanup's
// ownership marker and database-reference checks. Never follow directory links.
func removeOwnedAssetDirectory(directory string, expected fs.FileInfo) error {
	info, err := os.Lstat(directory)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if expected == nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !os.SameFile(info, expected) {
		return fmt.Errorf("owned asset cleanup directory identity changed")
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(opened, expected) {
		return fmt.Errorf("owned asset cleanup directory changed while opening")
	}
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || !entry.IsDir() {
			return walkErr
		}
		before, err := entry.Info()
		if err != nil {
			return err
		}
		dir, err := openAssetFile(root, name)
		if err != nil {
			return err
		}
		info, statErr := dir.Stat()
		if statErr != nil || !info.IsDir() || !os.SameFile(info, before) {
			dir.Close()
			return fmt.Errorf("owned asset cleanup child directory changed")
		}
		return errors.Join(dir.Chmod(0700), dir.Close())
	})
	if err != nil {
		return err
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err = root.RemoveAll(entry.Name()); err != nil {
			return err
		}
	}
	current, err := os.Lstat(directory)
	if err != nil || !os.SameFile(current, expected) {
		return fmt.Errorf("owned asset cleanup directory changed before removal")
	}
	// Remove only the empty outer directory by pathname; recursive removal is
	// anchored to the original descriptor above, even if that path is replaced.
	return os.Remove(directory)
}

// RemoveRetainedAssetOrigin removes one already-retiring origin's owned tree,
// including read-only materializations. The caller journals this removal in the
// existing retention plan before invoking it. Descriptor-relative cleanup never
// follows replaced paths or child symlinks when changing directory permissions.
func (s *SQLiteStore) RemoveRetainedAssetOrigin(ctx context.Context, origin string, owner *ownership.Lock) error {
	if !owner.Holds(s.Dir) || len(origin) != 32 || !hexID(origin) {
		return fmt.Errorf("asset retention requires exclusive owned origin")
	}
	plan, err := s.Retention(ctx, origin)
	if err != nil {
		return err
	}
	directory := filepath.Join(s.Dir, "assets", origin)
	if plan.State != "removing" {
		return fmt.Errorf("asset origin has no active retention removal")
	}
	admitted := false
	for _, removal := range plan.Removals {
		if removal.Kind == "directory" && removal.Path == directory && removal.State == "removing" {
			admitted = true
		}
	}
	if !admitted {
		return fmt.Errorf("asset origin removal is not journaled")
	}
	if _, err := s.RetentionRuns(ctx, origin, owner); err != nil {
		return err
	}
	if err := s.checkAssetAncestors(filepath.Dir(directory)); err != nil {
		return err
	}
	info, err := os.Lstat(directory)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return removeOwnedAssetDirectory(directory, info)
}
