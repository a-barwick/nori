package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/a-barwick/nori/pkg/nori"
)

// MCPToolDef describes a single tool exposed by an MCP server.
type MCPToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// Client abstracts an MCP server connection used to discover and invoke tools.
type Client interface {
	ListTools(ctx context.Context) ([]MCPToolDef, error)
	CallTool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error)
}

type extension struct {
	name          string
	client        Client
	defaultEffect nori.EffectClass
	needsApproval bool
}

// NewExtension wraps an MCP Client as a nori.Extension with deterministic
// sorted tool ordering, UntrustedOutput flagging, and safe error propagation.
func NewExtension(name string, client Client, defaultEffect nori.EffectClass, needsApproval bool) nori.Extension {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "mcp"
	}
	return &extension{
		name:          name,
		client:        client,
		defaultEffect: defaultEffect,
		needsApproval: needsApproval,
	}
}

func (e *extension) Name() string {
	return e.name
}

func (e *extension) Tools(ctx context.Context, _ nori.Scope) ([]nori.ExtensionTool, error) {
	if e.client == nil {
		return nil, fmt.Errorf("mcp(%s): nil client", e.name)
	}
	if !e.defaultEffect.Valid() {
		return nil, fmt.Errorf("mcp(%s): %w: invalid effect_class %q", e.name, nori.ErrInvalidID, e.defaultEffect)
	}

	defs, err := e.client.ListTools(ctx)
	if err != nil {
		return nil, fmt.Errorf("mcp(%s): list tools: %w", e.name, err)
	}

	sortedDefs := make([]MCPToolDef, len(defs))
	copy(sortedDefs, defs)
	sort.Slice(sortedDefs, func(i, j int) bool {
		return sortedDefs[i].Name < sortedDefs[j].Name
	})

	tools := make([]nori.ExtensionTool, 0, len(sortedDefs))
	seen := make(map[string]struct{}, len(sortedDefs))
	for _, def := range sortedDefs {
		toolName := strings.TrimSpace(def.Name)
		if toolName == "" {
			return nil, fmt.Errorf("mcp(%s): %w: empty tool name", e.name, nori.ErrInvalidID)
		}
		if _, dup := seen[toolName]; dup {
			return nil, fmt.Errorf("mcp(%s): duplicate tool name %q", e.name, toolName)
		}
		seen[toolName] = struct{}{}

		schema := bytes.TrimSpace(def.InputSchema)
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		} else {
			cp := make(json.RawMessage, len(schema))
			copy(cp, schema)
			schema = cp
		}

		client := e.client
		extName := e.name
		tools = append(tools, nori.ExtensionTool{
			Spec: nori.ToolSpec{
				Name:        toolName,
				Description: def.Description,
				Parameters:  schema,
			},
			EffectClass:     e.defaultEffect,
			NeedsApproval:   e.needsApproval,
			UntrustedOutput: true,
			Handler: func(ctx context.Context, _ nori.ToolCallContext, args json.RawMessage) (json.RawMessage, error) {
				res, err := client.CallTool(ctx, toolName, args)
				if err != nil {
					return nil, fmt.Errorf("mcp(%s): call tool %q: %w", extName, toolName, err)
				}
				trimmed := bytes.TrimSpace(res)
				if len(trimmed) == 0 {
					return json.RawMessage("null"), nil
				}
				out := make(json.RawMessage, len(trimmed))
				copy(out, trimmed)
				return out, nil
			},
		})
	}

	return tools, nil
}
