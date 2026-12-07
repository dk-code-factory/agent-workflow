package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"reflect"
	"sort"
	"strings"
)

// An occurrence witness is created only after engine source admission and
// ordinary runtime preflight. Its independent owned asset binds the actual
// nonsecret snapshot, including runtime-derived identities and branch inputs.
// It cannot be supplied through RunRequest or a public inspection report.
func nativePlanOccurrenceBytes(run Run, snap Snapshot) ([]byte, error) {
	return nativePlanOccurrenceBytesCanonical(run, snap, nil)
}

func nativePlanOccurrenceBytesCanonical(run Run, snap Snapshot, canonical *nativeSnapshotDefinitions) ([]byte, error) {
	return nativePlanOccurrenceBytesWeighted(run, snap, canonical, nil)
}

func nativePlanOccurrenceBytesWeighted(run Run, snap Snapshot, canonical *nativeSnapshotDefinitions, weight *nativeSnapshotWeightDebit) ([]byte, error) {
	return nativePlanOccurrenceBytesRetained(run, snap, canonical, weight, nil)
}

func nativePlanOccurrenceBytesRetained(run Run, snap Snapshot, canonical *nativeSnapshotDefinitions, weight *nativeSnapshotWeightDebit, encoded *nativeSnapshotEncoding) ([]byte, error) {
	snap.NativePlan = nil
	snap.RequiredSecrets = append([]string(nil), snap.RequiredSecrets...)
	sort.Strings(snap.RequiredSecrets)
	var snapshotSHA string
	if canonical == nil {
		raw, err := json.Marshal(snap)
		if err != nil {
			return nil, err
		}
		snapshotSHA = digestBytes(raw)
	} else {
		wire, err := snap.nativeJSONRetainedWire(canonical, weight, encoded)
		if err != nil {
			return nil, err
		}
		snapshotSHA = wire.digest()
	}
	return json.Marshal(struct {
		RunID          string `json:"run_id"`
		OriginID       string `json:"origin_id"`
		Workflow       string `json:"workflow"`
		SnapshotSHA256 string `json:"snapshot_sha256"`
	}{run.ID, run.OriginID, run.WorkflowRef, snapshotSHA})
}

func verifyNativePlanOccurrenceWitness(run Run, snap Snapshot) error {
	return verifyNativePlanOccurrenceWitnessCanonical(run, snap, nil)
}

func verifyNativePlanOccurrenceWitnessCanonical(run Run, snap Snapshot, canonical *nativeSnapshotDefinitions) error {
	return verifyNativePlanOccurrenceWitnessWeighted(run, snap, canonical, nil)
}

func verifyNativePlanOccurrenceWitnessWeighted(run Run, snap Snapshot, canonical *nativeSnapshotDefinitions, weight *nativeSnapshotWeightDebit) error {
	return verifyNativePlanOccurrenceWitnessRetained(run, snap, canonical, weight, nil)
}

func verifyNativePlanOccurrenceWitnessRetained(run Run, snap Snapshot, canonical *nativeSnapshotDefinitions, weight *nativeSnapshotWeightDebit, encoded *nativeSnapshotEncoding) error {
	if snap.NativePlan == nil || snap.NativePlan.Occurrence == nil {
		return nativePlanInvalid()
	}
	b := snap.NativePlan.Occurrence
	if b.OriginID != run.OriginID || len(b.Entries) != 1 || b.Entries[0].Path != "native-occurrence.json" || b.Entries[0].Kind != "file" {
		return nativePlanInvalid()
	}
	raw, err := nativePlanOccurrenceBytesRetained(run, snap, canonical, weight, encoded)
	if err != nil || b.Entries[0].SHA256 != digestBytes(raw) || b.Entries[0].Size != int64(len(raw)) {
		return nativePlanInvalid()
	}
	return nil
}

func (e *Executor) stageNativePlanOccurrence(ctx context.Context, run Run, snap *Snapshot) error {
	if e.nativePlan == nil || e.nativePlan.Capture.selection.Envelope == nil {
		return nil
	}
	if snap.NativePlan == nil {
		return nativePlanInvalid()
	}
	// Existing occurrences retain their original witness on resume/retry.
	if snap.NativePlan.Occurrence != nil {
		return verifyNativePlanOccurrenceWitness(run, *snap)
	}
	engine, ok := e.Agents.(NativePlanEngine)
	if !ok {
		return nativePlanInvalid()
	}
	controls, _, _, err := engine.NativePlanControls(ctx, e.nativePlan.Capture, e.nativePlan.Engine)
	if err != nil {
		return err
	}
	if err = e.nativePlan.Capture.verifyEnvelopeSources(ctx, e.nativePlan.Entry, run, *snap, controls); err != nil {
		return err
	}
	raw, err := nativePlanOccurrenceBytes(run, *snap)
	if err != nil || len(raw) > maxNativeSnapshotBytes {
		return nativePlanInvalid()
	}
	store := invocationStore(e.Store)
	if store == nil {
		return nativePlanInvalid()
	}
	witness, err := store.CaptureAssetBundle(ctx, run.OriginID, []AssetInput{{Path: "native-occurrence.json", Mode: 0600, Data: raw}})
	if err != nil {
		return err
	}
	binding := *snap.NativePlan
	binding.Occurrence = witness
	snap.NativePlan = &binding
	return nil
}

// VerifyEnvelopeSnapshot rechecks the immutable source graph and actual
// occurrence witness. This is one comparison for the actual engine verifier;
// it neither initializes runtime state nor grants execution authority.
func (c *NativePlanCapture) VerifyEnvelopeSnapshot(ctx context.Context, entry string, run Run, snap Snapshot, controls NativePlanStructuralControls) error {
	verifier, err := c.PrepareEnvelopeSnapshotVerification(ctx, entry, run.OriginID, controls)
	if err != nil {
		return err
	}
	return verifier.Verify(ctx, run, snap)
}

// NativePlanEnvelopeSnapshotVerifier retains one immutable source projection
// for one actual engine verification pass. It grants no effect authority and
// never retains successful member results across independent store reads.
type NativePlanEnvelopeSnapshotVerifier struct {
	capture       *NativePlanCapture
	entry, origin string
	expected      map[string]*Workflow
	definitions   any
	helperFiles   map[string][]HelperFile
}

// PrepareEnvelopeSnapshotVerification derives shared source comparison state
// once. The actual engine still checks its own identity, roles and execution
// policy for every member; owned asset/journal verification remains separate.
func (c *NativePlanCapture) PrepareEnvelopeSnapshotVerification(ctx context.Context, entry, origin string, controls NativePlanStructuralControls) (*NativePlanEnvelopeSnapshotVerifier, error) {
	if c == nil || c.selection.Envelope == nil || len(origin) != 32 || !hexID(origin) {
		return nil, nativePlanInvalid()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	_, inputs, err := c.executionInspection(ctx, entry)
	if err != nil {
		return nil, err
	}
	expected, _, err := c.executionProjectionWithInputs(ctx, entry, origin, controls, inputs)
	if err != nil {
		return nil, err
	}
	definitions, err := normalizeEnvelopeDefinitions(ctx, expected)
	if err != nil {
		return nil, err
	}
	files := map[string][]HelperFile{}
	for ref, w := range expected {
		capture := func(declarations []string) error {
			if len(declarations) == 0 {
				return nil
			}
			key := actionHash([]any{ref, declarations})
			if _, ok := files[key]; ok {
				return nil
			}
			entries, err := c.capturedHelperFiles(ref, declarations)
			if err != nil {
				return err
			}
			files[key] = entries
			return ctx.Err()
		}
		for _, job := range w.Jobs {
			if job.Container != nil {
				if err := capture(job.Container.Files); err != nil {
					return nil, err
				}
			}
			for _, step := range lifecycleSteps(job.Steps) {
				if isDockerStep(step) {
					if err := capture(step.Files); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return &NativePlanEnvelopeSnapshotVerifier{capture: c, entry: entry, origin: origin, expected: expected, definitions: definitions, helperFiles: files}, nil
}

func (v *NativePlanEnvelopeSnapshotVerifier) Verify(ctx context.Context, run Run, snap Snapshot) error {
	if v == nil {
		return nativePlanInvalid()
	}
	if err := verifyNativePlanOccurrenceWitness(run, snap); err != nil {
		return err
	}
	return v.verifySources(ctx, run, snap)
}

// VerifyAdmission is the source-only initial comparison. A fresh root has no
// retained asset authority yet; it cannot be used in place of Verify on Load.
// The actual engine must separately bind its identity, role and execution policy.
func (v *NativePlanEnvelopeSnapshotVerifier) VerifyAdmission(ctx context.Context, run Run, snap Snapshot) error {
	if v == nil || run.ID != v.origin || run.OriginID != v.origin || snap.NativePlan == nil || snap.NativePlan.Source != nil || snap.NativePlan.Record != nil || snap.NativePlan.Occurrence != nil {
		return nativePlanInvalid()
	}
	return v.verifySources(ctx, run, snap)
}

// normalizeEnvelopeDefinitions removes only fields produced by ordinary
// runtime admission. Their exact values remain independently bound by the
// occurrence witness and verified by existing container/helper recovery gates.
func normalizeEnvelopeDefinitions(ctx context.Context, all map[string]*Workflow) (any, error) {
	defs, err := compactNativeDefinitions(ctx, all)
	if err != nil {
		return nil, err
	}
	detached, err := defs.hydrate()
	if err != nil {
		return nil, err
	}
	for _, w := range detached {
		for id, j := range w.Jobs {
			if j.Container != nil {
				copy := *j.Container
				copy.Implementation = nil
				j.Container = &copy
			}
			j.Steps, err = mapSteps(j.Steps, "", func(s Step) (Step, error) { s.ContainerImplementation = nil; return s, nil })
			if err != nil {
				return nil, err
			}
			w.Jobs[id] = j
		}
	}
	return compactNativeDefinitions(ctx, detached)
}

func (c *NativePlanCapture) verifyEnvelopeSources(ctx context.Context, entry string, run Run, snap Snapshot, controls NativePlanStructuralControls) error {
	verifier, err := c.PrepareEnvelopeSnapshotVerification(ctx, entry, run.OriginID, controls)
	if err != nil {
		return err
	}
	return verifier.verifySources(ctx, run, snap)
}

func (v *NativePlanEnvelopeSnapshotVerifier) verifySources(ctx context.Context, run Run, snap Snapshot) error {
	return v.verifySourcesCanonical(ctx, run, snap, nil)
}

func (v *NativePlanEnvelopeSnapshotVerifier) verifySourcesCanonical(ctx context.Context, run Run, snap Snapshot, canonical *nativeSnapshotDefinitions) error {
	return v.verifySourcesRetained(ctx, run, snap, canonical, nil)
}

func (v *NativePlanEnvelopeSnapshotVerifier) verifySourcesRetained(ctx context.Context, run Run, snap Snapshot, canonical *nativeSnapshotDefinitions, family *nativePlanFamilyComparison) error {
	if v == nil || run.OriginID != v.origin || nativeString(snap.Metadata, "origin_run_id") != v.origin || v.expected[run.WorkflowRef] == nil {
		return nativePlanInvalid()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c, entry, expected := v.capture, v.entry, v.expected
	var b any
	var err error
	if canonical == nil {
		b, err = normalizeEnvelopeDefinitions(ctx, snap.Definitions)
	} else {
		b, err = normalizeRetainedEnvelopeDefinitions(ctx, snap.Definitions)
	}
	if err != nil {
		return nativePlanVerificationError(err)
	}
	equal := false
	if canonical != nil {
		equal = family.equalProjection(v, b)
	} else {
		equal = family.equal(v.definitions, b)
	}
	if !equal {
		return nativePlanInvalid()
	}
	hashes, err := nativeSnapshotHashes(snap.Definitions)
	if err != nil {
		return err
	}
	if snap.Package != nil && snap.Package.Dispatch != nil {
		hashes[DispatchSnapshotHashKey] = actionHash(snap.Package)
	}
	if !reflect.DeepEqual(hashes, snap.Hashes) {
		return nativePlanInvalid()
	}
	env := c.selection.Envelope
	parallel, capacityErr := c.ExecutionCapacity()
	if capacityErr != nil || !JSONValuesEqual(env.SecretRefs, snap.SecretRefs) || snap.Parallel != parallel || len(snap.Event) != 0 {
		return nativePlanInvalid()
	}
	if run.ID == run.OriginID {
		if run.WorkflowRef != entry || snap.ReusableInvocation != nil || !(len(c.selection.Inputs) == 0 && len(snap.Inputs) == 0 || JSONValuesEqual(c.selection.Inputs, snap.Inputs)) || snap.RequestID != env.RequestID {
			return nativePlanInvalid()
		}
	} else if snap.RequestID != "" {
		return nativePlanInvalid()
	}
	if p := env.Package; p != nil {
		if !SamePackage(&p.Binding, snap.Package) {
			return nativePlanInvalid()
		}
	} else if snap.Package != nil {
		return nativePlanInvalid()
	}
	for name, contract := range env.ApplicationActions {
		if !JSONValuesEqual(contract, snap.ActionContracts[name]) {
			return nativePlanInvalid()
		}
	}
	// Container contract identities derive from the admitted implementation and
	// authored protocol/schema. Ambient action registries confer no extra scope.
	expectedContracts := map[string]ActionContract{}
	for name, contract := range env.ApplicationActions {
		expectedContracts[name] = contract
	}
	for ref, w := range snap.Definitions {
		for job, j := range w.Jobs {
			for _, step := range lifecycleSteps(j.Steps) {
				if step.Protocol != ContainerActionV1 {
					continue
				}
				name := containerActionName(ref, job, step.ID)
				actual, ok := snap.ActionContracts[name]
				if !ok {
					if snap.NativePlan.Occurrence == nil {
						continue
					}
					return nativePlanInvalid()
				}
				in, _, err := resolveContainerSchema(w, step.InputSchema)
				if err != nil {
					return err
				}
				out, _, err := resolveContainerSchema(w, step.OutputSchema)
				if err != nil {
					return err
				}
				if actual.Name != name || actual.Effect != step.Effect || !JSONValuesEqual(actual.InputSchema, in) || !JSONValuesEqual(actual.OutputSchema, out) {
					return nativePlanInvalid()
				}
				copy := actual
				copy.Fingerprint = ""
				if actionHash(copy) != actual.Fingerprint {
					return nativePlanInvalid()
				}
				expectedContracts[name] = actual
			}
		}
	}
	// Before runtime preflight, pure source comparison has no derived helper
	// contracts. Once a witness is present every declared helper is mandatory.
	if snap.NativePlan.Occurrence != nil && !(len(expectedContracts) == 0 && len(snap.ActionContracts) == 0 || JSONValuesEqual(expectedContracts, snap.ActionContracts)) {
		return nativePlanInvalid()
	}
	for _, name := range snap.RequiredSecrets {
		if _, ok := env.SecretRefs[name]; !ok {
			if root, ok := snap.CredentialAliases[name]; !ok || env.SecretRefs[root] == "" {
				return nativePlanInvalid()
			}
		}
	}
	for _, name := range snap.CredentialAliases {
		if _, ok := env.SecretRefs[name]; !ok {
			return nativePlanInvalid()
		}
	}
	// Every actual supplied input passes the same type/default checks. Secret
	// values are absent; only declared names participate in structural admission.
	m := newNativePlanInputMaterialization(ctx)
	m.allowSecretRefs = true
	resolved, err := m.resolveInputs(expected[run.WorkflowRef].On.WorkflowCall, snap.Inputs)
	if err != nil {
		return nativePlanVerificationError(err)
	}
	if nativePlanCredentialMaterial(resolved) {
		return nativePlanInvalid()
	}
	return v.verifyHelpers(ctx, snap.Definitions)
}

func (c *NativePlanCapture) capturedHelperFiles(ref string, declarations []string) ([]HelperFile, error) {
	files := map[string]HelperFile{}
	for _, declaration := range declarations {
		base, err := assetPath(path.Join(path.Dir(ref), declaration))
		if err != nil {
			return nil, err
		}
		found := false
		for name, data := range c.files {
			if name != base && !strings.HasPrefix(name, strings.TrimSuffix(base, "/")+"/") {
				continue
			}
			found = true
			var mode fs.FileMode
			for _, source := range c.sources {
				if source.Input.Path == name {
					mode = source.Input.Mode
					break
				}
			}
			if mode.IsDir() {
				continue
			}
			relative := strings.TrimPrefix(name, strings.TrimSuffix(path.Dir(ref), "/")+"/")
			if path.Dir(ref) == "." {
				relative = name
			}
			effective := uint32(0444)
			if mode&0111 != 0 {
				effective = 0555
			}
			files[relative] = HelperFile{Path: relative, Mode: effective, Size: int64(len(data)), SHA256: digestBytes(data)}
		}
		if !found {
			return nil, fmt.Errorf("missing_helper_source")
		}
	}
	names := nativePlanKeys(files)
	out := make([]HelperFile, 0, len(names))
	for _, name := range names {
		out = append(out, files[name])
	}
	return out, nil
}

func (v *NativePlanEnvelopeSnapshotVerifier) verifyHelpers(ctx context.Context, all map[string]*Workflow) error {
	for ref, w := range all {
		for _, j := range w.Jobs {
			check := func(p *ContainerImplementation, declarations []string) error {
				if p == nil {
					return nil
				} // Boundary implementations admit declarations themselves.
				if p.ContractVersion < 1 || p.Image.ID == "" || p.Selection.Transport == "" {
					return nativePlanInvalid()
				}
				if len(declarations) > 0 {
					files, ok := v.helperFiles[actionHash([]any{ref, declarations})]
					if !ok || p.Bundle == nil || p.Bundle.OriginID != v.origin || p.Bundle.ID != actionHash(files) {
						return nativePlanInvalid()
					}
					actual := append([]HelperFile(nil), p.Bundle.Files...)
					sort.Slice(actual, func(i, j int) bool { return actual[i].Path < actual[j].Path })
					if !reflect.DeepEqual(files, actual) {
						return nativePlanInvalid()
					}
				}
				return ctx.Err()
			}
			if j.Container != nil {
				if err := check(j.Container.Implementation, j.Container.Files); err != nil {
					return err
				}
			}
			for _, s := range lifecycleSteps(j.Steps) {
				if isDockerStep(s) {
					if err := check(s.ContainerImplementation, s.Files); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func nativePlanBundles(b *NativePlanBinding) []*AssetBundle {
	bundles := []*AssetBundle{b.Source, b.Record}
	if b.Occurrence != nil {
		bundles = append(bundles, b.Occurrence)
	}
	return bundles
}

// Envelope families have runtime-created child coordinates. Validate each
// independent witness, exact root capture links and original ancestry before
// allowing any family member to activate. No branch is synthesized by reads.
func (s *SQLiteStore) verifyNativePlanEnvelopeFamily(ctx context.Context, id, origin string, ids []string, root Run, rootSnap Snapshot, c *NativePlanCapture, record nativePlanStorageRecord, verifier NativePlanVerifier, checkpoints *nativePlanFamilyCheckpointRead, required *nativePlanRequiredFamily, identityRead ...*helperIdentityFamilyRead) error {
	if len(identityRead) > 1 || len(identityRead) == 1 && (identityRead[0] == nil || identityRead[0].origin != origin) {
		return nativePlanInvalid()
	}
	closure, err := nativePlanClosure(ctx, c.files, record.Entry, newNativePlanValidation(ctx))
	if err != nil {
		return nativePlanVerificationError(err)
	}
	if root.WorkflowRef != record.Entry {
		return nativePlanInvalid()
	}
	if factory, ok := verifier.(NativePlanVerifierFactory); ok {
		verifier, err = factory.PrepareNativePlanVerification(ctx, c, record.Engine, origin)
		if err != nil {
			return nativePlanVerificationError(err)
		}
		if verifier == nil {
			return nativePlanInvalid()
		}
	}
	type header struct {
		ref        string
		edge       *reusableInvocation
		validation string
		inputs     map[string]any
	}
	members := map[string]header{}
	// Even a custom factory may return a shared prepared verifier. Comparison
	// state belongs to this family call, never that verifier or a later Load.
	family := nativePlanFamilyComparison{}
	for _, member := range ids {
		var retained *nativePlanRetainedCheckpoint
		r, snap, actualOrigin, err := s.loadNativePlanFamilyCheckpoint(ctx, member, checkpoints, &retained)
		if err != nil {
			return nativePlanVerificationError(err)
		}
		if actualOrigin != origin || r.NativePlanSHA != root.NativePlanSHA || snap.NativePlan == nil || snap.NativePlan.Occurrence == nil || actionHash(snap.NativePlan.Source) != actionHash(rootSnap.NativePlan.Source) || actionHash(snap.NativePlan.Record) != actionHash(rootSnap.NativePlan.Record) || snap.NativePlan.SHA256 != rootSnap.NativePlan.SHA256 {
			return nativePlanInvalid()
		}
		for _, bundle := range nativePlanBundles(snap.NativePlan) {
			if err := ctx.Err(); err != nil {
				return err
			}
			var raw []byte
			if err := s.db.QueryRowContext(ctx, `SELECT a.manifest FROM helper_assets a JOIN run_helper_assets r ON r.asset_origin=a.origin_id AND r.asset_id=a.id WHERE r.run_id=? AND a.origin_id=? AND a.id=?`, member, origin, bundle.ID).Scan(&raw); err != nil {
				return nativePlanVerificationError(err)
			}
			expected, _ := json.Marshal(bundle)
			if string(raw) != string(expected) {
				return nativePlanInvalid()
			}
			// restoreNativePlan freshly verified and read the shared Source and
			// Record trees before entering this family comparison. Exact descriptor
			// equality above and each member's independent journal link still apply;
			// only the physical occurrence has distinct bytes to verify here. No
			// verification result survives this Load.
			if bundle == snap.NativePlan.Occurrence && s.VerifyAssetBundle(bundle) != nil {
				return nativePlanInvalid()
			}
		}
		if len(identityRead) == 1 {
			if err := identityRead[0].observe(*r, snap); err != nil {
				return err
			}
		}
		if retained != nil {
			retained.family = &family
		}
		if err := verifyNativePlanRetained(ctx, verifier, c, record.Engine, *r, snap, retained); err != nil {
			return nativePlanVerificationError(err)
		}
		members[member] = header{ref: r.WorkflowRef, edge: snap.ReusableInvocation, validation: nativeString(snap.Metadata, "native_plan_validation_of"), inputs: snap.Inputs}
	}
	if _, ok := members[id]; !ok {
		return nativePlanInvalid()
	}
	ordered := map[string]bool{}
	for member, h := range members {
		if member != origin && h.edge == nil && h.validation == "" {
			ordered[member] = true
		}
	}
	// Read each pertinent parent/job journal once, using its primary-key prefix.
	// Child identities never justify a scan of unrelated retained families.
	admissions := map[string]nativePlanOrderedAdmission{}
	if len(ordered) != 0 {
		for parentID, parent := range members {
			if closure[parent.ref] == nil {
				return nativePlanInvalid()
			}
			for jobID, job := range closure[parent.ref].Jobs {
				if job.ForEach != nil {
					if err := s.nativePlanOrderedAdmissions(ctx, parentID, jobID, ordered, admissions); err != nil {
						return nativePlanVerificationError(err)
					}
				}
			}
		}
	}
	parents := map[string]string{}
	for member, h := range members {
		if member == origin {
			if h.edge != nil || h.validation != "" {
				return nativePlanInvalid()
			}
			continue
		}
		if h.validation != "" {
			parent, ok := members[h.validation]
			if !ok || h.edge != nil || h.validation != origin || parent.ref != h.ref || !JSONValuesEqual(parent.inputs, h.inputs) {
				return nativePlanInvalid()
			}
			parents[member] = h.validation
			continue
		}
		if edge := h.edge; edge != nil {
			if reusableChildID(edge.ParentRunID, edge.JobID, edge.Iteration) != member {
				return nativePlanInvalid()
			}
			parent, ok := members[edge.ParentRunID]
			if !ok || closure[parent.ref] == nil {
				return nativePlanInvalid()
			}
			job, ok := closure[parent.ref].Jobs[edge.JobID]
			ref, err := CanonicalLocalRef(job.Uses)
			if !ok || err != nil || ref != h.ref || job.ForEach != nil {
				return nativePlanInvalid()
			}
			parents[member] = edge.ParentRunID
			continue
		}
		// Ordered item admission commits before a physical child is created.
		// Require its exact independent journal record and immutable plan input;
		// an unknown item/attempt can never be inferred from a source envelope.
		admission, ok := admissions[member]
		if !ok {
			return nativePlanInvalid()
		}
		parentID, jobID := admission.parent, admission.job
		parent, ok := members[parentID]
		if !ok || closure[parent.ref] == nil {
			return nativePlanInvalid()
		}
		job, ok := closure[parent.ref].Jobs[jobID]
		ref, err := CanonicalLocalRef(job.Uses)
		if !ok || err != nil || job.ForEach == nil || ref != h.ref {
			return nativePlanInvalid()
		}
		// Both sides retain the admitted, resolved inputs. Snapshot omitempty
		// encoding can turn an empty input map into nil; no nonempty value may
		// differ from the independent ordered admission record.
		if !(len(admission.inputs) == 0 && len(h.inputs) == 0 || JSONValuesEqual(admission.inputs, h.inputs)) {
			return nativePlanInvalid()
		}
		parents[member] = parentID
	}
	for member := range members {
		seen := map[string]bool{}
		for ancestor := member; ancestor != origin; ancestor = parents[ancestor] {
			if ancestor == "" || seen[ancestor] || len(seen) > maxReusableWorkflowDepth {
				return nativePlanInvalid()
			}
			seen[ancestor] = true
		}
	}
	if required != nil {
		for child, expected := range required.children {
			if parents[child] != expected.parent {
				return nativePlanInvalid()
			}
			if expected.ordered {
				admission := admissions[child]
				if admission.parent != expected.parent || admission.job != expected.job {
					return nativePlanInvalid()
				}
			} else if edge := members[child].edge; edge == nil || edge.ParentRunID != expected.parent || edge.JobID != expected.job || edge.Iteration != expected.iteration {
				return nativePlanInvalid()
			}
		}
	}

	return nil
}

type nativePlanOrderedAdmission struct {
	parent, job string
	inputs      map[string]any
}

const nativePlanOrderedAdmissionsQuery = `SELECT item_key,number,record FROM iteration_attempts WHERE run_id=? AND job_id=? AND phase='admitted'`

type nativePlanOrderedQuery interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *SQLiteStore) nativePlanOrderedAdmissions(ctx context.Context, parent, job string, needed map[string]bool, admitted map[string]nativePlanOrderedAdmission) error {
	return readNativePlanOrderedAdmissions(ctx, s.db, parent, job, needed, admitted)
}

func readNativePlanOrderedAdmissions(ctx context.Context, query nativePlanOrderedQuery, parent, job string, needed map[string]bool, admitted map[string]nativePlanOrderedAdmission) error {
	rows, err := query.QueryContext(ctx, nativePlanOrderedAdmissionsQuery, parent, job)
	if err != nil {
		return err
	}
	// Keep only current physical members; admitted-but-uncreated attempts and
	// historical retries do not enlarge the family verification's retained map.
	type itemCoordinate struct {
		key, plan string
		number    int
	}
	relevant := map[string]itemCoordinate{}
	for rows.Next() {
		var key string
		var attempt int
		var raw []byte
		if err := rows.Scan(&key, &attempt, &raw); err != nil {
			return nativePlanVerificationError(errors.Join(err, rows.Close()))
		}
		var item IterationItemResult
		if decodeJSONWithNumbers(raw, &item) != nil {
			rows.Close()
			return nativePlanInvalid()
		}
		if !needed[item.ChildID] {
			continue
		}
		if item.Fingerprint != iterationResultHash(item) || item.Key != key || item.Attempt != attempt || iterationChildID(parent, job, key, attempt) != item.ChildID {
			rows.Close()
			return nativePlanInvalid()
		}
		if _, duplicate := relevant[item.ChildID]; duplicate {
			rows.Close()
			return nativePlanInvalid()
		}
		relevant[item.ChildID] = itemCoordinate{key: item.Key, plan: item.PlanFingerprint, number: item.Number}
	}
	err = rows.Err()
	closeErr := rows.Close()
	if err := errors.Join(err, closeErr, ctx.Err()); err != nil {
		return nativePlanVerificationError(err)
	}
	if len(relevant) == 0 {
		return nil
	}
	var plan IterationPlan
	var raw []byte
	if err := query.QueryRowContext(ctx, "SELECT record FROM iteration_plans WHERE run_id=? AND job_id=?", parent, job).Scan(&raw); err != nil {
		return nativePlanVerificationError(err)
	}
	if err := decodeJSONWithNumbers(raw, &plan); err != nil {
		return nativePlanVerificationError(err)
	}
	if plan.RunID != parent || plan.JobID != job {
		return nativePlanInvalid()
	}
	for child, item := range relevant {
		if _, duplicate := admitted[child]; duplicate || plan.Fingerprint != item.plan || item.number < 1 || item.number > len(plan.Items) {
			return nativePlanInvalid()
		}
		input := plan.Items[item.number-1]
		if input.Key != item.key {
			return nativePlanInvalid()
		}
		admitted[child] = nativePlanOrderedAdmission{parent: parent, job: job, inputs: input.Inputs}
	}
	return nil
}

func nativePlanChildBinding(b *NativePlanBinding) *NativePlanBinding {
	if b == nil {
		return nil
	}
	copy := *b
	copy.Occurrence = nil
	return &copy
}
