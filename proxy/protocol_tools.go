package proxy

import (
	"fmt"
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

type functionName struct{ namespace, name string }
type functionNames map[string]functionName

// Responses groups some client-side functions in namespaces. Flatten the
// definitions and prior calls together. Keep the reverse map on this one
// request, never infer a namespace from untrusted upstream text.
func responseTools(raw any) ([]any, functionNames, error) {
	names := functionNames{}
	var tools []any
	add := func(t object, ns, description string) error {
		name := asString(t["name"])
		if t["type"] != "function" || name == "" {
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
		names[wire] = functionName{ns, name}
		fn := fields(t, "name", "description", "parameters", "strict")
		fn["name"] = wire
		if description != "" {
			fn["description"] = strings.TrimSpace(description + "\n" + asString(fn["description"]))
		}
		tools = append(tools, object{"type": "function", "function": fn})
		return nil
	}
	for _, item := range asSlice(raw) {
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
	fn := functionName{asString(item["namespace"]), asString(item["name"])}
	if fn.namespace == "" {
		return fn.name, nil
	}
	for wire, entry := range names {
		if entry == fn {
			return wire, nil
		}
	}
	return "", unsupported("undeclared tool namespace")
}
