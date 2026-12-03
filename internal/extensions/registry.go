package extensions

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/a-barwick/nori/pkg/nori"
)

// Registry aggregates host-supplied nori.Extension instances and resolves
// their tools in deterministic order.
type Registry struct {
	extensions []nori.Extension
}

// NewRegistry creates a Registry from the provided extensions, skipping nil entries.
func NewRegistry(exts ...nori.Extension) *Registry {
	clean := make([]nori.Extension, 0, len(exts))
	for _, ext := range exts {
		if ext != nil {
			clean = append(clean, ext)
		}
	}
	return &Registry{extensions: clean}
}

// reservedCoreToolNames lists outer and inner runtime tool names that host
// extensions may not shadow.
var reservedCoreToolNames = map[string]bool{
	"dispatch":          true,
	"steer":             true,
	"answer":            true,
	"stop":              true,
	"hold":              true,
	"react":             true,
	"remember":          true,
	"forget":            true,
	"complete":          true,
	"request_input":     true,
	"request_work":      true,
	"capability_load":   true,
	"compose":           true,
	"operation_read":    true,
	"task_history_read": true,
	"conversation_read": true,
	"conversation_find": true,
	"upload_inspect":    true,
	"upload_read_text":  true,
	"result_list":       true,
	"result_read":       true,
	"memory_read":       true,
	"memory_search":     true,
	"memory_get":        true,
}

// ResolveTools collects all tools across registered extensions for scope,
// validates unique non-empty names and valid EffectClass values, and returns
// them deterministically sorted by Spec.Name.
func (r *Registry) ResolveTools(ctx context.Context, scope nori.Scope) ([]nori.ExtensionTool, error) {
	if r == nil || len(r.extensions) == 0 {
		return nil, nil
	}

	var resolved []nori.ExtensionTool
	seen := make(map[string]string)

	for _, ext := range r.extensions {
		extName := ext.Name()
		tools, err := ext.Tools(ctx, scope)
		if err != nil {
			return nil, fmt.Errorf("extensions(%s): resolve tools: %w", extName, err)
		}
		for _, tool := range tools {
			name := strings.TrimSpace(tool.Spec.Name)
			if name == "" {
				return nil, fmt.Errorf("extensions(%s): %w: empty tool name", extName, nori.ErrInvalidID)
			}
			if reservedCoreToolNames[name] {
				return nil, fmt.Errorf("extensions(%s): %w: tool name %q is reserved by core runtime", extName, nori.ErrInvalidID, name)
			}
			tool.Spec.Name = name

			if !tool.EffectClass.Valid() {
				return nil, fmt.Errorf("extensions(%s): tool %q has invalid effect_class %q", extName, name, tool.EffectClass)
			}
			if prevExt, dup := seen[name]; dup {
				return nil, fmt.Errorf("extensions(%s): duplicate tool name %q (already registered by %s)", extName, name, prevExt)
			}
			if strings.TrimSpace(tool.Source) == "" {
				tool.Source = extName
			}
			if strings.TrimSpace(tool.Capability) == "" {
				tool.Capability = extName
			}
			seen[name] = extName
			resolved = append(resolved, tool)
		}
	}

	sort.Slice(resolved, func(i, j int) bool {
		return resolved[i].Spec.Name < resolved[j].Spec.Name
	})
	return resolved, nil
}

// Lookup finds a single registered tool by exact Spec.Name for scope.
func (r *Registry) Lookup(ctx context.Context, scope nori.Scope, name string) (nori.ExtensionTool, bool, error) {
	tools, err := r.ResolveTools(ctx, scope)
	if err != nil {
		return nori.ExtensionTool{}, false, err
	}
	for _, tool := range tools {
		if tool.Spec.Name == name {
			return tool, true, nil
		}
	}
	return nori.ExtensionTool{}, false, nil
}
