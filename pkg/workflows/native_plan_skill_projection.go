package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
)

// NativePlanSkillBinding retains a complete manifest through membership in the
// request's interned asset table. Binding.Assets is a detached compact header.
// This representation is comparison evidence and cannot authorize execution.
type NativePlanSkillBinding struct {
	Binding SkillBinding `json:"binding"`
	Members []byte       `json:"members"`
}

type NativePlanSkillBindings struct {
	Assets     []AssetEntry                      `json:"assets"`
	Bindings   map[string]NativePlanSkillBinding `json:"bindings"`
	assetIndex map[AssetEntry]int
}

func compactNativePlanSkillBinding(binding SkillBinding) SkillBinding {
	if binding.Assets != nil {
		assets := *binding.Assets
		assets.Entries = nil
		assets.nativePlanAssets = nil
		binding.Assets = &assets
	}
	return binding
}

func nativePlanSkillBindingID(binding SkillBinding) string {
	raw, _ := json.Marshal(compactNativePlanSkillBinding(binding))
	return digestBytes(raw)
}

// Add interns engine-derived entries, including their complete modes/content
// identities. Each projection retains at most one bit per distinct asset, rather
// than a fresh array of entries. Ordinary execution storage is unchanged.
func (t *NativePlanSkillBindings) Add(binding SkillBinding) string {
	id := nativePlanSkillBindingID(binding)
	if _, exists := t.Bindings[id]; exists {
		return id
	}
	if t.Bindings == nil {
		t.Bindings = map[string]NativePlanSkillBinding{}
	}
	if t.assetIndex == nil {
		t.assetIndex = map[AssetEntry]int{}
		for i, entry := range t.Assets {
			t.assetIndex[entry] = i
		}
	}
	var members []byte
	for _, entry := range binding.Assets.Entries {
		i, exists := t.assetIndex[entry]
		if !exists {
			i = len(t.Assets)
			t.assetIndex[entry] = i
			t.Assets = append(t.Assets, entry)
		}
		for len(members) <= i/8 {
			members = append(members, 0)
		}
		members[i/8] |= 1 << uint(i%8)
	}
	t.Bindings[id] = NativePlanSkillBinding{Binding: compactNativePlanSkillBinding(binding), Members: members}
	return id
}

// Binding hydrates detached mutable headers/entries, checking references against
// the complete manifest identity. No stored/report table is execution authority.
func (t *NativePlanSkillBindings) Binding(reference string) (*SkillBinding, error) {
	invalid := func() (*SkillBinding, error) { return nil, fmt.Errorf("invalid_skill_binding") }
	if t == nil {
		return invalid()
	}
	projection, ok := t.Bindings[reference]
	if !ok || projection.Binding.Assets == nil || nativePlanSkillBindingID(projection.Binding) != reference || len(projection.Binding.Assets.Entries) != 0 || len(projection.Members) == 0 || projection.Members[len(projection.Members)-1] == 0 || len(projection.Members) > (len(t.Assets)+7)/8 {
		return invalid()
	}
	binding := compactNativePlanSkillBinding(projection.Binding)
	for i, bits := range projection.Members {
		for bit := 0; bit < 8; bit++ {
			if bits&(1<<uint(bit)) == 0 {
				continue
			}
			index := i*8 + bit
			if index >= len(t.Assets) {
				return invalid()
			}
			binding.Assets.Entries = append(binding.Assets.Entries, t.Assets[index])
		}
	}
	sort.Slice(binding.Assets.Entries, func(i, j int) bool { return binding.Assets.Entries[i].Path < binding.Assets.Entries[j].Path })
	if err := ValidateAssetEntries(binding.Assets.Entries); err != nil || assetBundleID(binding.Assets.Entries) != binding.Assets.ID {
		return invalid()
	}
	return &binding, nil
}

// Private sources/projections belong to one request. No mutable table or source
// buffer is exposed through an occurrence; controls and hydration are detached.
type nativePlanSkillProjections struct {
	bySelection map[string]string
	table       NativePlanSkillBindings
}

func newNativePlanSkillProjections() *nativePlanSkillProjections {
	return &nativePlanSkillProjections{bySelection: map[string]string{}}
}

func (p *nativePlanSkillProjections) binding(ctx context.Context, source *SkillSource, selection *SkillSelection) (*SkillBinding, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := json.Marshal(struct {
		Name, Entry, Source, Content string
		Resources                    []string
	}{source.Name, source.Entry, source.SourceDigest, source.ContentDigest, selection.Resources})
	if err != nil {
		return nil, err
	}
	if id, ok := p.bySelection[string(key)]; ok {
		return p.table.Binding(id)
	}
	entries, err := projectSkillAssets(source, selection)
	if err != nil {
		return nil, err
	}
	bundle, _, _, err := describeAssetSource(ctx, entries)
	if err != nil {
		return nil, err
	}
	binding := skillBinding(source, bundle)
	id := p.table.Add(*binding)
	p.bySelection[string(key)] = id
	return binding, nil
}

func (p *NativePlan) SkillBinding(reference string) (*SkillBinding, error) {
	if p == nil || p.skillProjections == nil {
		return nil, fmt.Errorf("invalid_skill_binding")
	}
	return p.skillProjections.table.Binding(reference)
}
