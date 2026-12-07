package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"

	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
)

// These observations exist only during one declaration-only pinContainers call.
// They never authorize a physical launch or survive Prepare/Resume boundaries.
type containerPinObservations struct {
	fresh map[string]*containerPinObservation
	byKey map[string]*containerPinObservation
	order []*containerPinObservation
}

type containerPinObservation struct {
	selection containerapi.Selection
	reference string
	image     containerapi.Image
}

func clonePinSelection(value containerapi.Selection) containerapi.Selection {
	value.Environment = slices.Clone(value.Environment)
	return value
}

func clonePinImage(value containerapi.Image) containerapi.Image {
	value.Entrypoint = slices.Clone(value.Entrypoint)
	value.Cmd = slices.Clone(value.Cmd)
	value.Labels = maps.Clone(value.Labels)
	return value
}

func cloneContainerPin(value *ContainerImplementation) *ContainerImplementation {
	out := *value
	out.Selection = clonePinSelection(value.Selection)
	out.Image = clonePinImage(value.Image)
	out.PersistentState = slices.Clone(value.PersistentState)
	if value.Bundle != nil {
		bundle := *value.Bundle
		bundle.Files = slices.Clone(value.Bundle.Files)
		out.Bundle = &bundle
	}
	if value.Policy.UID != nil {
		uid := *value.Policy.UID
		out.Policy.UID = &uid
	}
	if value.Policy.GID != nil {
		gid := *value.Policy.GID
		out.Policy.GID = &gid
	}
	if value.Policy.Network != nil {
		network := *value.Policy.Network
		out.Policy.Network = &network
	}
	return &out
}

func pinObservationKey(selection containerapi.Selection, reference string) string {
	raw, _ := json.Marshal(struct {
		Selection containerapi.Selection
		Reference string
	}{selection, reference})
	return string(raw)
}

func freshPinObservationKey(runtime, reference string) (string, error) {
	directory, err := os.Getwd()
	if err != nil {
		return "", err
	}
	// Resolve reads Docker selectors and Podman's PATH/HOME/XDG variables. Use
	// the exact entire environment and cwd, including variable order, rather
	// than an incomplete hand-maintained list or just the runtime name.
	// This private key is never logged, persisted or delivered to a helper.
	raw, _ := json.Marshal(struct {
		Runtime, Reference, Directory string
		Environment                   []string
	}{runtime, reference, directory, os.Environ()})
	return string(raw), nil
}

func (p *containerPinObservations) remember(selection containerapi.Selection, reference string, image containerapi.Image) *containerPinObservation {
	value := &containerPinObservation{clonePinSelection(selection), reference, clonePinImage(image)}
	p.order = append(p.order, value)
	return value
}

func (p *containerPinObservations) resolve(ctx context.Context, runtime, reference string) (containerapi.Selection, containerapi.Image, error) {
	if err := ctx.Err(); err != nil {
		return containerapi.Selection{}, containerapi.Image{}, err
	}
	key, err := freshPinObservationKey(runtime, reference)
	if err != nil {
		return containerapi.Selection{}, containerapi.Image{}, err
	}
	if value := p.fresh[key]; value != nil {
		return clonePinSelection(value.selection), clonePinImage(value.image), ctx.Err()
	}
	selection, err := containerapi.Resolve(ctx, runtime, "")
	if err != nil {
		return selection, containerapi.Image{}, err
	}
	current, err := freshPinObservationKey(runtime, reference)
	if err != nil || current != key {
		return selection, containerapi.Image{}, fmt.Errorf("container selection environment changed during resolution")
	}
	if err = ctx.Err(); err != nil {
		return selection, containerapi.Image{}, err
	}
	r, openErr := containerapi.Open(selection)
	if openErr != nil {
		return selection, containerapi.Image{}, openErr
	}
	image, imageErr := r.ResolveImage(ctx, reference)
	_ = r.Close()
	if imageErr != nil {
		return selection, containerapi.Image{}, imageErr
	}
	if err = ctx.Err(); err != nil {
		return selection, containerapi.Image{}, err
	}
	value := p.remember(selection, reference, image)
	if p.fresh == nil {
		p.fresh = map[string]*containerPinObservation{}
	}
	p.fresh[key] = value
	return clonePinSelection(value.selection), clonePinImage(value.image), ctx.Err()
}

func (p *containerPinObservations) retained(ctx context.Context, selection containerapi.Selection, reference string) (containerapi.Image, error) {
	if err := ctx.Err(); err != nil {
		return containerapi.Image{}, err
	}
	if value := p.byKey[pinObservationKey(selection, reference)]; value != nil {
		return clonePinImage(value.image), ctx.Err()
	}
	r, err := containerapi.Open(selection)
	if err != nil {
		return containerapi.Image{}, err
	}
	defer r.Close()
	if err = containerapi.CheckSelection(ctx, r, selection); err != nil {
		return containerapi.Image{}, err
	}
	image, err := r.ResolveImage(ctx, reference)
	if err != nil {
		return containerapi.Image{}, fmt.Errorf("retained image unavailable or changed")
	}
	if err = ctx.Err(); err != nil {
		return containerapi.Image{}, err
	}
	value := p.remember(selection, reference, image)
	if p.byKey == nil {
		p.byKey = map[string]*containerPinObservation{}
	}
	p.byKey[pinObservationKey(selection, reference)] = value
	return clonePinImage(value.image), nil
}

func (p *containerPinObservations) check(ctx context.Context) error {
	for _, value := range p.order {
		if err := ctx.Err(); err != nil {
			return err
		}
		r, err := containerapi.Open(value.selection)
		if err != nil {
			return err
		}
		err = containerapi.CheckSelection(ctx, r, value.selection)
		if err == nil {
			var image containerapi.Image
			image, err = r.ResolveImage(ctx, value.reference)
			if err == nil && !reflect.DeepEqual(image, value.image) {
				err = fmt.Errorf("container image observation changed during preflight")
			}
		}
		_ = r.Close()
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
	}
	return ctx.Err()
}
