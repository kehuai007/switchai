package proxy

import (
	"fmt"
	"slices"
	"strings"
)

// Claude Code may send additional system turns after a user/image turn.
// Merge only on a new translation path, leaving the source for fallbacks intact.
func mergeSystemTurns(body object) error {
	messages := asSlice(body["messages"])
	var turns, system []any
	for _, raw := range messages {
		m := asMap(raw)
		if m["role"] == "system" {
			for _, block := range claudeBlocks(m["content"]) {
				if asMap(block)["type"] != "text" {
					return unsupported("system content")
				}
				system = append(system, block)
			}
		} else {
			turns = append(turns, raw)
		}
	}
	if len(system) > 0 {
		body["system"] = append(append([]any{}, claudeBlocks(body["system"])...), system...)
		body["messages"] = turns
	}
	return nil
}

type functionName struct {
	namespace, name string
	custom          bool
}
type functionNames map[string]functionName

// Codex Responses Lite can send tool declarations inside developer input.
// Build a fresh list for each hop. A native fallback still needs the original
// items, including their positions, IDs and tool formats.
func responseDeclarations(src object, in *gatewayInput) ([]any, error) {
	raw := asSlice(src["tools"])
	if src["tools"] != nil && raw == nil {
		return nil, unsupported("tools")
	}
	tools := slices.Clone(raw)
	for _, v := range asSlice(src["input"]) {
		item := asMap(v)
		if item["type"] != "additional_tools" {
			continue
		}
		extra := asSlice(item["tools"])
		if (item["role"] != nil && item["role"] != "developer") || extra == nil || item["content"] != nil {
			return nil, unsupported("additional_tools")
		}
		tools = append(tools, extra...)
	}
	// Live, configured and explicitly requested searches need a native
	// upstream. Codex also advertises cached search on ordinary text turns.
	if in.codex && src["tool_choice"] == "auto" {
		before := len(tools)
		tools = slices.DeleteFunc(tools, func(v any) bool {
			t := asMap(v)
			return len(t) == 2 && t["type"] == "web_search" && t["external_web_access"] == false
		})
		in.skippedSearch = len(tools) != before
	}
	return tools, nil
}

// Messages and Chat require JSON object arguments. Preserve the exact custom
// input as a single string and give the upstream its format as guidance.
func customParameters(t object) (object, error) {
	field := object{"type": "string", "description": "The complete raw tool input, without markdown fences."}
	if raw := t["format"]; raw != nil {
		f := asMap(raw)
		switch f["type"] {
		case "text":
		case "grammar":
			syntax, definition := asString(f["syntax"]), asString(f["definition"])
			if (syntax != "lark" && syntax != "regex") || definition == "" {
				return nil, unsupported("custom tool grammar")
			}
			field["description"] = fmt.Sprintf("Raw input matching the following %s grammar:\n%s", syntax, definition)
		default:
			return nil, unsupported("custom tool format")
		}
	}
	return object{"type": "object", "properties": object{"input": field}, "required": []string{"input"}, "additionalProperties": false}, nil
}

// Responses groups some client-side functions in namespaces. Flatten the
// definitions and prior calls together. Keep the reverse map on this one
// request, never infer a namespace from untrusted upstream text.
func responseTools(raw []any) ([]any, functionNames, error) {
	names := functionNames{}
	var tools []any
	add := func(t object, ns, description string) error {
		name := asString(t["name"])
		custom := t["type"] == "custom"
		if (!custom && t["type"] != "function") || name == "" {
			if t["type"] == "web_search" {
				return unsupported("web_search (Codex: web_search = \"disabled\")")
			}
			return unsupported("built-in or non-function tool")
		}
		wire := name
		if ns != "" {
			wire = ns + "__" + name
			if len(wire) > 64 {
				wire = fmt.Sprintf("ns_function_%d", len(tools))
			}
		}
		if _, ok := names[wire]; ok {
			return unsupported("conflicting tool names")
		}
		names[wire] = functionName{namespace: ns, name: name, custom: custom}
		fn := fields(t, "name", "description", "parameters", "strict")
		fn["name"] = wire
		if custom {
			schema, err := customParameters(t)
			if err != nil {
				return err
			}
			fn["parameters"] = schema
		}
		if description != "" {
			fn["description"] = strings.TrimSpace(description + "\n" + asString(fn["description"]))
		}
		tools = append(tools, object{"type": "function", "function": fn})
		return nil
	}
	for _, item := range raw {
		t := asMap(item)
		if t["type"] == "namespace" {
			ns := asString(t["name"])
			if ns == "" || len(asSlice(t["tools"])) == 0 {
				return nil, nil, unsupported("empty tool namespace")
			}
			for _, sub := range asSlice(t["tools"]) {
				if err := add(asMap(sub), ns, asString(t["description"])); err != nil {
					return nil, nil, err
				}
			}
		} else if err := add(t, "", ""); err != nil {
			return nil, nil, err
		}
	}
	return tools, names, nil
}

func (names functionNames) wire(item object) (string, error) {
	fn := functionName{namespace: asString(item["namespace"]), name: asString(item["name"]),
		custom: item["type"] == "custom" || item["type"] == "custom_tool_call"}
	if fn.namespace == "" {
		// Ordinary historical function calls need not be declared again.
		entry, ok := names[fn.name]
		if (ok && fn != entry) || (!ok && fn.custom) {
			return "", unsupported("unknown or mismatched custom tool")
		}
		return fn.name, nil
	}
	for wire, entry := range names {
		if entry == fn {
			return wire, nil
		}
	}
	return "", unsupported("undeclared tool namespace")
}
