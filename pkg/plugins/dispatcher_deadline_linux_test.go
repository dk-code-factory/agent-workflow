//go:build linux

package plugins

import (
    "bytes"
    "context"
    "encoding/json"
    "errors"
    "strconv"
    "strings"
    "testing"
    "time"
)

func deadlineTestScope(t *testing.T) DispatchScope {
    t.Helper()
    return DispatchScope{Version: 1, RequestID: "owned-deadline-fixture", RequestDigest: strings.Repeat("a", 64),
        Skill: "demo", Workspace: t.TempDir(), OriginalRoot: t.TempDir(),
        OriginalDigest: strings.Repeat("b", 64), HostDigest: strings.Repeat("c", 64)}
}

func TestDispatcherCallerDeadlineTypedEndAndParent(t *testing.T) {
    for _, value := range []string{"", "0", "-1", "+1", "01", "1.5", "9223372036854775808"} {
        if ctx, cancel, err := WithDispatcherCallerEnd(context.Background(), value); err == nil {
            cancel(); t.Fatalf("invalid end accepted: %q %v", value, ctx)
        }
    }
    now, err := dispatcherMonotonicNS(); if err != nil { t.Fatal(err) }
    if _, _, err := WithDispatcherCallerEnd(context.Background(), strconv.FormatInt(now-1,10)); !errors.Is(err,context.DeadlineExceeded) { t.Fatal(err) }
    parent, stop := context.WithTimeout(context.Background(), 100*time.Millisecond); defer stop()
    end := now+int64(10*time.Second)
    ctx, cancel, err := WithDispatcherCallerEnd(parent,strconv.FormatInt(end,10)); if err != nil { t.Fatal(err) }; defer cancel()
    value, err := dispatcherDeadline(ctx,[]DispatchScope{deadlineTestScope(t)}); if err != nil { t.Fatal(err) }
    after, err := dispatcherMonotonicNS(); if err != nil { t.Fatal(err) }
    if value.EndNS > end || value.EndNS-after > int64(100*time.Millisecond) { t.Fatalf("parent allowance extended: %+v",value) }
    <-ctx.Done()
    if _,err=dispatcherDeadline(ctx,[]DispatchScope{deadlineTestScope(t)}); !errors.Is(err,context.DeadlineExceeded) { t.Fatal(err) }
}

func TestDispatcherCallerDeadlineNoDefaultEnvelopeChange(t *testing.T) {
    root,_ := dispatcherFixture(t)
    p,err := Capture(root); if err != nil { t.Fatal(err) }
    manifest,_ := p.DispatcherManifest("demo")
    request := json.RawMessage(`{"value":"original"}`)
    first,err := p.dispatcherPayload("demo",*manifest,request); if err != nil { t.Fatal(err) }
    value,err := dispatcherDeadline(context.Background(),nil); if err != nil || value != nil { t.Fatal(value,err) }
    second,err := p.dispatcherPayloadWithDeadline("demo",*manifest,request,value); if err != nil || !bytes.Equal(first,second) || bytes.Contains(second,[]byte("caller_deadline")) { t.Fatalf("default bytes changed: %v",err) }
}
