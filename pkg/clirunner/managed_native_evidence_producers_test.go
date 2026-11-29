package clirunner

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestManagedNativeEvidenceSemanticWhitelist(t *testing.T) {
	reason, evidence := []byte("SECRET_REASON"), []byte("SECRET_EVIDENCE")
	reply := []byte(`{ "secret" : "SECRET_REPLY" }`)
	raw := []byte(`{"failure_class":"execution","unsafe_failure_class":"integrity","failure_generation":2,"failure_acknowledgement":{"request_id":"ack","message_id":"message","execution_generation":2,"reason":"SECRET_REASON","evidence":"SECRET_EVIDENCE","acknowledged_at":"2026-11-28T00:00:00Z"},"server":"external","tool":"lookup","arguments":"SECRET_ARGUMENTS","result":` + string(reply) + `}`)
	d, err := projectNativeDocument(raw, "receipt")
	if err != nil {
		t.Fatal(err)
	}
	if d.Failure != "execution" || d.UnsafeFailure != "integrity" || d.FailureGeneration != 2 || d.Acknowledgement == nil || d.Acknowledgement.Message != "message" || d.Acknowledgement.Generation != 2 || d.Acknowledgement.ReasonSHA != fmt.Sprintf("%x", sha256.Sum256(reason)) || d.Acknowledgement.EvidenceSHA != fmt.Sprintf("%x", sha256.Sum256(evidence)) || d.Server != "external" || d.Tool != "lookup" || d.ReplySHA != fmt.Sprintf("%x", sha256.Sum256(reply)) {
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
	if err != nil || strings.Contains(string(encoded), "SECRET_") || d.Failure != "other" || d.FailureSHA != fmt.Sprintf("%x", sha256.Sum256([]byte("SECRET_FAILURE"))) || d.UnsafeFailure != "other" || d.UnsafeFailureSHA != fmt.Sprintf("%x", sha256.Sum256([]byte("SECRET_UNSAFE"))) || d.Server != "other" || d.ServerSHA != fmt.Sprintf("%x", sha256.Sum256([]byte("SECRET_SERVER"))) || d.Tool != "other" || d.ToolSHA != fmt.Sprintf("%x", sha256.Sum256([]byte("SECRET_TOOL"))) || d.Acknowledgement != nil || d.ReplySHA != "" {
		t.Fatal("unknown semantics not hash bounded", err)
	}
	t.Run("empty-values", func(t *testing.T) {
		empty, e := projectNativeDocument([]byte(`{"failure_acknowledgement":{"reason":"","evidence":""},"result":""}`), "receipt")
		if e != nil {
			t.Fatal(e)
		}
		if empty.Acknowledgement == nil || empty.Acknowledgement.ReasonSHA != fmt.Sprintf("%x", sha256.Sum256(nil)) || empty.Acknowledgement.EvidenceSHA != fmt.Sprintf("%x", sha256.Sum256(nil)) || empty.ReplySHA != fmt.Sprintf("%x", sha256.Sum256([]byte(`""`))) {
			t.Fatal("empty values lost exact digests", empty)
		}
	})
	// Absence remains absence; no synthetic acknowledgement or successful class.
	d, err = projectNativeDocument([]byte(`{"status":"failed"}`), "message")
	if err != nil || d.Acknowledgement != nil || d.Failure != "" || d.UnsafeFailure != "" {
		t.Fatal("missing semantic value invented", err)
	}
}
