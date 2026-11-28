package clirunner

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestManagedNativeEvidenceSemanticWhitelist(t *testing.T) {
	raw := []byte(`{"failure_class":"execution","unsafe_failure_class":"integrity","failure_generation":2,"failure_acknowledgement":{"request_id":"ack","message_id":"message","execution_generation":2,"reason":"SECRET_REASON","evidence":"SECRET_EVIDENCE","acknowledged_at":"2026-11-28T00:00:00Z"},"server":"external","tool":"lookup","arguments":"SECRET_ARGUMENTS","result":{"secret":"SECRET_REPLY"}}`)
	d, err := projectNativeDocument(raw, "receipt")
	if err != nil {
		t.Fatal(err)
	}
	if d.Failure != "execution" || d.UnsafeFailure != "integrity" || d.FailureGeneration != 2 || d.Acknowledgement == nil || d.Acknowledgement.Message != "message" || d.Acknowledgement.Generation != 2 || len(d.Acknowledgement.ReasonSHA) != 64 || len(d.Acknowledgement.EvidenceSHA) != 64 || d.Server != "external" || d.Tool != "lookup" || len(d.ReplySHA) != 64 {
		t.Fatal("typed semantic producer missing", d)
	}
	encoded, err := json.Marshal(d)
	if err != nil || strings.Contains(string(encoded), "SECRET_") {
		t.Fatal("semantic payload escaped", err)
	}
	d, err = projectNativeDocument([]byte(`{"failure_class":"SECRET_FAILURE","unsafe_failure_class":"SECRET_UNSAFE","server":"SECRET_SERVER","tool":"SECRET_TOOL"}`), "receipt")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err = json.Marshal(d)
	if err != nil || strings.Contains(string(encoded), "SECRET_") || d.Failure != "other" || len(d.FailureSHA) != 64 || d.Server != "other" || len(d.ServerSHA) != 64 || d.Tool != "other" || len(d.ToolSHA) != 64 || d.Acknowledgement != nil {
		t.Fatal("unknown semantics not hash bounded", err)
	}
	// Absence remains absence; no synthetic acknowledgement or successful class.
	d, err = projectNativeDocument([]byte(`{"status":"failed"}`), "message")
	if err != nil || d.Acknowledgement != nil || d.Failure != "" || d.UnsafeFailure != "" {
		t.Fatal("missing semantic value invented", err)
	}
}
