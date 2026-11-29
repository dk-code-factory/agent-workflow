package workflows

import (
	"context"
	"fmt"
	"path"
)

var errNativePlanSkillTextLimit = fmt.Errorf("skill_text_materialization_limit")

// One inspection owns this allowance and its immutable rendered strings. It
// counts prospective render bytes, authored cache keys and fixed cache metadata,
// not total plan memory or RSS. Repeated hits consume no additional allowance.
type nativePlanSkillText struct {
	ctx       context.Context
	remaining int64
	texts     map[string]string
}

type nativePlanSkillTextKey struct {
	kind    string
	base    string
	text    string
	literal bool
}

type nativePlanSkillTextContext struct {
	owner  *nativePlanSkillText
	inputs map[string]any
	cache  map[nativePlanSkillTextKey]string
}

func newNativePlanSkillText(ctx context.Context) *nativePlanSkillText {
	return &nativePlanSkillText{ctx: ctx, remaining: MaxHelperBytes}
}

// Inputs must already belong to the inspection and remain immutable. Every
// resolved callee/input context needs a fresh scope under the same request owner;
// it must never reuse the caller's cache merely because authored text matches.
func (m *nativePlanSkillText) newContext(inputs map[string]any) (*nativePlanSkillTextContext, error) {
	if err := m.ctx.Err(); err != nil {
		return nil, err
	}
	if m.remaining < 64 {
		return nil, errNativePlanSkillTextLimit
	}
	m.remaining -= 64
	return &nativePlanSkillTextContext{owner: m, inputs: inputs, cache: map[nativePlanSkillTextKey]string{}}, nil
}

func (s *nativePlanSkillTextContext) render(value string, ec expressionContext, size int) (string, error) {
	key := nativePlanSkillTextKey{kind: "render", text: value, literal: ec.Literal}
	return s.construct(key, int64(size), func() (string, error) { return renderAdmittedSkillText(value, ec) })
}

func (s *nativePlanSkillTextContext) workspace(base, value string) (string, error) {
	key := nativePlanSkillTextKey{kind: "workspace", base: base, text: value}
	// Cleaning may shorten this upper bound. It cannot grow a canonical base
	// plus literal path components beyond their bytes and one separator.
	size := int64(len(base))
	if size > MaxHelperBytes || int64(len(value)) > MaxHelperBytes-size-1 {
		return "", errNativePlanSkillTextLimit
	}
	size += int64(len(value)) + 1
	return s.construct(key, size, func() (string, error) {
		if value == "" {
			return base, nil
		}
		if path.IsAbs(value) {
			return path.Clean(value), nil
		}
		return path.Join(base, value), nil
	})
}

func (s *nativePlanSkillTextContext) construct(key nativePlanSkillTextKey, size int64, build func() (string, error)) (string, error) {
	m := s.owner
	if err := m.ctx.Err(); err != nil {
		return "", err
	}
	if text, ok := s.cache[key]; ok {
		return text, nil
	}
	// Reserve before rendering, including failed constructions and equal results
	// reached through a different key/context. This also bounds temporary render
	// work; interning afterward does not refund the prospective allocation.
	remaining := m.remaining
	for _, cost := range []int64{int64(len(key.text)), int64(len(key.base)), size, 128} {
		if cost < 0 || cost > remaining {
			return "", errNativePlanSkillTextLimit
		}
		remaining -= cost
	}
	m.remaining = remaining
	text, err := build()
	if err != nil {
		return "", err
	}
	if err := m.ctx.Err(); err != nil {
		return "", err
	}
	if m.texts == nil {
		m.texts = map[string]string{}
	}
	if shared, ok := m.texts[text]; ok {
		text = shared
	} else {
		m.texts[text] = text
	}
	s.cache[key] = text
	return text, nil
}
