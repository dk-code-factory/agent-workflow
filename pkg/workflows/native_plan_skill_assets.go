package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
)

// Bound snapshots retain manifest references; immutable asset tables are private
// to the decoded snapshot/projection. Ordinary v1 and worker JSON stay full.
type nativePlanAssetView struct {
	table     *NativePlanSkillBindings
	reference string
}

func (b *AssetBundle) ManifestEntries() ([]AssetEntry, error) {
	if b == nil {
		return nil, fmt.Errorf("invalid_skill_binding")
	}
	if b.nativePlanAssets == nil {
		return b.Entries, nil
	}
	binding, err := b.nativePlanAssets.table.Binding(b.nativePlanAssets.reference)
	if err != nil || binding.Assets.ID != b.ID || binding.Assets.Version != b.Version || len(b.Entries) != 0 {
		return nil, fmt.Errorf("invalid_skill_binding")
	}
	return binding.Assets.Entries, nil
}

// The full legacy manifest remains the value seen by ordinary control hashes,
// provider adapters and existing per-worker JSON. Whole bound snapshots replace
// these values with the compact table before any encoder or preflight walk.
func (b AssetBundle) MarshalJSON() ([]byte, error) {
	type manifest AssetBundle
	if b.nativePlanAssets == nil {
		return json.Marshal(manifest(b))
	}
	entries, err := b.ManifestEntries()
	if err != nil {
		return nil, err
	}
	b.Entries, b.nativePlanAssets = entries, nil
	return json.Marshal(manifest(b))
}

func (t *NativePlanSkillBindings) reference(reference string) (*SkillBinding, error) {
	binding, err := t.Binding(reference)
	if err != nil {
		return nil, err
	}
	copy := compactNativePlanSkillBinding(*binding)
	copy.Assets.nativePlanAssets = &nativePlanAssetView{table: t, reference: reference}
	return &copy, nil
}

func internNativeSkillBinding(t *NativePlanSkillBindings, binding SkillBinding) (string, error) {
	if binding.Assets == nil {
		return "", nativePlanInvalid()
	}
	entries, err := binding.Assets.ManifestEntries()
	if err != nil {
		return "", err
	}
	if binding.Assets.Version != AssetBundleVersion || ValidateAssetEntries(entries) != nil || assetBundleID(entries) != binding.Assets.ID {
		return "", nativePlanInvalid()
	}
	copy := binding
	assets := *binding.Assets
	assets.Entries, assets.nativePlanAssets = entries, nil
	copy.Assets = &assets
	return t.Add(copy), nil
}

func cloneNativeSnapshotSkill(plan *SkillInvocation) *SkillInvocation {
	copy := *plan
	if plan.Resources != nil {
		copy.Resources = append([]string{}, plan.Resources...)
	}
	if plan.EffectiveTools != nil {
		copy.EffectiveTools = append([]string{}, plan.EffectiveTools...)
	}
	if plan.Children != nil {
		copy.Children = append([]SkillChild{}, plan.Children...)
	}
	for i := range copy.Children {
		if plan.Children[i].Tools != nil {
			copy.Children[i].Tools = append([]string{}, plan.Children[i].Tools...)
		}
		if plan.Children[i].Resources != nil {
			copy.Children[i].Resources = append([]string{}, plan.Children[i].Resources...)
		}
	}
	return &copy
}

func (b *nativeSnapshotBuilder) binding(binding SkillBinding) (string, error) {
	if binding.Assets == nil {
		return "", nativePlanInvalid()
	}
	if err := b.ctx.Err(); err != nil {
		return "", err
	}
	b.references++
	if b.references > maxNativeSnapshotReferences {
		return "", nativeSnapshotLimit()
	}
	entries, err := binding.Assets.ManifestEntries()
	if err != nil {
		return "", err
	}
	if binding.Assets.Version != AssetBundleVersion || ValidateAssetEntries(entries) != nil || assetBundleID(entries) != binding.Assets.ID {
		return "", nativePlanInvalid()
	}
	if b.data.Skills == nil {
		b.data.Skills = &NativePlanSkillBindings{}
	}
	header := compactNativePlanSkillBinding(binding)
	if !nativeSnapshotWeight(reflect.ValueOf(header), &b.remaining, 0) {
		return "", nativeSnapshotLimit()
	}
	// Charge table growth and a conservative full-width membership bitset before
	// interning entries or encoding. Aliases/repeats retain references only.
	remaining := b.remaining
	for _, entry := range entries {
		if _, exists := b.data.Skills.assetIndex[entry]; !exists && !nativeSnapshotWeight(reflect.ValueOf(entry), &remaining, 0) {
			return "", nativeSnapshotLimit()
		}
	}
	membership := int64((len(b.data.Skills.Assets)+len(entries)+7)/8)*6 + 128
	if membership > remaining {
		return "", nativeSnapshotLimit()
	}
	b.remaining = remaining - membership
	return internNativeSkillBinding(b.data.Skills, binding)
}

// The immutable capture is shared across entry/catalog/callee admission. Persist
// remains part of the key: a projection-only binding cannot skip durable capture.
type nativeBoundSkillBindings struct {
	table *NativePlanSkillBindings
	keys  map[string]string
}

func (b *nativeBoundSkillBindings) capture(ctx context.Context, source *SkillSource, selection *SkillSelection, persist bool, capture func() (*SkillBinding, error)) (*SkillBinding, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := json.Marshal(struct {
		Name, Entry, Source, Content string
		Resources                    []string
		Persist                      bool
	}{source.Name, source.Entry, source.SourceDigest, source.ContentDigest, selection.Resources, persist})
	if err != nil {
		return nil, err
	}
	if id, ok := b.keys[string(key)]; ok {
		return b.table.reference(id)
	}
	binding, err := capture()
	if err != nil {
		return nil, err
	}
	id, err := internNativeSkillBinding(b.table, *binding)
	if err != nil {
		return nil, err
	}
	b.keys[string(key)] = id
	return b.table.reference(id)
}
