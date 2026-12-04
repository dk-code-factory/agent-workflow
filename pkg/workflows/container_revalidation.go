package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
)

func validateContainerRevalidation(d *ContainerRevalidation, input json.RawMessage) error {
	invalid := func() error {
		return fmt.Errorf("revalidation requires version 1, a required string input-field and two distinct literal values")
	}
	if d.Version != 1 || !idPattern.MatchString(d.InputField) || len(d.Values) != 2 {
		return invalid()
	}
	for _, v := range d.Values {
		if v == "" || len(v) > 128 || strings.Contains(v, "${{") || strings.ContainsFunc(v, unicode.IsControl) {
			return invalid()
		}
	}
	if d.Values[0] == d.Values[1] {
		return invalid()
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if json.Unmarshal(input, &schema) != nil || !slices.Contains(schema.Required, d.InputField) {
		return invalid()
	}
	raw, ok := schema.Properties[d.InputField]
	var property struct {
		Type any   `json:"type"`
		Enum []any `json:"enum"`
	}
	if !ok || json.Unmarshal(raw, &property) != nil || property.Type != "string" {
		return invalid()
	}
	if property.Enum != nil {
		for _, v := range d.Values {
			if !slices.Contains(property.Enum, any(v)) {
				return invalid()
			}
		}
	}
	return nil
}

type containerRevalidationDescriptor struct {
	implementation *ContainerImplementation
	declaration    *ContainerRevalidation
}
type containerRevalidationKey struct{}
type containerRevalidationLaunchKey struct{}
type containerRevalidationPermit struct {
	descriptor   *containerRevalidationDescriptor
	action       ActionContext
	parentBundle *HelperBundle
	setup        chan struct{}
	cancel       context.CancelFunc
}
type containerRevalidationLaunch struct {
	permit *containerRevalidationPermit
	unlock func()
}

func cancelContainerRevalidation(ctx context.Context) {
	if permit, _ := ctx.Value(containerRevalidationKey{}).(*containerRevalidationPermit); permit != nil {
		permit.cancel()
	}
}

func beginContainerRevalidation(ctx context.Context, p *ContainerImplementation, ac ActionContext, phase string) (*containerRevalidationLaunch, error) {
	permit, _ := ctx.Value(containerRevalidationKey{}).(*containerRevalidationPermit)
	if permit == nil {
		return nil, nil
	}
	if permit.descriptor.implementation != p || permit.action != ac || (phase != "bindings" && phase != "validate_checkpoint") {
		permit.cancel()
		return nil, fmt.Errorf("invalid container revalidation permit")
	}
	select {
	case permit.setup <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var once sync.Once
	unlock := func() { once.Do(func() { <-permit.setup }) }
	// A canceled context and a released lock may both be selectable.
	if err := ctx.Err(); err != nil {
		unlock()
		return nil, err
	}
	return &containerRevalidationLaunch{permit, unlock}, nil
}

func (e *Executor) containerRevalidationEligible(r ActionAttempt) (*containerRevalidationDescriptor, error) {
	a := e.applicationActions[r.Contract.Name]
	if a == nil || a.revalidation == nil || r.State != "completed" {
		return nil, nil
	}
	if err := e.validateRetainedActionInput(r); err != nil {
		return nil, err
	}
	var input map[string]json.RawMessage
	if err := json.Unmarshal(r.Input, &input); err != nil {
		return nil, err
	}
	var value string
	if err := json.Unmarshal(input[a.revalidation.declaration.InputField], &value); err != nil {
		return nil, err
	}
	if !slices.Contains(a.revalidation.declaration.Values, value) {
		return nil, nil
	}
	return a.revalidation, nil
}

// reserveContainerRevalidation never waits for a spare while holding the primary.
// A borrowed job slot belongs to its coordinator, including on serial fallback.
func (e *Executor) reserveContainerRevalidation(ctx context.Context) (*HelperBundle, func(), bool, error) {
	if e.Slots == nil || cap(e.Slots) == 0 || e.Capacity != nil && e.Capacity.Slots != e.Slots {
		return nil, nil, false, fmt.Errorf("container revalidation capacity does not match execution slots")
	}
	releasePrimary := func() {}
	var bundle *HelperBundle
	if scope, _ := ctx.Value(jobContainerKey{}).(*jobContainerScope); scope != nil {
		if scope.failed != nil {
			return nil, nil, false, scope.failed
		}
		if scope.implementation == nil || scope.slots != e.Slots {
			return nil, nil, false, fmt.Errorf("invalid container revalidation job scope")
		}
		if err := scope.acquire(ctx); err != nil {
			return nil, nil, false, err
		}
		bundle = scope.implementation.Bundle
	} else {
		select {
		case e.Slots <- struct{}{}:
		case <-ctx.Done():
			return nil, nil, false, ctx.Err()
		}
		releasePrimary = func() { <-e.Slots }
	}
	releaseSpare := func() {}
	spare := false
	if e.Capacity != nil {
		var lease *CapacityLease
		lease, spare = e.Capacity.TryAcquire()
		if spare {
			releaseSpare = lease.Release
		}
	} else {
		select {
		case e.Slots <- struct{}{}:
			spare = true
			releaseSpare = func() { <-e.Slots }
		default:
		}
	}
	if !spare {
		releasePrimary()
		return nil, nil, false, nil
	}
	return bundle, func() { releaseSpare(); releasePrimary() }, true, nil
}

type containerRevalidationError struct {
	action ActionContext
	cause  error
}

func (e containerRevalidationError) Error() string   { return actionFailure(e.action, e.cause).Error() }
func (e containerRevalidationError) Unwrap() []error { return []error{ErrActionIntegrity, e.cause} }

func retainedActionFailure(r ActionAttempt, err error) error {
	if err == nil || contextfailure.InterruptionOnly(err) {
		return err
	}
	return containerRevalidationError{r.Context, err}
}

func (e *Executor) validateContainerRevalidationPair(ctx context.Context, pair []ActionAttempt, d *containerRevalidationDescriptor) (bool, error) {
	bundle, release, parallel, err := e.reserveContainerRevalidation(ctx)
	if err != nil || !parallel {
		return false, err
	}
	defer release()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	setup := make(chan struct{}, 1)
	var results [2]error
	var workers sync.WaitGroup
	for i, r := range pair {
		workers.Add(1)
		go func(i int, r ActionAttempt) {
			defer workers.Done()
			permit := &containerRevalidationPermit{d, r.Context, bundle, setup, cancel}
			worker := context.WithValue(ctx, containerRevalidationKey{}, permit)
			results[i] = retainedActionFailure(r, e.validateRetainedAction(worker, r))
		}(i, r)
	}
	workers.Wait()
	return true, errors.Join(results[:]...)
}

func (e *Executor) validateContainerRevalidationFamily(ctx context.Context, run string, records []ActionAttempt) error {
	last := map[string]int{}
	for i, r := range records {
		last[r.Context.OperationKey] = i
	}
	selected := make([]ActionAttempt, 0, len(last))
	for i, r := range records {
		if last[r.Context.OperationKey] == i {
			selected = append(selected, r)
		}
	}
	paired, serialOnly := false, false
	for i := 0; i < len(selected); i++ {
		r := selected[i]
		d, err := e.containerRevalidationEligible(r)
		if err != nil {
			return retainedActionFailure(r, err)
		}
		if !serialOnly && d != nil && i+1 < len(selected) {
			next := selected[i+1]
			other, err := e.containerRevalidationEligible(next)
			if err != nil {
				return retainedActionFailure(next, err)
			}
			if d == other && r.Context.OperationKey != next.Context.OperationKey && actionHash(r.Contract) == actionHash(next.Contract) {
				parallel, err := e.validateContainerRevalidationPair(ctx, selected[i:i+2], d)
				if err != nil {
					if parallel {
						return err
					}
					return retainedActionFailure(r, err)
				}
				if parallel {
					paired = true
					i++
					continue
				}
				serialOnly = true
			}
		}
		if err := e.validateRetainedAction(ctx, r); err != nil {
			return retainedActionFailure(r, err)
		}
	}
	if paired {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := e.checkEffectAdmission(ctx, run); err != nil {
			return err
		}
		if e.Ready != nil {
			return e.Ready(ctx)
		}
	}
	return nil
}
