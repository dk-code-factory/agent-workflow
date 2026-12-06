package workflows

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"

	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
)

const nativePlanSnapshotVersion = 2

// The record has its own small bound; source bytes retain MaxHelperBytes and
// MaxAssetPaths unchanged. Neither budget includes an installed SDK runtime.
const maxNativePlanRecordBytes = 2 << 20

// NativePlanBinding is untrusted storage data, never an admission assertion.
// Source and Record are separate owned bundles with independent manifests.
type NativePlanBinding struct {
	Occurrence *AssetBundle `json:"occurrence,omitempty"`
	Version    int          `json:"version"`
	SHA256     string       `json:"sha256"`
	Source     *AssetBundle `json:"source"`
	Record     *AssetBundle `json:"record"`
}

// NativePlanVerifier is a trusted engine integration, obtained from the actual
// configured runner by the later execution gate. Implementations must compare
// actual engine/policy and the complete snapshot against these captured bytes.
// An external report or a claimed successful verification cannot implement it.
// There is deliberately no public successful-verification constructor.
type NativePlanVerifier interface {
	VerifyNativePlan(context.Context, *NativePlanCapture, json.RawMessage, Run, Snapshot) error
}

// NativePlanVerifierFactory prepares the actual engine comparison once per
// family read. The returned verifier remains local to that read and capture.
type NativePlanVerifierFactory interface {
	PrepareNativePlanVerification(context.Context, *NativePlanCapture, json.RawMessage, string) (NativePlanVerifier, error)
}
type NativePlanVerifierFunc func(context.Context, *NativePlanCapture, json.RawMessage, Run, Snapshot) error

func (f NativePlanVerifierFunc) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, r Run, s Snapshot) error {
	return f(ctx, c, raw, r, s)
}

type nativePlanStorageRecord struct {
	Version   int                 `json:"version"`
	Identity  string              `json:"identity"`
	Entry     string              `json:"entry"`
	Selection NativePlanSelection `json:"selection"`
	Engine    json.RawMessage     `json:"engine"`
}

func nativePlanInvalid() error { return fmt.Errorf("invalid_retained_native_plan") }

// Preserve an interrupted pure comparison, but never expose verifier diagnostics
// or turn an independent evidence failure into cancellation because ctx ended.
func nativePlanVerificationError(err error) error {
	if contextfailure.InterruptionOnly(err) {
		return err
	}
	return nativePlanInvalid()
}

func nativePlanMarkers(run *Run, snap Snapshot) error {
	if run.NativePlanSHA == "" && snap.NativePlan == nil && snap.Version != nativePlanSnapshotVersion {
		return nil
	}
	b := snap.NativePlan
	if b == nil || snap.Version != nativePlanSnapshotVersion || b.Version != 1 || len(b.SHA256) != 64 || !hexID(b.SHA256) || run.NativePlanSHA != b.SHA256 || b.Source == nil || b.Record == nil {
		return nativePlanInvalid()
	}
	origin := originID(run, snap)
	if len(origin) != 32 || !hexID(origin) || b.Source.OriginID != origin || b.Record.OriginID != origin || b.Source.ID == b.Record.ID {
		return nativePlanInvalid()
	}
	if b.Occurrence != nil && b.Occurrence.OriginID != origin {
		return nativePlanInvalid()
	}
	return nil
}

// Standard JSON tokenization supplies syntax, duplicate decoded-name and depth
// checks before the separate typed decode. Both implementations consume the
// complete input and reject trailing values before the destination is touched.
func nativePlanStrictJSON(raw []byte, value any) error {
	return nativePlanStrictJSONDepth(raw, value, 64)
}
func nativePlanStrictJSONDepth(raw []byte, value any, maxDepth int) error {
	if err := nativePlanValidateJSON(raw, maxDepth); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	d.DisallowUnknownFields()
	if err := d.Decode(value); err != nil {
		return nativePlanInvalid()
	}
	return nil
}

// Marker detection needs decoded object names, never retained value bytes.
// json.Unmarshal validates the complete input before invoking value callbacks,
// just as it does for RawMessage; discarding a validated value removes only its
// byte copy. Keep the map and EqualFold matching, including null and duplicates.
type nativePlanJSONDiscard struct{}

func (*nativePlanJSONDiscard) UnmarshalJSON([]byte) error { return nil }

func nativePlanJSONField(raw []byte, name string) bool {
	var fields map[string]nativePlanJSONDiscard
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	for field := range fields {
		if strings.EqualFold(field, name) {
			return true
		}
	}
	return false
}

// stageNativePlan only retains bytes. Later activation must obtain and compare
// the actual engine capture first; staging alone grants no execution authority.
func (s *SQLiteStore) stageNativePlan(ctx context.Context, origin, sha, entry string, capture *NativePlanCapture, engine json.RawMessage) (*NativePlanBinding, error) {
	if capture == nil || len(sha) != 64 || !hexID(sha) || len(engine) == 0 || len(engine) > 1<<20 {
		return nil, nativePlanInvalid()
	}
	canonical, err := CanonicalLocalRef(entry)
	if err != nil || canonical != entry {
		return nil, nativePlanInvalid()
	}
	var engineValue any
	if nativePlanStrictJSON(engine, &engineValue) != nil || nativePlanCredentialMaterial(engineValue) {
		return nil, nativePlanInvalid()
	}
	if _, ok := engineValue.(map[string]any); !ok {
		return nil, nativePlanInvalid()
	}
	// Engine bytes belong to its typed canonical codec. Validation must not
	// replace declaration order with generic map-key order.
	record := capture.Record()
	raw, err := json.Marshal(nativePlanStorageRecord{Version: 1, Identity: record.Identity, Entry: entry, Selection: record.Selection, Engine: engine})
	if err != nil || len(raw) > maxNativePlanRecordBytes {
		return nil, nativePlanInvalid()
	}
	inputs := make([]AssetInput, len(record.Sources))
	for i, source := range record.Sources {
		inputs[i] = source.Input
	}
	source, err := s.CaptureAssetBundle(ctx, origin, inputs)
	if err != nil {
		return nil, err
	}
	retained, err := s.CaptureAssetBundle(ctx, origin, []AssetInput{{Path: "native-plan.json", Mode: 0600, Data: raw}})
	if err != nil {
		return nil, err
	}
	return &NativePlanBinding{Version: 1, SHA256: sha, Source: source, Record: retained}, nil
}

func (s *SQLiteStore) linkNativePlan(ctx context.Context, tx *sql.Tx, run *Run, snap Snapshot) error {
	if err := nativePlanMarkers(run, snap); err != nil {
		return err
	}
	if snap.NativePlan == nil {
		return nil
	}
	for _, bundle := range nativePlanBundles(snap.NativePlan) {
		if err := s.VerifyAssetBundle(bundle); err != nil {
			return err
		}
		raw, _ := json.Marshal(bundle)
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO helper_assets(origin_id,id,manifest) VALUES(?,?,?)", bundle.OriginID, bundle.ID, raw); err != nil {
			return err
		}
		var retained []byte
		if err := tx.QueryRowContext(ctx, "SELECT manifest FROM helper_assets WHERE origin_id=? AND id=?", bundle.OriginID, bundle.ID).Scan(&retained); err != nil {
			return err
		}
		if !bytes.Equal(raw, retained) {
			return nativePlanInvalid()
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO run_helper_assets(run_id,asset_origin,asset_id) VALUES(?,?,?)", run.ID, bundle.OriginID, bundle.ID); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) readNativePlanBundle(bundle *AssetBundle) ([]AssetInput, error) {
	return s.readNativePlanBundleContext(context.Background(), bundle)
}

func (s *SQLiteStore) readNativePlanBundleContext(ctx context.Context, bundle *AssetBundle) ([]AssetInput, error) {
	directory, err := s.assetBundleDirectory(bundle)
	if err != nil {
		return nil, nativePlanInvalid()
	}
	before, err := os.Lstat(directory)
	if err != nil {
		return nil, nativePlanInvalid()
	}
	if _, _, supported := assetObservationChangeTime(before); !supported {
		// Without a trustworthy change timestamp, keep the original independent
		// content read and digest. Path/metadata equality alone is not stability.
		return s.readNativePlanBundleLegacyContext(ctx, bundle)
	}
	var read ownedAssetBundleRead
	if err := verifyAssetBundleDirectoryRead(ctx, directory, bundle, &read); err != nil {
		return nil, nativePlanVerificationError(err)
	}
	return read.inputs, nil
}

// This compatibility path is deliberately retained on hosts without a stable
// change-time observation. It never reuses previously verified payload bytes.
func (s *SQLiteStore) readNativePlanBundleLegacyContext(ctx context.Context, bundle *AssetBundle) ([]AssetInput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name, err := s.AssetBundlePath(bundle)
	if err != nil {
		return nil, nativePlanInvalid()
	}
	before, err := os.Lstat(name)
	if err != nil {
		return nil, nativePlanInvalid()
	}
	root, err := os.OpenRoot(name)
	if err != nil {
		return nil, nativePlanInvalid()
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(before, opened) {
		return nil, nativePlanInvalid()
	}
	inputs := make([]AssetInput, 0, len(bundle.Entries))
	for _, entry := range bundle.Entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		input := AssetInput{Path: entry.Path, Mode: fs.FileMode(entry.Mode)}
		if entry.Kind == "directory" {
			input.Mode |= fs.ModeDir
		} else {
			if err := noSymlinkComponents(root, entry.Path); err != nil {
				return nil, nativePlanInvalid()
			}
			input.Data, err = readRegularAsset(root, entry.Path, entry.Size+1)
			if err != nil || int64(len(input.Data)) != entry.Size || digestBytes(input.Data) != entry.SHA256 {
				return nil, nativePlanInvalid()
			}
		}
		inputs = append(inputs, input)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return inputs, nil
}

func (s *SQLiteStore) restoreNativePlan(ctx context.Context, binding *NativePlanBinding) (*NativePlanCapture, nativePlanStorageRecord, error) {
	var record nativePlanStorageRecord
	if binding == nil || binding.Source == nil || binding.Record == nil || len(binding.Record.Entries) != 1 {
		return nil, record, nativePlanInvalid()
	}
	entry := binding.Record.Entries[0]
	if entry.Path != "native-plan.json" || entry.Kind != "file" || entry.Mode != 0600 || entry.Size > maxNativePlanRecordBytes {
		return nil, record, nativePlanInvalid()
	}
	retained, err := s.readNativePlanBundleContext(ctx, binding.Record)
	if err != nil {
		return nil, record, err
	}
	raw := retained[0].Data
	if nativePlanStrictJSON(raw, &record) != nil || record.Version != 1 {
		return nil, record, nativePlanInvalid()
	}
	var engine map[string]any
	if len(record.Engine) > 1<<20 || nativePlanStrictJSON(record.Engine, &engine) != nil || engine == nil || nativePlanCredentialMaterial(engine) {
		return nil, record, nativePlanInvalid()
	}
	canonical, err := json.Marshal(record)
	if err != nil || !bytes.Equal(raw, canonical) {
		return nil, record, nativePlanInvalid()
	}
	inputs, err := s.readNativePlanBundleContext(ctx, binding.Source)
	if err != nil {
		return nil, record, err
	}
	sources := make([]NativePlanSource, len(inputs))
	for i, input := range inputs {
		sources[i] = NativePlanSource{Classification: "nonsecret", Input: input}
	}
	capture, err := RestoreNativePlan(ctx, NativePlanRecord{Version: 1, Identity: record.Identity, Sources: sources, Selection: record.Selection})
	if err != nil {
		return nil, record, nativePlanVerificationError(err)
	}
	return capture, record, nil
}

// loadNativePlanCheckpoint is SELECT/decode only. Decoding cannot activate a
// run: ordinary Load independently verifies the complete retained family.
func (s *SQLiteStore) loadNativePlanCheckpoint(ctx context.Context, id string) (*Run, Snapshot, string, error) {
	return s.loadNativePlanCheckpointRetained(ctx, id, nil)
}

func (s *SQLiteStore) loadNativePlanCheckpointRetained(ctx context.Context, id string, retained **nativePlanRetainedCheckpoint) (*Run, Snapshot, string, error) {
	var b, p []byte
	var generation int64
	var owner, origin string
	if err := s.db.QueryRowContext(ctx, "SELECT record,snapshot,generation,owner,origin_id FROM runs WHERE id=?", id).Scan(&b, &p, &generation, &owner, &origin); err != nil {
		return nil, Snapshot{}, "", err
	}
	run, snap, err := decodeNativePlanCheckpointRetained(b, p, generation, owner, true, retained)
	if err != nil || run.ID != id {
		return nil, snap, "", nativePlanInvalid()
	}
	return run, snap, origin, nil
}

const maxNativePlanHeaderCacheEntries = 4096

type nativePlanHeaderFingerprint struct {
	record   [sha256.Size]byte
	snapshot [sha256.Size]byte
}

type nativePlanHeaderEntry struct {
	fingerprint    nativePlanHeaderFingerprint
	recordMarker   bool
	snapshotMarker bool
}

// Retain only fixed-size digests and the header classification, never payloads
// or a family/verifier result. Every lookup hashes freshly selected row bytes.
// Clearing a full cache changes work only; ordinary families have no size cap.
type nativePlanHeaderCache struct {
	mu      sync.Mutex
	entries map[[sha256.Size]byte]nativePlanHeaderEntry
}

func (c *nativePlanHeaderCache) classify(ctx context.Context, id string, record, snapshot []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	key := sha256.Sum256([]byte(id))
	fingerprint := nativePlanHeaderFingerprint{record: sha256.Sum256(record), snapshot: sha256.Sum256(snapshot)}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	c.mu.Lock()
	entry, found := c.entries[key]
	c.mu.Unlock()
	// Normal checkpoint writes change the record without changing its snapshot.
	// Reuse each header only for its own exact bytes; validate the record first
	// and do not let either component's marker bypass the other's JSON errors.
	if !found || entry.fingerprint.record != fingerprint.record {
		marker, err := nativePlanRecordHasMarkers(record)
		if err != nil {
			return false, err
		}
		entry.recordMarker = marker
	}
	if !found || entry.fingerprint.snapshot != fingerprint.snapshot {
		marker, err := nativePlanSnapshotHasMarkers(snapshot)
		if err != nil {
			return false, err
		}
		entry.snapshotMarker = marker
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if found && entry.fingerprint == fingerprint {
		return entry.recordMarker || entry.snapshotMarker, nil
	}
	entry.fingerprint = fingerprint
	c.mu.Lock()
	if c.entries == nil || len(c.entries) >= maxNativePlanHeaderCacheEntries {
		c.entries = make(map[[sha256.Size]byte]nativePlanHeaderEntry)
	}
	c.entries[key] = entry
	c.mu.Unlock()
	return entry.recordMarker || entry.snapshotMarker, nil
}

func nativePlanRecordHasMarkers(record []byte) (bool, error) {
	var run struct {
		Owner json.RawMessage `json:"native_plan_owner"`
		Plan  json.RawMessage `json:"native_plan_sha"`
	}
	if json.Unmarshal(record, &run) != nil {
		return false, nativePlanInvalid()
	}
	return len(run.Owner) != 0 || len(run.Plan) != 0, nil
}

func nativePlanSnapshotHasMarkers(snapshot []byte) (bool, error) {
	var snap struct {
		Plan    json.RawMessage `json:"native_plan"`
		Version json.RawMessage `json:"version"`
	}
	if json.Unmarshal(snapshot, &snap) != nil {
		return false, nativePlanInvalid()
	}
	version := 0
	// Only the existing bound snapshot version is a marker. Ordinary
	// version/type validation remains the actual consumer's responsibility.
	versionMarker := json.Unmarshal(snap.Version, &version) == nil && version == nativePlanSnapshotVersion
	return len(snap.Plan) != 0 || versionMarker, nil
}

// verifyNativePlan performs only owned reads and the configured engine's pure
// verification. It never queues, restores, claims, invokes a factory or writes.
func (s *SQLiteStore) verifyNativePlan(ctx context.Context, id string, verifier NativePlanVerifier, identityRead ...*helperIdentityFamilyRead) error {
	if len(identityRead) > 1 {
		return nativePlanInvalid()
	}
	statement, err := s.journalStatement(ctx, nativePlanOriginStatement)
	if err != nil {
		return err
	}
	var familyOrigin string
	if err := statement.QueryRowContext(ctx, id).Scan(&familyOrigin); err != nil {
		return err
	}
	if familyOrigin == "" {
		familyOrigin = id
	}
	bound, err := s.nativePlanFamilyHasMarkers(ctx, familyOrigin)
	if err != nil {
		return err
	}
	if !bound {
		// Historical helper cache hits must not materialize every sibling's
		// workflow/results. Independent owned evidence still prevents stripping
		// all checkpoint markers from turning a bound family into legacy data.
		reference, err := s.hasNativePlanReferences(ctx, familyOrigin)
		if err != nil {
			return err
		}
		if !reference {
			return nil
		}
	}
	run, snap, origin, err := s.loadNativePlanCheckpoint(ctx, id)
	if err != nil {
		return err
	}
	root, rootSnap, rootOrigin, err := s.loadNativePlanCheckpoint(ctx, origin)
	rootMissing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !rootMissing {
		return nativePlanVerificationError(err)
	}
	if !rootMissing && rootOrigin != origin {
		return nativePlanInvalid()
	}
	// Restore the existing owned capture once, outside the short classification
	// transaction. Only captured envelopes have runtime child obligations.
	var capture *NativePlanCapture
	var record nativePlanStorageRecord
	if !rootMissing && rootSnap.NativePlan != nil {
		capture, record, err = s.restoreNativePlan(ctx, rootSnap.NativePlan)
		if err != nil {
			return err
		}
	}
	var required *nativePlanRequiredFamily
	if capture != nil && capture.selection.Envelope != nil {
		required = newNativePlanRequiredFamily(origin, rootSnap.NativePlan)
	}
	classification, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer classification.Rollback()
	// Stream historical families without imposing the captured-source count
	// limit. Keep at most the bound subset's IDs until classification is known.
	query := "SELECT id,record,snapshot,generation,owner,origin_id FROM runs WHERE id=? OR origin_id=? ORDER BY rowid"
	arguments := []any{origin, origin}
	if required != nil {
		query, arguments = required.rowQuery()
	}
	rows, err := classification.QueryContext(ctx, query, arguments...)
	if err != nil {
		return err
	}
	var ids []string
	checkpoints := &nativePlanFamilyCheckpointRead{}
	count := 0
	boundFamily := snap.NativePlan != nil || rootSnap.NativePlan != nil
	for rows.Next() {
		var member, memberOwner, memberOrigin string
		var record, snapshot []byte
		var generation int64
		if err := rows.Scan(&member, &record, &snapshot, &generation, &memberOwner, &memberOrigin); err != nil {
			return nativePlanVerificationError(errors.Join(err, rows.Close()))
		}
		var retained *nativePlanRetainedCheckpoint
		r, child, err := decodeNativePlanCheckpointRetained(record, snapshot, generation, memberOwner, true, &retained)
		if err != nil || r.ID != member || memberOrigin != origin {
			rows.Close()
			return nativePlanInvalid()
		}
		if err := ctx.Err(); err != nil {
			return nativePlanVerificationError(errors.Join(err, rows.Close()))
		}
		boundFamily = boundFamily || child.NativePlan != nil
		if required != nil {
			if err := required.observe(r, child); err != nil {
				rows.Close()
				return err
			}
		}
		checkpoints.retain(member, record, snapshot, generation, memberOwner, memberOrigin, retained)
		if len(identityRead) == 1 {
			if identityRead[0] == nil {
				rows.Close()
				return nativePlanInvalid()
			}
			// Share the checkpoint reader's private byte copies, never callback
			// graphs or driver buffers. The identity fence retains no second copy.
			witness, present := checkpoints.entries[member]
			if !present {
				rows.Close()
				return nativePlanInvalid()
			}
			if err := identityRead[0].retain(member, witness.record, witness.snapshot, generation, memberOwner, memberOrigin); err != nil {
				rows.Close()
				return err
			}
		}
		count++
		if len(ids) < MaxHelperFiles {
			ids = append(ids, member)
		}
	}
	err = rows.Err()
	closeErr := rows.Close()
	if err := errors.Join(err, closeErr); err != nil {
		return nativePlanVerificationError(err)
	}
	if required != nil {
		members := map[string]bool{}
		for _, member := range ids {
			members[member] = true
		}
		if err = required.readOrdered(ctx, classification); err != nil {
			return nativePlanVerificationError(err)
		}
		if err = required.checkRequired(members); err != nil {
			return err
		}
		if err = required.checkLinks(ctx, classification, members); err != nil {
			return nativePlanVerificationError(err)
		}
	}
	if err = classification.Commit(); err != nil {
		return err
	}
	if !boundFamily {
		// Delete(root) is permitted for a terminal ordinary run even when its
		// ordinary children remain. Independent retained evidence still rejects
		// a stripped bound family, including one whose root is missing.
		boundReference, err := s.hasNativePlanReferences(ctx, origin)
		if err != nil {
			return nativePlanVerificationError(err)
		}
		if boundReference {
			return nativePlanInvalid()
		}
		return nil
	}
	if rootMissing || count > MaxHelperFiles {
		return nativePlanInvalid()
	}
	if verifier == nil || rootSnap.NativePlan == nil || root.NativePlanSHA != run.NativePlanSHA || rootSnap.ReusableInvocation != nil {
		return nativePlanInvalid()
	}
	if capture.selection.Envelope != nil {
		if len(identityRead) == 1 {
			identityRead[0].required = required
		}
		return s.verifyNativePlanEnvelopeFamily(ctx, id, origin, ids, *root, rootSnap, capture, record, verifier, checkpoints, required, identityRead...)
	}
	closure, err := nativePlanClosure(ctx, capture.files, record.Entry, newNativePlanValidation(ctx))
	if err != nil {
		return nativePlanVerificationError(err)
	}
	if root.WorkflowRef != record.Entry {
		return nativePlanInvalid()
	}
	plan, err := capture.Inspect(ctx, record.Entry)
	if err != nil {
		return nativePlanVerificationError(err)
	}
	for _, task := range plan.Tasks {
		if task.Reason != "" {
			return nativePlanInvalid()
		}
	}
	known := map[string]bool{}
	for _, id := range ids {
		known[id] = true
	}
	callIDs := make([]string, len(plan.calls))
	callInputs := map[string]map[string]any{}
	callEdges := map[string]reusableInvocation{}
	for i, call := range plan.calls {
		callIDs[i] = origin
		if call.parent >= 0 {
			callIDs[i] = reusableChildID(callIDs[call.parent], call.job, initialJobIteration)
		}
		if call.parent >= 0 {
			callEdges[callIDs[i]] = reusableInvocation{ParentRunID: callIDs[call.parent], JobID: call.job, Iteration: initialJobIteration}
		}
		callInputs[callIDs[i]] = call.inputs
		if len(call.inputs) == 0 {
			callInputs[callIDs[i]] = nil
		}
		if known[callIDs[i]] {
			continue
		}
		var storedOrigin string
		lookup := s.db.QueryRowContext(ctx, "SELECT origin_id FROM runs WHERE id=?", callIDs[i]).Scan(&storedOrigin)
		if lookup == sql.ErrNoRows {
			continue
		}
		if lookup != nil {
			return nativePlanVerificationError(lookup)
		}
		if storedOrigin != origin {
			return nativePlanInvalid()
		}
		ids = append(ids, callIDs[i])
		known[callIDs[i]] = true
	}
	if factory, ok := verifier.(NativePlanVerifierFactory); ok {
		verifier, err = factory.PrepareNativePlanVerification(ctx, capture, bytes.Clone(record.Engine), origin)
		if err != nil {
			return nativePlanVerificationError(err)
		}
		if verifier == nil {
			return nativePlanInvalid()
		}
	}
	type checkpoint struct {
		run  *Run
		snap Snapshot
	}
	members := map[string]checkpoint{}
	for _, member := range ids {
		r, snap, memberOrigin, err := s.loadNativePlanCheckpoint(ctx, member)
		if err != nil {
			return nativePlanVerificationError(err)
		}
		if memberOrigin != origin || r.NativePlanSHA != root.NativePlanSHA || actionHash(snap.NativePlan) != actionHash(rootSnap.NativePlan) || nativeString(snap.Metadata, "origin_run_id") != origin {
			return nativePlanInvalid()
		}
		for _, bundle := range []*AssetBundle{rootSnap.NativePlan.Source, rootSnap.NativePlan.Record} {
			var raw []byte
			if err := s.db.QueryRowContext(ctx, `SELECT a.manifest FROM helper_assets a JOIN run_helper_assets r ON r.asset_origin=a.origin_id AND r.asset_id=a.id WHERE r.run_id=? AND a.origin_id=? AND a.id=?`, member, origin, bundle.ID).Scan(&raw); err != nil {
				return nativePlanVerificationError(err)
			}
			expected, _ := json.Marshal(bundle)
			if !bytes.Equal(raw, expected) {
				return nativePlanInvalid()
			}
		}
		// Retain only the source-matched ancestry header; even a corrupt
		// family's definitions, results or metadata cannot accumulate here.
		// Complete engine comparison follows validation of ALL owned links.
		inputs, knownCall := callInputs[member]
		if !knownCall || !JSONValuesEqual(inputs, snap.Inputs) {
			return nativePlanInvalid()
		}
		members[member] = checkpoint{&Run{ID: r.ID, WorkflowRef: r.WorkflowRef}, Snapshot{Inputs: inputs, ReusableInvocation: snap.ReusableInvocation}}
	}
	if _, ok := members[id]; !ok {
		return nativePlanInvalid()
	}
	for _, member := range ids {
		c := members[member]
		if err := ctx.Err(); err != nil {
			return err
		}
		var expected map[string]any
		if member == origin {
			// snapshotFor retains supplied inputs; defaults belong only to the
			// execution expression context, not the stored request identity.
			expected = record.Selection.Inputs
			// The bounded source inspection already resolved root defaults.
		} else {
			call := c.snap.ReusableInvocation
			if call == nil || call.Iteration != initialJobIteration {
				return nativePlanInvalid()
			}
			parent, ok := members[call.ParentRunID]
			if !ok || closure[parent.run.WorkflowRef] == nil {
				return nativePlanInvalid()
			}
			job, ok := closure[parent.run.WorkflowRef].Jobs[call.JobID]
			ref, refErr := CanonicalLocalRef(job.Uses)
			if !ok || refErr != nil || ref != c.run.WorkflowRef || job.If != "" || job.ForEach != nil || job.Repeat != nil || job.Secrets != nil || closure[ref] == nil {
				return nativePlanInvalid()
			}
			// Inspection already rendered and resolved this exact source edge
			// under one allowance across the entire call tree. Reusing its
			// supplied inputs avoids repeating construction for every ancestor.
			edge, known := callEdges[member]
			if !known || edge.ParentRunID != call.ParentRunID || edge.JobID != call.JobID || edge.Iteration != call.Iteration {
				return nativePlanInvalid()
			}
			expected = callInputs[member]
			seen := map[string]bool{member: true}
			for ancestor := call.ParentRunID; ancestor != origin; {
				p, ok := members[ancestor]
				if !ok || seen[ancestor] || len(seen) > maxReusableWorkflowDepth || p.snap.ReusableInvocation == nil {
					return nativePlanInvalid()
				}
				seen[ancestor] = true
				ancestor = p.snap.ReusableInvocation.ParentRunID
			}
		}
		// Snapshot.Inputs has omitempty: both nil and an empty supplied map
		// are stored without the field and decode to nil. Nonempty inputs
		// retain exact JSON value equality, including precise numbers.
		if len(expected) == 0 {
			expected = nil
		}
		if !JSONValuesEqual(expected, c.snap.Inputs) {
			return nativePlanInvalid()
		}
		fullRun, full, _, loadErr := s.loadNativePlanCheckpoint(ctx, member)
		if loadErr != nil {
			return nativePlanVerificationError(loadErr)
		}
		if err := verifier.VerifyNativePlan(ctx, capture, bytes.Clone(record.Engine), *fullRun, full); err != nil {
			return nativePlanVerificationError(err)
		}
	}
	return nil
}

// The configured verifier is a process-owned engine object, not storage data.
// Installation is once per store lifetime; requests cannot replace its policy.
func (s *SQLiteStore) configureNativePlanVerifier(verifier NativePlanVerifier) {
	s.nativePlanMu.Lock()
	defer s.nativePlanMu.Unlock()
	if s.nativePlanEngine == nil {
		s.nativePlanEngine = verifier
	}
}

func (s *SQLiteStore) nativePlanVerifier() NativePlanVerifier {
	s.nativePlanMu.RLock()
	defer s.nativePlanMu.RUnlock()
	return s.nativePlanEngine
}

func (s *SQLiteStore) hasNativePlanReferences(ctx context.Context, origin string) (bool, error) {
	return s.hasNativePlanReferencesAt(ctx, s.db, origin)
}

func (s *SQLiteStore) hasNativePlanReferencesAt(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, origin string) (bool, error) {
	// Deduplicate small asset keys before joining the manifests shared by many
	// descendants. Keep the final manifest DISTINCT and read current links.
	rows, err := s.journalRows(ctx, queryer, nativePlanReferencesStatement, origin, origin)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return false, nativePlanVerificationError(err)
		}
		var bundle AssetBundle
		if json.Unmarshal(raw, &bundle) != nil {
			return false, nativePlanInvalid()
		}
		if len(bundle.Entries) == 1 && bundle.Entries[0].Path == "native-plan.json" && bundle.Entries[0].Mode == 0600 {
			entries, readErr := s.readNativePlanBundleContext(ctx, &bundle)
			if readErr != nil {
				return false, nativePlanVerificationError(readErr)
			}
			var fields map[string]json.RawMessage
			if len(entries) == 1 && json.Unmarshal(entries[0].Data, &fields) == nil && fields["identity"] != nil && fields["entry"] != nil && fields["selection"] != nil && fields["engine"] != nil {
				return true, nil
			}
			// A genuine historical helper may use this filename; a filename
			// alone is not a native-plan marker or a new reserved path.
		}
	}
	return false, rows.Err()
}

func (s *SQLiteStore) verifyAllNativePlans(ctx context.Context) error {
	cursor := ""
	for {
		// Verify through an existing representative, not an origin row that a
		// supported ordinary Delete may already have removed.
		rows, err := s.db.QueryContext(ctx, "SELECT CASE WHEN origin_id='' THEN id ELSE origin_id END AS origin,min(id) FROM runs WHERE CASE WHEN origin_id='' THEN id ELSE origin_id END > ? GROUP BY origin ORDER BY origin LIMIT 64", cursor)
		if err != nil {
			return err
		}
		type family struct{ origin, member string }
		var families []family
		for rows.Next() {
			var f family
			if err := rows.Scan(&f.origin, &f.member); err != nil {
				return nativePlanVerificationError(errors.Join(err, rows.Close()))
			}
			families = append(families, f)
		}
		err = rows.Err()
		closeErr := rows.Close()
		if err := errors.Join(err, closeErr); err != nil {
			return nativePlanVerificationError(err)
		}
		if len(families) == 0 {
			return nil
		}
		for _, f := range families {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := s.verifyNativePlan(ctx, f.member, s.nativePlanVerifier()); err != nil {
				return err
			}
		}
		cursor = families[len(families)-1].origin
	}
}
