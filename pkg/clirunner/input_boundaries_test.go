package clirunner

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestManagedManifestRoleSerializationPreservesExactBytes(t *testing.T) {
	identity, source, path := managedIdentityFixture(t)
	compact := append([]byte(nil), identity.ManifestContents...)
	var formatted bytes.Buffer
	if err := json.Indent(&formatted, compact, "", "  "); err != nil {
		t.Fatal(err)
	}
	formatted.WriteByte('\n')
	if err := os.WriteFile(path, formatted.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	identity, err := captureManagedBuild(path, source)
	if err != nil {
		t.Fatal(err)
	}
	roles, err := json.Marshal(Config{Agents: map[string]Agent{"worker": {ManagedBuild: &ManagedBuild{Identity: identity}}}})
	if err != nil {
		t.Fatal(err)
	}
	var restored Config
	if err := json.Unmarshal(roles, &restored); err != nil {
		t.Fatal(err)
	}
	retained := restored.Agents["worker"].ManagedBuild.Identity
	if !bytes.Equal(retained.ManifestContents, formatted.Bytes()) {
		t.Fatal("role serialization changed manifest bytes")
	}
	if err := validateManagedIdentity(retained, source); err != nil {
		t.Fatal(err)
	}
	// Previously valid compact object snapshots still restore without recapture.
	legacy, err := captureManagedBuild(writeLegacyManifest(t, compact), source)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(legacy)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	fields["manifest_contents"] = compact
	raw, _ = json.Marshal(fields)
	if err := json.Unmarshal(raw, &retained); err != nil {
		t.Fatal(err)
	}
	if err := validateManagedIdentity(retained, source); err != nil {
		t.Fatal("legacy retained authority changed", err)
	}
}

func writeLegacyManifest(t *testing.T, raw []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConfigInputBoundsAndSymlinkedRegularFiles(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "instructions")
	allowed := bytes.Repeat([]byte("x"), 1<<20)
	if err := os.WriteFile(file, allowed, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := readConfigInput(file, "instruction resource")
	if err != nil || !bytes.Equal(got, allowed) {
		t.Fatal("exact instruction allowance rejected", err)
	}
	if err := os.WriteFile(file, append(allowed, 'x'), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readConfigInput(file, "instruction resource"); err == nil {
		t.Fatal("oversized instruction accepted")
	}
	if _, err := LoadConfig(file); err == nil || !strings.Contains(err.Error(), "config exceeds") {
		t.Fatal("oversized config accepted", err)
	}
	if err := os.WriteFile(file, []byte("retained instructions"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if got, err := readConfigInput(link, "instruction resource"); err != nil || string(got) != "retained instructions" {
		t.Fatal("regular symlink rejected", err)
	}
}

func TestMCPSecretAliasesRetainEveryCredential(t *testing.T) {
	t.Setenv("FIXTURE_FIRST_MCP_SECRET", "first-private-value")
	t.Setenv("FIXTURE_SECOND_MCP_SECRET", "second-private-value")
	r := Runner{Config: Config{MCPServers: map[string]MCPServer{
		"foo":     {Transport: "stdio", Environment: map[string]string{"BAR_BAZ": "FIXTURE_FIRST_MCP_SECRET"}},
		"foo_BAR": {Transport: "stdio", Environment: map[string]string{"BAZ": "FIXTURE_SECOND_MCP_SECRET"}},
	}}}
	values := map[string]bool{}
	for _, v := range r.SecretValues() {
		values[v] = true
	}
	if !values["first-private-value"] || !values["second-private-value"] {
		t.Fatal("colliding MCP aliases discarded a credential")
	}
}

func TestMCPPaginatedUngrantableDescriptionsRespectDiscoveryBudget(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "bounded-catalog", Version: "1"}, &mcp.ServerOptions{PageSize: 1})
	for _, name := range []string{"allowed", "ungranted-1", "ungranted-2"} {
		description := "small"
		if name != "allowed" {
			description = strings.Repeat("x", 2<<20)
		}
		server.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: json.RawMessage(`{"type":"object"}`)}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{}, nil
		})
	}
	endpoint := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer endpoint.Close()
	r := Runner{Workspace: t.TempDir(), Config: Config{MCPServers: map[string]MCPServer{"fixture": {Transport: "streamable-http", Endpoint: endpoint.URL, Timeout: "5s"}}, Agents: map[string]Agent{"worker": {MCPGrants: []workflows.ToolGrant{{Server: "fixture", Tool: "allowed"}}}}}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := r.discoverMCP(ctx); err == nil || !strings.Contains(err.Error(), "exceeds 4 MiB") {
		t.Fatal("ungranted paginated metadata escaped the discovery bound", err)
	}
}
