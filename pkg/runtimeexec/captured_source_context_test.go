package runtimeexec

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
)

type owningScopeRuntime struct {
	*sourceExecRuntime
	attachments int
}

func (r *owningScopeRuntime) Attach(context.Context, string) (containerapi.Attachment, error) {
	r.attachments++
	return nil, fmt.Errorf("must not attach after source scope cancellation")
}

func TestCapturedSourceCanceledOwningScopeRejectsFreshSameBinding(t *testing.T) {
	fresh, original := capturedSourceFixture(t)
	owner, cancel := context.WithCancel(fresh)
	source, err := OpenCapturedSource(owner, owner, original.path)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	parent, err := Admit(fresh, "container-api")
	if err != nil {
		t.Fatal(err)
	}
	containerOwner := containerapi.Owner{ID: "parent", Name: "owned", Labels: map[string]string{"token": "retained"}, Selection: &containerapi.Selection{Identity: "runtime"}}
	runtime := &owningScopeRuntime{sourceExecRuntime: &sourceExecRuntime{execResultRuntime: &execResultRuntime{owner: containerOwner}}}
	session := &ContainerSession{Runtime: runtime, Invocation: parent, Owner: containerOwner, capturedSource: source}
	cancel()
	t.Run("check", func(t *testing.T) {
		if err := source.Check(fresh); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled owning scope accepted fresh same-binding check: %v", err)
		}
	})
	t.Run("start", func(t *testing.T) {
		if _, err := session.Start(fresh); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled owning scope reached attachment: %v", err)
		}
		if runtime.attachments != 0 {
			t.Fatal("canceled scope reached attachment", runtime.attachments)
		}
	})
	t.Run("exec", func(t *testing.T) {
		if _, err := session.Exec(fresh, containerapi.ExecRequest{Command: []string{"must-not-run"}}, containerapi.Streams{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled owning scope accepted fresh resident exec: %v", err)
		}
		if runtime.creates != 0 {
			t.Fatal("canceled scope reached physical exec", runtime.creates)
		}
	})
	t.Run("launch", func(t *testing.T) {
		if _, err := LaunchContainer(fresh, LaunchOptions{CapturedSource: source}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled owning scope reached new launch setup: %v", err)
		}
	})
}

func TestCapturedSourceExpiredOwningScopeRejectsFreshSameBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fresh, original := capturedSourceFixture(t)
		owner, cancel := context.WithTimeout(fresh, time.Second)
		defer cancel()
		source, err := OpenCapturedSource(owner, owner, original.path)
		if err != nil {
			t.Fatal(err)
		}
		defer source.Close()
		time.Sleep(time.Second)
		synctest.Wait()
		if !errors.Is(owner.Err(), context.DeadlineExceeded) {
			t.Fatal("owning end not reached")
		}
		if err = source.Check(fresh); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("fresh same-binding context renewed original end: %v", err)
		}
	})
}

func TestCapturedSourceOpeningRequiresBothContextsAndSameActualBinding(t *testing.T) {
	fresh, original := capturedSourceFixture(t)
	for _, injury := range []string{"nil-operation", "nil-owner", "canceled-operation", "canceled-owner", "foreign-run", "foreign-generation", "foreign-owner", "unbound-operation", "unbound-owner"} {
		t.Run(injury, func(t *testing.T) {
			operation, owner := fresh, fresh
			switch injury {
			case "nil-operation":
				operation = nil
			case "nil-owner":
				owner = nil
			case "canceled-operation":
				var cancel context.CancelFunc
				operation, cancel = context.WithCancel(fresh)
				cancel()
			case "canceled-owner":
				var cancel context.CancelFunc
				owner, cancel = context.WithCancel(fresh)
				cancel()
			case "unbound-operation":
				operation = t.Context()
			case "unbound-owner":
				owner = t.Context()
			default:
				b, _ := BindingFrom(fresh)
				if injury == "foreign-run" {
					b.RunID = "foreign"
				}
				if injury == "foreign-generation" {
					b.Generation++
				}
				if injury == "foreign-owner" {
					b.Owner = "foreign"
				}
				operation = WithBinding(fresh, b)
			}
			if opened, err := OpenCapturedSource(operation, owner, original.path); err == nil {
				opened.Close()
				t.Fatal("invalid operation/owning scope admitted", injury)
			}
		})
	}
}

func TestCapturedSourceOldOperationDeadlineDoesNotReplaceLiveOwningScope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner, original := capturedSourceFixture(t)
		operation, cancel := context.WithTimeout(owner, time.Second)
		defer cancel()
		opened, err := OpenCapturedSource(operation, owner, original.path)
		if err != nil {
			t.Fatal(err)
		}
		defer opened.Close()
		time.Sleep(time.Second)
		synctest.Wait()
		if !errors.Is(operation.Err(), context.DeadlineExceeded) {
			t.Fatal("old operation did not end")
		}
		if err = opened.Check(operation); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired current operation accepted: %v", err)
		}
		if err = opened.Check(owner); err != nil {
			t.Fatalf("live owning scope cannot serve fresh actual hook: %v", err)
		}
	})
}
