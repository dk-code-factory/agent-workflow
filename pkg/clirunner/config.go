package clirunner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/development"
	"github.com/dk-code-factory/agent-workflow/pkg/operational"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec/network"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
)

var roleIDPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

type Execution struct {
	NetworkRuntime string             `yaml:"network-runtime"`
	Network        *network.Reference `yaml:"-" json:",omitempty"`
	NetworkMode    string             `yaml:"network" json:",omitempty"`
	Cleanup        string             `yaml:"cleanup"`
	UID            *int               `yaml:"uid"`
	GID            *int               `yaml:"gid"`
	runID          string
	invocationID   string
	ownerRoot      string
	Mode           string `yaml:"mode"`
	Image          string `yaml:"image"`
	Runtime        string `yaml:"runtime"`
	Writable       bool   `yaml:"writable"`
}

func (e Execution) policy() runtimeexec.Policy {
	return runtimeexec.Policy{NetworkRuntime: e.NetworkRuntime, Network: e.Network, NetworkMode: e.NetworkMode, Mode: e.Mode, Image: e.Image, Runtime: e.Runtime, Writable: e.Writable, Cleanup: e.Cleanup, UID: e.UID, GID: e.GID}
}

type Authentication struct {
	CredentialFile string `yaml:"credential-file"`
	Mode           string `yaml:"mode"`
	Endpoint       string `yaml:"endpoint"`
	CredentialEnv  string `yaml:"credential-env"`
}

type Limits struct {
	MaxWorkers  int    `yaml:"max-workers"`
	MaxDepth    int    `yaml:"max-depth"`
	MaxQueued   int    `yaml:"max-queued-messages"`
	MaxTurns    int    `yaml:"max-turns"`
	TurnTimeout string `yaml:"turn-timeout"`
	MaxOutput   int    `yaml:"max-output-bytes"`
}

type Agent struct {
	ManagedBuild    *ManagedBuild         `yaml:"managed-build,omitempty" json:",omitempty"`
	MCPGrants       []workflows.ToolGrant `yaml:"mcp-grants"`
	Limits          Limits                `yaml:"limits"`
	Execution       Execution             `yaml:"execution"`
	Instructions    []string              `yaml:"instructions"`
	InstructionText string                `yaml:"-"`
	Tools           []string              `yaml:"tools,omitempty"`
	Authentication  Authentication        `yaml:"authentication"`
	Bridge          string                `yaml:"bridge"`
	Provider        string                `yaml:"provider"`
	Model           string                `yaml:"model"`
	Command         string                `yaml:"command"`
	Args            []string              `yaml:"args"`
	Workspace       string                `yaml:"workspace"`
	Sandbox         string                `yaml:"sandbox"`
	PermissionMode  string                `yaml:"permission-mode"`
}

type Config struct {
	// NativeTaskAdmission versions fresh task checks independently of
	// definition identity. Zero preserves historical admitted behavior.
	NativeTaskAdmission int                           `yaml:"-" json:",omitempty"`
	AgentRuntime        string                        `yaml:"agent-runtime,omitempty" json:",omitempty"`
	Controller          operational.Config            `yaml:"controller"`
	Execution           Execution                     `yaml:"execution"`
	CatalogFingerprint  string                        `yaml:"-"`
	MCPServers          map[string]MCPServer          `yaml:"mcp-servers"`
	ToolCatalog         []workflows.ToolDefinition    `yaml:"-"`
	Publication         development.PublicationPolicy `yaml:"publication"`
	Agents              map[string]Agent              `yaml:"agents"`
}

func LoadConfig(path string) (Config, error) {
	data, err := readConfigInput(path, "config")
	if err != nil {
		return Config{}, err
	}
	cfg, err := decodeConfig(data)
	if err != nil {
		return cfg, err
	}
	if cfg.Controller.TempDirectory != "" && !filepath.IsAbs(cfg.Controller.TempDirectory) {
		cfg.Controller.TempDirectory = filepath.Join(filepath.Dir(path), cfg.Controller.TempDirectory)
	}
	instructionBudget := workflows.MaxHelperBytes
	for id, agent := range cfg.Agents {
		agent, err = inheritRoleExecution(cfg, id, agent)
		if err != nil {
			return cfg, err
		}

		agent, err = loadRoleInstructions(context.Background(), agent, func(resource string) ([]byte, error) {
			if !filepath.IsAbs(resource) {
				resource = filepath.Join(filepath.Dir(path), resource)
			}
			b, err := readConfigInput(resource, "instruction resource")
			if err != nil {
				return nil, fmt.Errorf("agent %s instructions: %w", id, err)
			}
			return b, nil
		}, &instructionBudget)
		if err != nil {
			return cfg, err
		}
		if agent.ManagedBuild != nil {
			if !filepath.IsAbs(agent.ManagedBuild.Manifest) {
				agent.ManagedBuild.Manifest = filepath.Join(filepath.Dir(path), agent.ManagedBuild.Manifest)
			}
			source, profileErr := managedSourceDescriptor()
			if profileErr != nil {
				return cfg, fmt.Errorf("agent %s: %w", id, profileErr)
			}
			identity, profileErr := captureManagedBuild(agent.ManagedBuild.Manifest, source)
			if profileErr != nil {
				return cfg, fmt.Errorf("agent %s: %w", id, profileErr)
			}
			agent.ManagedBuild.Identity = identity
		}
		cfg.Agents[id] = resolveRoleConfigPaths(path, agent)
	}
	return cfg, cfg.Validate()
}

func readConfigInput(path, label string) ([]byte, error) {
	f, err := openInputFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file", label)
	}
	if info.Size() > 1<<20 {
		return nil, fmt.Errorf("%s exceeds 1 MiB", label)
	}
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if len(data) > 1<<20 {
		return nil, fmt.Errorf("%s exceeds 1 MiB", label)
	}
	return data, err
}

func resolveRoleConfigPaths(configPath string, agent Agent) Agent {
	if agent.Bridge != "" && !filepath.IsAbs(agent.Bridge) {
		agent.Bridge = filepath.Join(filepath.Dir(configPath), agent.Bridge)
	}
	if agent.Authentication.CredentialFile != "" && !filepath.IsAbs(agent.Authentication.CredentialFile) {
		agent.Authentication.CredentialFile = filepath.Join(filepath.Dir(configPath), agent.Authentication.CredentialFile)
	}
	if agent.Workspace != "" && !filepath.IsAbs(agent.Workspace) {
		agent.Workspace = filepath.Join(filepath.Dir(configPath), agent.Workspace)
	}
	return agent
}

// decodeConfig performs only bounded, strict document decoding. Source readers
// and instruction/managed-build capture remain in LoadConfig.
func decodeConfig(data []byte) (Config, error) {
	if len(data) > 1<<20 {
		return Config{}, fmt.Errorf("config exceeds 1 MiB")
	}
	d := yaml.NewDecoder(bytes.NewReader(data))
	d.KnownFields(true)
	var cfg Config
	if err := d.Decode(&cfg); err != nil {
		return cfg, err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return cfg, fmt.Errorf("expected one config document")
	}
	return cfg, nil
}

func inheritRoleExecution(cfg Config, id string, agent Agent) (Agent, error) {
	if agent.Execution.Mode == "" && agent.Execution.Image == "" && agent.Execution.Runtime == "" && !agent.Execution.Writable && agent.Execution.UID == nil && agent.Execution.GID == nil {
		cleanup := agent.Execution.Cleanup
		networkMode := agent.Execution.NetworkMode
		selected, ref := agent.Execution.NetworkRuntime, agent.Execution.Network
		agent.Execution = cfg.Execution
		if networkMode != "" {
			agent.Execution.NetworkMode = networkMode
		}
		if selected != "" {
			agent.Execution.NetworkRuntime = selected
			agent.Execution.Network = ref
		}
		if cleanup != "" {
			agent.Execution.Cleanup = cleanup
		}
	}
	if cfg.Execution.NetworkRuntime != "" {
		if agent.Execution.NetworkRuntime != "" && agent.Execution.NetworkRuntime != cfg.Execution.NetworkRuntime {
			return agent, fmt.Errorf("agent %s cannot override global network-runtime", id)
		}
		agent.Execution.NetworkRuntime = cfg.Execution.NetworkRuntime
		agent.Execution.Network = cfg.Execution.Network
	}
	if cfg.Execution.Cleanup == "strict" {
		if agent.Execution.Cleanup != "" && agent.Execution.Cleanup != "strict" {
			return agent, fmt.Errorf("agent %s cannot weaken global strict cleanup", id)
		}
		agent.Execution.Cleanup = "strict"
	}
	return agent, nil
}

// loadRoleInstructions bounds the complete expansion before allocating its text.
// The shared config budget counts repeated references and every role's output.
func loadRoleInstructions(ctx context.Context, agent Agent, read func(string) ([]byte, error), budget *int64) (Agent, error) {
	total := int64(len(agent.InstructionText))
	if total > *budget {
		return agent, fmt.Errorf("expanded instructions exceed config budget")
	}
	var resources [][]byte
	for _, ref := range agent.Instructions {
		if err := ctx.Err(); err != nil {
			return agent, err
		}
		data, err := read(ref)
		if err != nil {
			return agent, err
		}
		if len(data) > 1<<20 {
			return agent, fmt.Errorf("instruction resource exceeds 1 MiB")
		}
		if int64(len(data))+1 > *budget-total {
			return agent, fmt.Errorf("expanded instructions exceed config budget")
		}
		total += int64(len(data)) + 1
		resources = append(resources, data)
	}
	if err := ctx.Err(); err != nil {
		return agent, err
	}
	var text strings.Builder
	text.Grow(int(total))
	text.WriteString(agent.InstructionText)
	for _, data := range resources {
		text.Write(data)
		text.WriteByte('\n')
	}
	agent.InstructionText = text.String()
	*budget -= total
	return agent, nil
}

// NativeRole defaults legacy configurations and retained snapshots to Codex.
// It does not modify the configuration or its retained representation.
func (c Config) NativeRole() string {
	if c.AgentRuntime == "" {
		return "codex"
	}
	return c.AgentRuntime
}

func (c Config) Validate() error {
	if c.AgentRuntime != "" {
		role, ok := c.Agents[c.AgentRuntime]
		if !ok {
			return fmt.Errorf("agent-runtime references unconfigured agent %q", c.AgentRuntime)
		}
		if role.Provider != "codex-app-server" && role.Provider != "claude-sdk" {
			return fmt.Errorf("agent-runtime requires provider codex-app-server or claude-sdk")
		}
	}
	if err := c.Controller.Validate(); err != nil {
		return err
	}
	if err := c.Execution.policy().Validate(); err != nil {
		return err
	}
	if err := c.validateMCP(); err != nil {
		return err
	}
	if len(c.Agents) == 0 {
		return fmt.Errorf("at least one agent must be configured")
	}
	for id, agent := range c.Agents {
		if err := validateManagedBuildRole(agent); err != nil {
			return fmt.Errorf("agent %s: %w", id, err)
		}
		if c.Execution.NetworkRuntime != "" && agent.Execution.NetworkRuntime != c.Execution.NetworkRuntime {
			return fmt.Errorf("agent %s must inherit global network-runtime", id)
		}
		if err := agent.Execution.policy().Validate(); err != nil {
			return fmt.Errorf("agent %s: %w", id, err)
		}
		if !roleIDPattern.MatchString(id) {
			return fmt.Errorf("invalid role id")
		}
		if agent.Limits.MaxWorkers < 0 || agent.Limits.MaxDepth < 0 || agent.Limits.MaxQueued < 0 || agent.Limits.MaxTurns < 0 || agent.Limits.MaxOutput < 0 {
			return fmt.Errorf("agent %s: negative limits are invalid", id)
		}
		if agent.Limits.TurnTimeout != "" {
			d, err := time.ParseDuration(agent.Limits.TurnTimeout)
			if err != nil || d <= 0 {
				return fmt.Errorf("agent %s: turn-timeout must be positive", id)
			}
		}
		if agent.Authentication.CredentialEnv == "GH_TOKEN" || agent.Authentication.CredentialEnv == "GITHUB_TOKEN" || agent.Authentication.CredentialEnv == "SSH_AUTH_SOCK" || agent.Authentication.CredentialEnv == "DOCKER_HOST" || agent.Authentication.CredentialEnv == "CONTAINER_HOST" || agent.Authentication.CredentialEnv == "DOCKER_CONTEXT" || agent.Authentication.CredentialEnv == "CONTAINER_CONNECTION" || agent.Authentication.CredentialEnv == "AGENT_WORKFLOW_NETWORK_RUNTIME" || agent.Authentication.CredentialEnv == network.ReferenceEnvironment {
			return fmt.Errorf("agent %s: controller credential/environment reference cannot be forwarded to a provider", id)
		}
		if agent.Execution.Mode != "" && agent.Execution.Mode != "local" && agent.Execution.Mode != "container" {
			return fmt.Errorf("agent %s: invalid execution mode", id)
		}
		if agent.Execution.Mode == "container" {
			if agent.Provider != "claude-sdk" && agent.Provider != "codex-app-server" {
				return fmt.Errorf("agent %s: container execution requires a session backend", id)
			}
			if agent.Execution.Image == "" {
				return fmt.Errorf("agent %s: container image required", id)
			}
			if agent.Execution.Runtime != "" && agent.Execution.Runtime != "podman" && agent.Execution.Runtime != "docker" {
				return fmt.Errorf("agent %s: unsupported container runtime", id)
			}
		}
		legacy := agent.Provider == "claude" || agent.Provider == "claude-cli" || agent.Provider == "codex" || agent.Provider == "codex-cli"
		if len(agent.MCPGrants) > 0 && agent.Provider != "claude-sdk" && agent.Provider != "codex-app-server" {
			return fmt.Errorf("agent %s: broker tools require a session backend", id)
		}
		if legacy {
			if len(agent.Instructions) > 0 || agent.InstructionText != "" || agent.Tools != nil || agent.Bridge != "" {
				return fmt.Errorf("agent %s: managed instructions/tools/bridge require a session backend", id)
			}
			if agent.Authentication.Mode != "" && agent.Authentication.Mode != "native" || agent.Authentication.Endpoint != "" || agent.Authentication.CredentialEnv != "" || agent.Authentication.CredentialFile != "" {
				return fmt.Errorf("agent %s: native CLI authentication is provider-owned; use a session backend for explicit credential routes", id)
			}
		}
		if agent.Execution.Mode != "container" && (agent.Execution.Image != "" || agent.Execution.Runtime != "" || agent.Execution.Writable) {
			return fmt.Errorf("agent %s: container parameters require execution.mode: container", id)
		}
		switch agent.Provider {
		case "claude", "claude-cli":
			if agent.Sandbox != "" {
				return fmt.Errorf("agent %s: sandbox is a Codex option", id)
			}
			if agent.PermissionMode != "" && agent.PermissionMode != "dontAsk" && agent.PermissionMode != "acceptEdits" && agent.PermissionMode != "plan" {
				return fmt.Errorf("agent %s: unsupported Claude permission mode", id)
			}
		case "codex", "codex-cli", "codex-app-server":
			if agent.Provider == "codex-app-server" {
				if len(agent.Args) > 0 {
					return fmt.Errorf("agent %s: app-server raw arguments are unsupported; use explicit managed fields", id)
				}
				if agent.Authentication.Mode != "native" && agent.Authentication.Mode != "api-key" {
					return fmt.Errorf("agent %s: explicit native or api-key authentication required", id)
				}
				if agent.Authentication.Mode == "api-key" && agent.Authentication.CredentialEnv == "" {
					return fmt.Errorf("agent %s: credential-env required", id)
				}
				if agent.Authentication.Endpoint != "" {
					return fmt.Errorf("agent %s: app-server custom endpoint is unsupported", id)
				}
			}
			if agent.PermissionMode != "" {
				return fmt.Errorf("agent %s: permission-mode is a Claude option", id)
			}
			if agent.Sandbox != "" && agent.Sandbox != "read-only" && agent.Sandbox != "workspace-write" {
				return fmt.Errorf("agent %s: unsupported Codex sandbox", id)
			}
		case "claude-sdk":
			for _, tool := range agent.Tools {
				if strings.ContainsAny(tool, "*?") || strings.HasPrefix(strings.ToLower(tool), "mcp__") {
					return fmt.Errorf("agent %s: MCP tools require exact mcp-grants", id)
				}
				normalized := strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(tool))
				switch normalized {
				case "agent", "task", "skill", "toolsearch", "teamcreate", "teamdelete", "sendmessage":
					return fmt.Errorf("agent %s: native delegation/discovery tools are disabled", id)
				}
			}
			if agent.Sandbox != "" || agent.PermissionMode != "" || len(agent.Args) > 0 {
				return fmt.Errorf("agent %s: SDK roles use explicit tools/container policy rather than CLI flags", id)
			}
			if agent.Bridge == "" && agent.Execution.Mode != "container" {
				return fmt.Errorf("agent %s: claude-sdk requires pinned bridge path", id)
			}
			if _, err := claudeSDKCredentialReference(agent.Authentication); err != nil {
				return fmt.Errorf("agent %s: %w", id, err)
			}
		default:
			return fmt.Errorf("agent %s: unknown provider %q", id, agent.Provider)
		}
	}
	return nil
}

func (c Config) CommandExecutionPolicy() runtimeexec.Policy { return c.Execution.policy() }
