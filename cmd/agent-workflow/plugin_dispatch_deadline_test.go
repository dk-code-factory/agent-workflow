package main

import (
    "bytes"
    "context"
    "errors"
    "runtime"
    "testing"
)

func TestPluginDispatchCallerEndExpiredBeforeReads(t *testing.T) {
    if runtime.GOOS != "linux" { t.Skip("Linux physical-end carrier") }
    var stdout, stderr bytes.Buffer
    err := pluginDispatch(context.Background(), []string{"--caller-end-monotonic-ns","1",
        "--plugin-root","/must-not-read-deadline-fixture", "--workspace","/must-not-read-deadline-fixture",
        "--request-id","original-request", "--request-file","/must-not-read-deadline-fixture/input.json", "demo"}, &stdout,&stderr)
    if !errors.Is(err,context.DeadlineExceeded) || stdout.Len()!=0 {
        t.Fatalf("expired owner must refuse before path/request/host work: err=%v stdout=%s stderr=%s",err,&stdout,&stderr)
    }
}
